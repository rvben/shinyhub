package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/history"
)

type historyResp struct {
	WindowSeconds   int64     `json:"window_seconds"`
	IntervalSeconds int64     `json:"interval_seconds"`
	GeneratedAt     time.Time `json:"generated_at"`
	Series          struct {
		TS []int64 `json:"ts"`
		// Pointers, matching the wire: a null entry is a tick with no rate, not
		// a tick that measured zero. Decoding into []float64 would turn every
		// gap into a plausible idle reading and this test would bless it.
		CPU       []*float64 `json:"cpu"`
		RSS       []int64    `json:"rss"`
		Sessions  []int64    `json:"sessions"`
		Instances []int      `json:"instances"`
	} `json:"series"`
}

func seedHistoryApp(t *testing.T, store *db.Store) (token string) {
	t.Helper()
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: hash, Role: "developer"})
	u, _ := store.GetUserByUsername("owner")
	store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: u.ID})
	if _, err := store.DB().Exec("UPDATE apps SET created_at = '2025-01-01 00:00:00' WHERE slug = 'myapp'"); err != nil {
		t.Fatal(err)
	}
	token, _ = auth.IssueJWT(u.ID, "owner", "developer", "test-secret")
	return token
}

func TestGetMetricsHistory_ReturnsSeries(t *testing.T) {
	srv, store := newTestServer(t)
	token := seedHistoryApp(t, store)

	st := history.NewStore(12*time.Hour, 15*time.Second)
	now := time.Now().Unix()
	cpu10, cpu20 := 10.0, 20.0
	st.Append("myapp", history.Sample{TS: now - 15, CPU: &cpu10, RSS: 100, Sessions: 1, Instances: 1})
	st.Append("myapp", history.Sample{TS: now, CPU: &cpu20, RSS: 200, Sessions: 2, Instances: 2})
	srv.SetHistory(st)

	req := authedRequest(t, "GET", "/api/apps/myapp/metrics/history", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp historyResp
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.WindowSeconds != 43200 {
		t.Errorf("window_seconds = %d, want 43200", resp.WindowSeconds)
	}
	if resp.IntervalSeconds != 15 {
		t.Errorf("interval_seconds = %d, want 15", resp.IntervalSeconds)
	}
	if resp.GeneratedAt.IsZero() {
		t.Error("generated_at must identify the server's sample window")
	}
	if len(resp.Series.CPU) != 2 ||
		resp.Series.CPU[0] == nil || *resp.Series.CPU[0] != 10 ||
		resp.Series.CPU[1] == nil || *resp.Series.CPU[1] != 20 {
		t.Errorf("series.cpu = %v, want [10 20]", resp.Series.CPU)
	}
	if len(resp.Series.Instances) != 2 || resp.Series.Instances[1] != 2 {
		t.Errorf("series.instances = %v, want [...2]", resp.Series.Instances)
	}
}

func TestGetBatchMetricsHistory_ReturnsViewableSeriesAndTimestamp(t *testing.T) {
	srv, store := newTestServer(t)
	token := seedHistoryApp(t, store)
	st := history.NewStore(12*time.Hour, 15*time.Second)
	now := time.Now().Unix()
	cpu := 37.5
	oldCPU := 12.5
	st.Append("myapp", history.Sample{TS: now - 901, CPU: &oldCPU, RSS: 128, Instances: 1})
	st.Append("myapp", history.Sample{TS: now, CPU: &cpu, RSS: 256, Instances: 1})
	srv.SetHistory(st)

	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, authedRequest(t, "GET", "/api/apps/metrics/history?slugs=myapp,missing", nil, token))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		WindowSeconds   int64                     `json:"window_seconds"`
		IntervalSeconds int64                     `json:"interval_seconds"`
		GeneratedAt     time.Time                 `json:"generated_at"`
		History         map[string]history.Series `json:"history"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.GeneratedAt.IsZero() || resp.GeneratedAt.Location() != time.UTC {
		t.Errorf("generated_at = %v, want a UTC timestamp", resp.GeneratedAt)
	}
	if resp.WindowSeconds != 900 || resp.IntervalSeconds != 15 {
		t.Errorf("window/interval = %d/%d, want 900/15", resp.WindowSeconds, resp.IntervalSeconds)
	}
	series, ok := resp.History["myapp"]
	if !ok || len(series.CPU) != 1 || series.CPU[0] == nil || *series.CPU[0] != cpu {
		t.Errorf("history[myapp] = %#v", series)
	}
	if _, leaked := resp.History["missing"]; leaked {
		t.Error("unknown app must not appear in batch history")
	}
}

func TestGetMetricsHistory_KnownAppNoSamplesEmptySeries(t *testing.T) {
	srv, store := newTestServer(t)
	token := seedHistoryApp(t, store)
	srv.SetHistory(history.NewStore(12*time.Hour, 15*time.Second))

	req := authedRequest(t, "GET", "/api/apps/myapp/metrics/history", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	// Empty series must marshal as [] (non-nil) so the JS consumer never sees null.
	if body := rec.Body.String(); !strings.Contains(body, `"cpu":[]`) || !strings.Contains(body, `"ts":[]`) {
		t.Errorf("empty series must marshal arrays as [], got %s", body)
	}
}

func TestGetMetricsHistory_DisabledReturnsEmptySeries(t *testing.T) {
	srv, store := newTestServer(t)
	token := seedHistoryApp(t, store)
	// No SetHistory: collection disabled / not wired.

	req := authedRequest(t, "GET", "/api/apps/myapp/metrics/history", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp historyResp
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.WindowSeconds != 0 {
		t.Errorf("window_seconds = %d, want 0 when disabled", resp.WindowSeconds)
	}
	if resp.Series.CPU == nil {
		t.Error("series.cpu must be non-nil ([]) even when disabled")
	}
}

func TestGetMetricsHistory_NotFound(t *testing.T) {
	srv, store := newTestServer(t)
	token, _ := seedUserAndJWT(t, store, "alice", "admin")
	srv.SetHistory(history.NewStore(12*time.Hour, 15*time.Second))

	req := authedRequest(t, "GET", "/api/apps/nonexistent/metrics/history", nil, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for unknown app, got %d", rec.Code)
	}
}

// The samples are kept per slug and per server instance, so deleting an app
// leaves them behind. The app that takes the slug next must not show them.
func TestMetricsHistoryStartsWithTheApp(t *testing.T) {
	srv, store := newTestServer(t)
	token := seedHistoryApp(t, store)
	st := history.NewStore(12*time.Hour, 15*time.Second)
	srv.SetHistory(st)

	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, authedRequest(t, "DELETE", "/api/apps/myapp", nil, token))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	owner, err := store.GetUserByUsername("owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "Next", OwnerID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug("myapp")
	if err != nil {
		t.Fatal(err)
	}
	if age := time.Since(app.CreatedAt).Abs(); age > time.Hour {
		t.Fatalf("created_at reads as %v, %v away from now", app.CreatedAt, age)
	}

	created := app.CreatedAt.Unix()
	for sessions, ts := range []int64{created - 60, created, created + 1} {
		st.Append("myapp", history.Sample{TS: ts, Sessions: int64(sessions + 1), Instances: 1})
	}

	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, authedRequest(t, "GET", "/api/apps/myapp/metrics/history", nil, token))
	var one historyResp
	if err := json.Unmarshal(rec.Body.Bytes(), &one); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	if got := one.Series.Sessions; len(got) != 1 || got[0] != 3 {
		t.Errorf("app history has sessions %v, want only the app's own sample 3", got)
	}

	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, authedRequest(t, "GET", "/api/apps/metrics/history?slugs=myapp", nil, token))
	var batch struct {
		History map[string]history.Series `json:"history"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &batch); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	if got := batch.History["myapp"].Sessions; len(got) != 1 || got[0] != 3 {
		t.Errorf("batch history has sessions %v, want only the app's own sample 3", got)
	}
}
