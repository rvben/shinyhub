package api

import (
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/lifecycle"
	"github.com/rvben/shinyhub/internal/worker"
)

// recordingDialer sends every worker's traffic to a handler of its own.
type recordingDialer struct {
	mu     sync.Mutex
	dialed []string
	calls  map[string][]string
	status map[string]int // by node or by path
	server *httptest.Server
}

func newRecordingDialer(t *testing.T) *recordingDialer {
	t.Helper()
	d := &recordingDialer{calls: map[string][]string{}, status: map[string]int{}}
	d.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		node := r.Host
		d.mu.Lock()
		d.calls[node] = append(d.calls[node], r.Method+" "+r.URL.Path)
		status := cmp.Or(d.status[r.URL.Path], d.status[node])
		d.mu.Unlock()
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(d.server.Close)
	return d
}

type hostTransport struct {
	node string
	next http.RoundTripper
}

func (h hostTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = h.node
	return h.next.RoundTrip(r)
}

func (d *recordingDialer) DialWorker(w db.Worker) (*http.Client, string, error) {
	d.mu.Lock()
	d.dialed = append(d.dialed, w.NodeID)
	d.mu.Unlock()
	return &http.Client{Transport: hostTransport{w.NodeID, d.server.Client().Transport}}, d.server.URL, nil
}

func (d *recordingDialer) Transport(db.Worker) (http.RoundTripper, error) {
	return d.server.Client().Transport, nil
}

// Deleting an app has every worker that is up delete the files of exactly that
// app. Workers that are down, revoked or failing do not hold the deletion up,
// and are asked again once they are up, except for a revoked one.
func TestDeleteAppRemovesItsFilesFromWorkers(t *testing.T) {
	srv, reg, store := newWorkerAdminServer(t)
	admin := ctxUser(t, store, "ops", "admin")
	dialer := newRecordingDialer(t)
	srv.SetWorkerDialer(dialer)

	node := map[string]string{}
	for i, name := range []string{"up", "failing", "down", "revoked"} {
		w, err := reg.Register(worker.RegisterParams{Name: name, Tier: "remote", AdvertiseAddr: "192.0.2." + strconv.Itoa(i+1) + ":9443"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := reg.Heartbeat(w.NodeID, "f", w.Incarnation); err != nil {
			t.Fatal(err)
		}
		node[name] = w.NodeID
	}
	if err := reg.MarkDown(node["down"]); err != nil {
		t.Fatal(err)
	}
	if err := reg.Revoke(node["revoked"]); err != nil {
		t.Fatal(err)
	}
	dialer.status[node["failing"]] = http.StatusInternalServerError

	if _, err := store.CreateApp(db.CreateAppParams{Slug: "report", Name: "report", OwnerID: admin.ID, Access: "private"}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug("report")
	if err != nil {
		t.Fatal(err)
	}
	req := withURLParam(httptest.NewRequest(http.MethodDelete, "/api/apps/report", nil), "slug", "report")
	rec := httptest.NewRecorder()
	srv.handleDeleteApp(rec, req.WithContext(auth.WithUser(req.Context(), admin)))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	if _, err := store.GetAppBySlug("report"); err == nil {
		t.Error("the app is still there")
	}

	want := "DELETE /v1/apps/report/" + strconv.FormatInt(app.ID, 10)
	for _, name := range []string{"up", "failing"} {
		if got := dialer.calls[node[name]]; len(got) != 1 || got[0] != want {
			t.Errorf("worker %s got %v, want one %q", name, got, want)
		}
	}
	if len(dialer.dialed) != 2 {
		t.Errorf("dialed %v, want only the workers that are up", dialer.dialed)
	}

	owed := func() (names []string) {
		t.Helper()
		for _, name := range []string{"up", "failing", "down", "revoked"} {
			removals, err := store.ListWorkerAppRemovals(node[name])
			if err != nil {
				t.Fatal(err)
			}
			if len(removals) > 0 {
				names = append(names, name)
			}
		}
		return names
	}
	if got := owed(); !slices.Equal(got, []string{"failing", "down"}) {
		t.Errorf("workers that still have to remove files: %v", got)
	}
	dialer.status[node["failing"]] = 0
	if _, _, err := reg.Heartbeat(node["down"], "f", 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); srv.RunWorkerAppRemovals(ctx, time.Hour) }()
	for deadline := time.Now().Add(5 * time.Second); len(owed()) > 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := owed(); len(got) != 0 {
		t.Errorf("workers that never removed the files: %v", got)
	}
	if got := dialer.calls[node["down"]]; len(got) != 1 || got[0] != want {
		t.Errorf("worker that came back got %v, want one %q", got, want)
	}
}

// A deletion that the server finishes after a restart reaches the workers too.
func TestInterruptedAppDeletionReachesWorkers(t *testing.T) {
	srv, reg, store := newWorkerAdminServer(t)
	admin := ctxUser(t, store, "ops", "admin")
	w, err := reg.Register(worker.RegisterParams{Tier: "remote", AdvertiseAddr: "192.0.2.1:9443"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "report", Name: "report", OwnerID: admin.ID, Access: "private"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "report", Status: "deleting"}); err != nil {
		t.Fatal(err)
	}
	srv.cfg.Storage.AppDataDir = t.TempDir()
	lifecycle.ReconcileDeletingApps(t.Context(), store, srv.cfg, nil)
	if removals, err := store.ListWorkerAppRemovals(w.NodeID); err != nil || len(removals) != 1 || removals[0].Slug != "report" {
		t.Errorf("the worker has to remove %v, %v; want the app", removals, err)
	}
}

// One app whose files a worker cannot remove does not keep the files of the
// apps deleted after it on that worker.
func TestWorkerAppRemovalsGoOnPastAFailingOne(t *testing.T) {
	srv, reg, store := newWorkerAdminServer(t)
	admin := ctxUser(t, store, "ops", "admin")
	w, err := reg.Register(worker.RegisterParams{Tier: "remote", AdvertiseAddr: "192.0.2.1:9443"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := reg.Heartbeat(w.NodeID, "f", 0); err != nil {
		t.Fatal(err)
	}
	dialer := newRecordingDialer(t)
	srv.SetWorkerDialer(dialer)
	for _, slug := range []string{"stuck", "later"} {
		if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: admin.ID, Access: "private"}); err != nil {
			t.Fatal(err)
		}
		app, err := store.GetAppBySlug(slug)
		if err != nil {
			t.Fatal(err)
		}
		if slug == "stuck" {
			dialer.status["/v1/apps/stuck/"+strconv.FormatInt(app.ID, 10)] = http.StatusInternalServerError
		}
		if err := store.DeleteApp(slug); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	srv.RunWorkerAppRemovals(ctx, time.Hour)
	left, err := store.ListWorkerAppRemovals(w.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].Slug != "stuck" {
		t.Errorf("removals still asked for = %+v, want only the one that failed", left)
	}
}
