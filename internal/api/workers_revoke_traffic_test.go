package api

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/worker"
)

// echoWorker stands in for a worker's data plane: it answers a plain request
// with its name and echoes the lines of an upgraded connection.
func echoWorker(t *testing.T, name string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			_, _ = io.WriteString(w, name)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		for {
			line, err := rw.ReadString('\n')
			if err != nil {
				return
			}
			_, _ = io.WriteString(conn, line)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type echoSession struct {
	net.Conn
	r *bufio.Reader
}

func openEchoSession(t *testing.T, front *httptest.Server, slug string) echoSession {
	t.Helper()
	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_, _ = io.WriteString(conn, "GET /app/"+slug+"/websocket HTTP/1.1\r\nHost: hub.example\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	session := echoSession{conn, bufio.NewReader(conn)}
	resp, err := http.ReadResponse(session.r, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	if !session.alive() {
		t.Fatal("session does not work before the revocation")
	}
	return session
}

func (s echoSession) alive() bool {
	_ = s.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(s, "ping\n"); err != nil {
		return false
	}
	line, err := s.r.ReadString('\n')
	return err == nil && line == "ping\n"
}

// Revoking a worker ends everything visitors have on it: the routes of fixed
// and elastic apps and the sessions already open. Another worker's stay, also
// when it enrolled on the same address in another tier.
func TestRevokeWorkerEndsItsTraffic(t *testing.T) {
	srv, reg, store := newWorkerAdminServer(t)
	prx := proxy.New()
	srv.proxy = prx
	ca, err := worker.OpenCA(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	dialer, err := worker.NewMTLSDialer(ca.ControlClientCertificate, ca.Pool())
	if err != nil {
		t.Fatal(err)
	}
	srv.SetWorkerCutter(dialer.(worker.WorkerCutter))
	admin := ctxUser(t, store, "ops", "admin")
	bad, good := echoWorker(t, "bad"), echoWorker(t, "good")

	var revoked string
	for _, host := range []struct {
		name, tier string
		server     *httptest.Server
	}{{"bad", "remote", bad}, {"good", "remote", good}, {"successor-good", "remote-2", bad}} {
		node, err := reg.Register(worker.RegisterParams{Tier: host.tier, AdvertiseAddr: host.server.Listener.Addr().String()})
		if err != nil {
			t.Fatal(err)
		}
		if host.name == "bad" {
			revoked = node.NodeID
		}
		transport, err := dialer.Transport(node)
		if err != nil {
			t.Fatal(err)
		}
		fixed, elastic := "fixed-"+host.name, "elastic-"+host.name
		if _, err := store.CreateApp(db.CreateAppParams{Slug: fixed, Name: fixed, OwnerID: admin.ID, Access: "public"}); err != nil {
			t.Fatal(err)
		}
		app, err := store.GetAppBySlug(fixed)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertReplica(db.UpsertReplicaParams{AppID: app.ID, Index: 0, Status: db.ReplicaStatusRunning, Provider: "remote_docker", Tier: host.tier, WorkerID: node.NodeID, EndpointURL: host.server.URL}); err != nil {
			t.Fatal(err)
		}
		prx.SetPoolSize(fixed, 1)
		if err := prx.RegisterReplica(fixed, 0, host.server.URL, transport, 1); err != nil {
			t.Fatal(err)
		}
		prx.SetPoolMode(elastic, config.IsolationGrouped, 4, 1)
		if err := prx.RegisterElasticWorker(elastic, 0, host.server.URL, transport, 1); err != nil {
			t.Fatal(err)
		}
	}
	front := httptest.NewServer(prx)
	defer front.Close()
	sessions := map[string]echoSession{}
	for _, host := range []string{"bad", "good", "successor-good"} {
		for _, slug := range []string{"fixed-" + host, "elastic-" + host} {
			sessions[slug] = openEchoSession(t, front, slug)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/workers/"+revoked+"/revoke", http.NoBody)
	req = withURLParam(req, "node_id", revoked)
	rec := httptest.NewRecorder()
	srv.handleRevokeWorker(rec, req.WithContext(auth.WithUser(req.Context(), admin)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body)
	}
	for slug, session := range sessions {
		keep := strings.HasSuffix(slug, "-good")
		if got := session.alive(); got != keep {
			t.Errorf("%s: open session alive = %v, want %v", slug, got, keep)
		}
		visitor := httptest.NewRecorder()
		prx.ServeHTTP(visitor, httptest.NewRequest(http.MethodGet, "/app/"+slug+"/", nil))
		if got := visitor.Body.String() == "bad" || visitor.Body.String() == "good"; got != keep {
			t.Errorf("%s: new visitor reaches the worker = %v, want %v", slug, got, keep)
		}
	}
}
