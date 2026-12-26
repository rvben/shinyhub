package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/worker"
	"github.com/rvben/shinyhub/internal/worker/agent"
	workerapi "github.com/rvben/shinyhub/internal/worker/api"
)

type joinFixture struct {
	srv   *Server
	wapi  *WorkerAPI
	store *db.Store
	admin *auth.ContextUser
}

func newJoinFixture(t *testing.T) *joinFixture {
	t.Helper()
	srv, reg, store := newWorkerAdminServer(t)
	srv.cfg.Runtime.Tiers = []config.TierConfig{
		{Name: "local", Runtime: "native"},
		{Name: "remote", Runtime: "remote_docker"},
		{Name: "trusted", Runtime: "remote_docker"},
	}
	ca, err := worker.OpenCA(t.TempDir(), []string{"shared-token"})
	if err != nil {
		t.Fatalf("open ca: %v", err)
	}
	return &joinFixture{
		srv:   srv,
		wapi:  NewStandaloneWorkerAPI(store, reg, ca, "", srv.cfg.Runtime.RemoteTiers()),
		store: store,
		admin: ctxUser(t, store, "root", "admin"),
	}
}

func (f *joinFixture) call(t *testing.T, user *auth.ContextUser, method, id, body string, h http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/api/workers/join-tokens", strings.NewReader(body))
	req = withURLParam(req, "id", id)
	req = req.WithContext(auth.WithUser(req.Context(), user))
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func (f *joinFixture) createToken(t *testing.T, tier string) createdWorkerJoinToken {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"tier": tier, "name": "rack 4"})
	rec := f.call(t, f.admin, http.MethodPost, "", string(body), f.srv.handleCreateWorkerJoinToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create token = %d %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var created createdWorkerJoinToken
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Token == "" || created.ID == "" {
		t.Fatalf("created = %+v", created)
	}
	return created
}

// join sends one registration. The rate limit of the endpoint is raised so it
// does not take part.
func (f *joinFixture) join(t *testing.T, req workerapi.RegisterRequest) *httptest.ResponseRecorder {
	t.Helper()
	f.wapi.registerRL = newKeyedRateLimiter(1000, time.Second)
	body, _ := json.Marshal(req)
	r := httptest.NewRequest(http.MethodPost, "/api/workers/register", bytes.NewReader(body))
	r.RemoteAddr = "198.51.100.7:40000"
	rec := httptest.NewRecorder()
	f.wapi.HandleRegister(rec, r)
	return rec
}

func joinedNode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("register = %d %s", rec.Code, rec.Body)
	}
	var resp workerapi.RegisterResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.NodeID
}

// A request that cannot be answered with a certificate changes nothing, with
// either kind of token: no worker appears, the one at that address stays up, and
// a one-use token can still be used.
func TestRegisterChecksTheRequestBeforeWriting(t *testing.T) {
	const addr = "192.0.2.10:9443"
	badCSR := strings.Replace(string(mustCSR(t)), "-----BEGIN CERTIFICATE REQUEST-----\nMI", "-----BEGIN CERTIFICATE REQUEST-----\nMA", 1)
	for _, kind := range []string{"shared", "one-use"} {
		for _, tt := range []struct {
			name, tier, csr string
			want            map[string]int
		}{
			{"broken csr", "remote", badCSR, map[string]int{"shared": 400, "one-use": 400}},
			{"tier that is not remote", "local", string(mustCSR(t)), map[string]int{"shared": 400, "one-use": 401}},
			{"tier that is not configured", "other", string(mustCSR(t)), map[string]int{"shared": 400, "one-use": 401}},
		} {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				f := newJoinFixture(t)
				token := "shared-token"
				if kind == "one-use" {
					token = f.createToken(t, "remote").Token
				}
				live, err := f.wapi.registry.Register(worker.RegisterParams{Tier: tt.tier, AdvertiseAddr: addr})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := f.wapi.registry.Heartbeat(live.NodeID, "fp", live.Incarnation); err != nil {
					t.Fatal(err)
				}
				rec := f.join(t, workerapi.RegisterRequest{Token: token, Tier: tt.tier, AdvertiseAddr: addr, CSRPEM: tt.csr})
				if rec.Code != tt.want[kind] {
					t.Errorf("status = %d %s, want %d", rec.Code, rec.Body, tt.want[kind])
				}
				all, err := f.store.ListWorkers()
				if err != nil || len(all) != 1 || all[0].NodeID != live.NodeID || all[0].Status != "up" {
					t.Errorf("workers = %+v, %v; want only the live one, up", all, err)
				}
				if kind == "one-use" {
					joinedNode(t, f.join(t, workerapi.RegisterRequest{
						Token: token, Tier: "remote", AdvertiseAddr: "192.0.2.11:9443", CSRPEM: string(mustCSR(t))}))
				}
			})
		}
	}
}

// The answer to a one-use token that is not accepted does not say why.
func TestOneUseTokenRefusalsLookTheSame(t *testing.T) {
	f := newJoinFixture(t)
	created := f.createToken(t, "remote")
	expired := f.createToken(t, "remote")
	if _, err := f.store.DB().Exec(`UPDATE worker_join_tokens SET expires_at = ? WHERE id = ?`, time.Now().UTC().Add(-time.Second), expired.ID); err != nil {
		t.Fatal(err)
	}
	request := func(token, tier string) workerapi.RegisterRequest {
		return workerapi.RegisterRequest{Token: token, Tier: tier, AdvertiseAddr: "192.0.2.10:9443", CSRPEM: string(mustCSR(t))}
	}
	answers := map[string]*httptest.ResponseRecorder{
		"unknown":    f.join(t, request("nope", "remote")),
		"wrong tier": f.join(t, request(created.Token, "trusted")),
		"expired":    f.join(t, request(expired.Token, "remote")),
	}
	node := joinedNode(t, f.join(t, request(created.Token, "remote")))
	answers["used"] = f.join(t, request(created.Token, "remote"))
	for name, rec := range answers {
		if rec.Code != http.StatusUnauthorized || rec.Body.String() != answers["unknown"].Body.String() {
			t.Errorf("%s token = %d %q, want 401 %q", name, rec.Code, rec.Body, answers["unknown"].Body)
		}
	}

	events, err := f.store.ListAuditEvents("register_worker", 10, 0)
	if err != nil || len(events) != 1 || events[0].ResourceID != node {
		t.Fatalf("register_worker events = %+v, %v; want one for %s", events, err, node)
	}
	for _, want := range []string{created.ID, "remote", "192.0.2.10:9443"} {
		if !strings.Contains(events[0].Detail, want) {
			t.Errorf("detail %s does not name %q", events[0].Detail, want)
		}
	}
	if strings.Contains(events[0].Detail, created.Token) {
		t.Error("the audit log holds the token")
	}
}

// The hub accepts the join, the worker never sees the answer and is started
// again. Its token is used, but it is the same worker, so it gets in as the same
// node.
func TestWorkerThatLostTheJoinAnswerJoinsAgain(t *testing.T) {
	f := newJoinFixture(t)
	created := f.createToken(t, "remote")
	var calls atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			f.wapi.HandleRegister(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		f.wapi.HandleRegister(w, r)
	}))
	defer hub.Close()
	cfg := agent.Config{ServerURL: hub.URL, Token: created.Token, AdvertiseAddr: "192.0.2.10:9443", Tier: "remote", DataDir: t.TempDir()}

	if _, err := agent.Bootstrap(context.Background(), cfg); err == nil {
		t.Fatal("bootstrap succeeded although the answer was lost")
	}
	workers, err := f.store.ListWorkers()
	if err != nil || len(workers) != 1 {
		t.Fatalf("workers after the lost answer = %+v, %v; want one", workers, err)
	}
	ag, err := agent.Bootstrap(context.Background(), cfg)
	if err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	if ag.NodeID() != workers[0].NodeID {
		t.Errorf("node = %s, want the first one, %s", ag.NodeID(), workers[0].NodeID)
	}

	cfg.DataDir = t.TempDir()
	if _, err := agent.Bootstrap(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Errorf("another machine joined with the used token, or was not told why not: %v", err)
	}
}

func TestWorkerCertificateLastsADay(t *testing.T) {
	f := newJoinFixture(t)
	if f.wapi.certTTL != 24*time.Hour {
		t.Errorf("certificate lifetime = %s, want 24h", f.wapi.certTTL)
	}
}

func TestWorkerJoinTokenAdminAPI(t *testing.T) {
	f := newJoinFixture(t)
	dev := ctxUser(t, f.store, "dev", "developer")
	robot := *f.admin
	robot.PrincipalType = "service_account"

	for _, tt := range []struct {
		name string
		user *auth.ContextUser
		body string
		want int
	}{
		{"developer", dev, `{"tier":"remote"}`, http.StatusForbidden},
		{"service account", &robot, `{"tier":"remote"}`, http.StatusForbidden},
		{"no tier", f.admin, `{}`, http.StatusBadRequest},
		{"local tier", f.admin, `{"tier":"local"}`, http.StatusBadRequest},
		{"zero lifetime", f.admin, `{"tier":"remote","expires_in_seconds":0}`, http.StatusBadRequest},
		{"lifetime over a week", f.admin, `{"tier":"remote","expires_in_seconds":604801}`, http.StatusBadRequest},
		{"lifetime of a week", f.admin, `{"tier":"remote","expires_in_seconds":604800}`, http.StatusCreated},
	} {
		if rec := f.call(t, tt.user, http.MethodPost, "", tt.body, f.srv.handleCreateWorkerJoinToken); rec.Code != tt.want {
			t.Errorf("%s: create = %d %s, want %d", tt.name, rec.Code, rec.Body, tt.want)
		}
	}

	created := f.createToken(t, "remote")
	if ttl := created.ExpiresAt.Sub(created.CreatedAt); ttl != time.Hour {
		t.Errorf("default lifetime = %s, want 1h", ttl)
	}
	if rec := f.call(t, dev, http.MethodGet, "", "", f.srv.handleListWorkerJoinTokens); rec.Code != http.StatusForbidden {
		t.Errorf("list as developer = %d, want 403", rec.Code)
	}
	list := f.call(t, f.admin, http.MethodGet, "", "", f.srv.handleListWorkerJoinTokens)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), created.ID) {
		t.Errorf("list = %d %s, want it to hold %s", list.Code, list.Body, created.ID)
	}
	if strings.Contains(list.Body.String(), created.Token) || strings.Contains(list.Body.String(), joinTokenDigest(created.Token)) {
		t.Error("the list gives away the token or its digest")
	}

	if rec := f.call(t, dev, http.MethodDelete, created.ID, "", f.srv.handleRevokeWorkerJoinToken); rec.Code != http.StatusForbidden {
		t.Errorf("revoke as developer = %d, want 403", rec.Code)
	}
	for _, want := range []int{http.StatusNoContent, http.StatusNotFound} {
		if rec := f.call(t, f.admin, http.MethodDelete, created.ID, "", f.srv.handleRevokeWorkerJoinToken); rec.Code != want {
			t.Errorf("revoke = %d %s, want %d", rec.Code, rec.Body, want)
		}
	}
	for _, action := range []string{"create_worker_join_token", "revoke_worker_join_token"} {
		events, err := f.store.ListAuditEvents(action, 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range events {
			found = found || e.ResourceID == created.ID
			if !strings.Contains(e.Detail, `"tier":"`+created.Tier+`"`) {
				t.Errorf("%s does not say which tier: %s", action, e.Detail)
			}
			if strings.Contains(e.Detail, created.Token) {
				t.Errorf("%s holds the token", action)
			}
		}
		if !found {
			t.Errorf("no %s event for %s", action, created.ID)
		}
	}

	f.srv.SetWorkerRegistry(nil)
	if rec := f.call(t, f.admin, http.MethodPost, "", `{"tier":"remote"}`, f.srv.handleCreateWorkerJoinToken); rec.Code != http.StatusConflict {
		t.Errorf("create without worker hosting = %d, want 409", rec.Code)
	}
}
