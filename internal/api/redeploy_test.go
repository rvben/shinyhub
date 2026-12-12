package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
)

// TestDeployLock_SerializesSameSlug proves that two goroutines acquiring the
// per-slug deploy lock for the SAME slug are forced to run sequentially,
// while two different slugs run independently. This is the invariant that
// guards every deploy/restart/rollback/stop/delete code path against the
// state-corruption you get when two of them mutate the same app at once.
func TestDeployLock_SerializesSameSlug(t *testing.T) {
	s := &Server{cfg: &config.Config{}, appOperationLockDir: t.TempDir()}

	var inFlight, maxObserved int32
	work := func() {
		now := atomic.AddInt32(&inFlight, 1)
		for {
			cur := atomic.LoadInt32(&maxObserved)
			if cur >= now || atomic.CompareAndSwapInt32(&maxObserved, cur, now) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		atomic.AddInt32(&inFlight, -1)
	}

	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release := s.acquireDeployLock("same-slug")
			defer release()
			work()
		}()
	}
	wg.Wait()
	if got := atomic.LoadInt32(&maxObserved); got != 1 {
		t.Fatalf("same-slug acquisitions overlapped: peak in-flight=%d, want 1", got)
	}
}

func TestDeployLock_DifferentSlugsIndependent(t *testing.T) {
	s := &Server{cfg: &config.Config{}, appOperationLockDir: t.TempDir()}

	const slugs = 4
	start := make(chan struct{})
	var ready sync.WaitGroup
	ready.Add(slugs)
	for i := range slugs {
		go func() {
			release := s.acquireDeployLock("slug-" + string(rune('a'+i)))
			defer release()
			ready.Done()
			<-start
		}()
	}
	ready.Wait()
	// All 4 different-slug locks were acquired without serialization. Release.
	close(start)
}

// TestRedeployInFlight_Lifecycle covers the marker the PATCH handler sets
// synchronously before launching the async redeploy, so a --wait client never
// mistakes the still-"running" app row for a completed pool restart.
func TestRedeployInFlight_Lifecycle(t *testing.T) {
	s := &Server{cfg: &config.Config{}}
	if s.isRedeployInFlight("demo") {
		t.Fatal("a fresh slug must not be reported in flight")
	}
	s.markRedeployInFlight("demo")
	if !s.isRedeployInFlight("demo") {
		t.Fatal("after mark, the slug must be reported in flight")
	}
	if s.isRedeployInFlight("other") {
		t.Fatal("marking one slug must not report another in flight")
	}
	s.clearRedeployInFlight("demo")
	if s.isRedeployInFlight("demo") {
		t.Fatal("after clear, the slug must not be reported in flight")
	}
}

// TestHandleGetApp_AdvertisesRedeployInFlight proves the GET response carries
// the marker so a polling client can distinguish "pool already cycled" from
// "redeploy still in flight" even while app.status stays "running".
func TestHandleGetApp_AdvertisesRedeployInFlight(t *testing.T) {
	store := dbtest.New(t)
	hash, _ := testHashPassword("pass")
	if err := store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "demo", Name: "Demo", OwnerID: 1}); err != nil {
		t.Fatal(err)
	}

	srv := NewStandalone(&config.Config{Auth: config.AuthConfig{Secret: "test-secret"}}, store, nil, nil)
	srv.markRedeployInFlight("demo")

	token, _ := auth.IssueJWT(1, "bob", "admin", "test-secret")
	req := httptest.NewRequest("GET", "/api/apps/demo", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		RedeployInFlight bool `json:"redeploy_in_flight"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.RedeployInFlight {
		t.Fatalf("GET app must advertise redeploy_in_flight while marked; body=%s", rec.Body.String())
	}
}

// TestPatchApp_ResourceLimitChangeTriggersRedeploy proves a memory/cpu limit
// change on a running app cycles the pool (so the new cgroup ceiling reaches the
// running replicas), the same way a replica-count change does. A blocking deploy
// hook makes the asynchronous lifecycle visible without pre-holding the app lock:
// PATCH now owns that lock while committing lifecycle settings, so doing so would
// correctly block the request itself.
func TestPatchApp_ResourceLimitChangeTriggersRedeploy(t *testing.T) {
	const slug = "limited"
	store, app := newRedeployTestStore(t, slug, "running")
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	s := NewStandalone(&config.Config{Auth: config.AuthConfig{Secret: "test-secret"}}, store,
		nil, proxy.New())
	entered := make(chan struct{})
	unblock := make(chan struct{})
	s.SetDeployRunForTest(func(deploy.Params) (*deploy.PoolResult, error) {
		close(entered)
		<-unblock
		return &deploy.PoolResult{}, nil
	})

	patch := map[string]any{"cpu_quota_percent": 150}
	body, _ := json.Marshal(patch)
	token, _ := auth.IssueJWT(1, "bob", "admin", "test-secret")
	req := httptest.NewRequest("PATCH", "/api/apps/"+slug, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("PATCH cpu_quota_percent: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("resource-limit PATCH did not launch the pool redeploy")
	}
	if !s.isRedeployInFlight(slug) {
		t.Fatal("a resource-limit change on a running app must mark redeploy_in_flight (cycle the pool)")
	}
	close(unblock)
}

func TestPatchApp_WarmSparesReconcileLiveWithoutRedeploy(t *testing.T) {
	const slug = "warm-live"
	store, app := newRedeployTestStore(t, slug, "running")
	if _, err := store.PatchAppSettings(db.PatchAppSettingsParams{
		Slug: slug, SetWorkerIsolation: true, WorkerIsolation: "per_session",
		SetWorkerMaxWorkers: true, WorkerMaxWorkers: 3,
	}); err != nil {
		t.Fatal(err)
	}
	prx := proxy.New()
	spawned := make(chan int, 1)
	prx.SetSpawnFunc(func(_ string, slotID int) { spawned <- slotID })
	s := NewStandalone(&config.Config{Auth: config.AuthConfig{Secret: "test-secret"}}, store, nil, prx)

	body := []byte(`{"worker_warm_spares":1}`)
	token, _ := auth.IssueJWT(app.OwnerID, "bob", "admin", "test-secret")
	req := httptest.NewRequest("PATCH", "/api/apps/"+slug, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH warm_spares: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if s.isRedeployInFlight(slug) {
		t.Fatal("a warm-target-only edit must preserve active sessions, not redeploy the pool")
	}
	select {
	case <-spawned:
	case <-time.After(time.Second):
		t.Fatal("running elastic app did not reconcile its new warm-spare target")
	}
}

func TestPatchApp_WarmSparesDoesNotBootStoppedApp(t *testing.T) {
	const slug = "warm-stopped"
	store, app := newRedeployTestStore(t, slug, "stopped")
	if _, err := store.PatchAppSettings(db.PatchAppSettingsParams{
		Slug: slug, SetWorkerIsolation: true, WorkerIsolation: "per_session",
		SetWorkerMaxWorkers: true, WorkerMaxWorkers: 3,
	}); err != nil {
		t.Fatal(err)
	}
	prx := proxy.New()
	spawned := make(chan int, 1)
	prx.SetSpawnFunc(func(_ string, slotID int) { spawned <- slotID })
	s := NewStandalone(&config.Config{Auth: config.AuthConfig{Secret: "test-secret"}}, store, nil, prx)

	body := []byte(`{"worker_warm_spares":1}`)
	token, _ := auth.IssueJWT(app.OwnerID, "bob", "admin", "test-secret")
	req := httptest.NewRequest("PATCH", "/api/apps/"+slug, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH warm_spares: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	select {
	case slotID := <-spawned:
		t.Fatalf("settings edit booted stopped app worker slot %d", slotID)
	case <-time.After(30 * time.Millisecond):
	}
}

// A worker-settings edit on an app that is not running is metadata only: the
// next request must still take the wake path. An elastic pool created by the
// edit would claim the request for an on-demand spawn, which is refused for
// an app that is not running, so the app could never be woken by a visitor.
func TestPatchApp_WorkerSettingsOnIdleAppKeepWakePath(t *testing.T) {
	for _, tc := range []struct {
		name, status, stored, body string
	}{
		{"hibernated app switched to grouped", "hibernated", "",
			`{"worker_isolation":"grouped","worker_grouped_size":5,"worker_max_workers":2,"worker_warm_spares":1}`},
		{"hibernated elastic app given a warm spare", "hibernated", "per_session",
			`{"worker_warm_spares":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const slug = "idle-settings"
			store, app := newRedeployTestStore(t, slug, tc.status)
			if tc.stored != "" {
				if _, err := store.PatchAppSettings(db.PatchAppSettingsParams{
					Slug: slug, SetWorkerIsolation: true, WorkerIsolation: tc.stored,
					SetWorkerMaxWorkers: true, WorkerMaxWorkers: 3,
				}); err != nil {
					t.Fatal(err)
				}
			}
			prx := proxy.New()
			woken := make(chan string, 1)
			prx.SetWakeTrigger(func(_ context.Context, s string) {
				select {
				case woken <- s:
				default:
				}
			})
			spawned := make(chan int, 1)
			prx.SetSpawnFunc(func(_ string, slotID int) {
				select {
				case spawned <- slotID:
				default:
				}
			})
			s := NewStandalone(&config.Config{Auth: config.AuthConfig{Secret: "test-secret"}}, store, nil, prx)

			token, _ := auth.IssueJWT(app.OwnerID, "bob", "admin", "test-secret")
			req := httptest.NewRequest("PATCH", "/api/apps/"+slug, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			s.Router().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("PATCH worker settings: got %d, want 200: %s", rec.Code, rec.Body.String())
			}

			page := httptest.NewRequest("GET", "/app/"+slug+"/", nil)
			page.Header.Set("Sec-Fetch-Dest", "document")
			page.Header.Set("Accept", "text/html")
			prx.ServeHTTP(httptest.NewRecorder(), page)

			select {
			case got := <-woken:
				if got != slug {
					t.Fatalf("woke %q, want %q", got, slug)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("a request for the idle app did not trigger a wake after the settings edit")
			}
			select {
			case slotID := <-spawned:
				t.Fatalf("request for an idle app spawned elastic worker slot %d instead of waking the app", slotID)
			case <-time.After(30 * time.Millisecond):
			}
		})
	}
}

// TestPatchApp_ReplicasUnchanged_NoRedeployNoAudit proves that PATCHing
// replicas to the value the pool already runs at is a no-op: it neither
// cycles the pool nor writes a phantom update_app audit event. A real change
// adds replicas incrementally and names the field in the audit detail.
func TestPatchApp_ReplicasUnchanged_NoRedeployNoAudit(t *testing.T) {
	const slug = "replicas-noop"
	store, app := newRedeployTestStore(t, slug, "running")
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppReplicas(app.ID, 2); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := store.UpsertReplica(db.UpsertReplicaParams{
			AppID: app.ID, Index: i, Status: "running", DesiredState: "running",
		}); err != nil {
			t.Fatal(err)
		}
	}

	s := NewStandalone(&config.Config{Auth: config.AuthConfig{Secret: "test-secret"}}, store, nil, proxy.New())
	entered := make(chan struct{}, 1)
	s.deployReplica = func(p deploy.Params, index int) (*deploy.Result, error) {
		entered <- struct{}{}
		return recordTestReplicaStart(p, deploy.Result{Index: index, PID: 4242, Port: 9100 + index})
	}
	token, _ := auth.IssueJWT(app.OwnerID, "bob", "admin", "test-secret")

	patch := func(body map[string]any) {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest("PATCH", "/api/apps/"+slug, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH %v: got %d, want 200: %s", body, rec.Code, rec.Body.String())
		}
	}
	countUpdateApp := func() int {
		events, _ := store.ListAuditEvents("", 50, 0)
		n := 0
		for _, e := range events {
			if e.Action == "update_app" && e.ResourceID == slug {
				n++
			}
		}
		return n
	}
	redeployed := func() bool {
		select {
		case <-entered:
			return true
		case <-time.After(150 * time.Millisecond):
			return false
		}
	}

	patch(map[string]any{"replicas": 2})
	if redeployed() {
		t.Error("unchanged replicas triggered a pool redeploy")
	}
	if s.isRedeployInFlight(slug) {
		t.Error("unchanged replicas left redeploy_in_flight set")
	}
	if n := countUpdateApp(); n != 0 {
		t.Errorf("no-op replicas PATCH logged %d update_app events, want 0", n)
	}

	patch(map[string]any{"replicas": 3})
	if !redeployed() {
		t.Fatal("changed replicas did not start an additional replica")
	}
	waitResize(t, func() bool { return !s.isRedeployInFlight(slug) })
	if n := countUpdateApp(); n != 1 {
		t.Errorf("real replicas change logged %d update_app events, want 1", n)
	}
	events, _ := store.ListAuditEvents("update_app", 10, 0)
	if len(events) == 0 || !strings.Contains(events[0].Detail, "replicas") {
		t.Errorf("audit detail missing replicas: %+v", events)
	}
}

// TestPatchApp_PlacementUnchanged_NoRedeployNoAudit proves that PATCHing
// placement to the map the pool already runs is a no-op even though the keys
// arrive in a different order, since comparison is by value, not by the raw
// JSON string. Incremental changes and their audit are covered by live_placement_test.
func TestPatchApp_PlacementUnchanged_NoRedeployNoAudit(t *testing.T) {
	const slug = "placement-noop"
	store, app := newRedeployTestStore(t, slug, "running")
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.SetAppPlacement(app.ID, `{"local":1,"burst":2}`, 3); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Auth: config.AuthConfig{Secret: "test-secret"},
		Runtime: config.RuntimeConfig{
			MaxReplicas: 8,
			Tiers: []config.TierConfig{
				{Name: "local", Runtime: "native"},
				{Name: "burst", Runtime: "docker"},
			},
		},
	}
	s := NewStandalone(cfg, store, nil, proxy.New())
	entered := make(chan struct{}, 1)
	s.SetDeployRunForTest(func(deploy.Params) (*deploy.PoolResult, error) {
		entered <- struct{}{}
		return &deploy.PoolResult{}, nil
	})
	token, _ := auth.IssueJWT(app.OwnerID, "bob", "admin", "test-secret")

	patch := func(body map[string]any) {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest("PATCH", "/api/apps/"+slug, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH %v: got %d, want 200: %s", body, rec.Code, rec.Body.String())
		}
	}
	countUpdateApp := func() int {
		events, _ := store.ListAuditEvents("", 50, 0)
		n := 0
		for _, e := range events {
			if e.Action == "update_app" && e.ResourceID == slug {
				n++
			}
		}
		return n
	}
	redeployed := func() bool {
		select {
		case <-entered:
			return true
		case <-time.After(150 * time.Millisecond):
			return false
		}
	}

	// Same map, keys reordered on the wire: still a no-op.
	patch(map[string]any{"placement": map[string]int{"burst": 2, "local": 1}})
	if redeployed() {
		t.Error("unchanged placement triggered a pool redeploy")
	}
	if s.isRedeployInFlight(slug) {
		t.Error("unchanged placement left redeploy_in_flight set")
	}
	if n := countUpdateApp(); n != 0 {
		t.Errorf("no-op placement PATCH logged %d update_app events, want 0", n)
	}
}

// TestPatchApp_WorkerIsolationUnchanged_NoRedeployNoAudit proves that PATCHing
// a worker dial to the value it already holds is a no-op, matching the
// replicas/placement/resource-limit gate above. A real change still
// redeploys and audits.
func TestPatchApp_WorkerIsolationUnchanged_NoRedeployNoAudit(t *testing.T) {
	const slug = "worker-noop"
	store, app := newRedeployTestStore(t, slug, "running")
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PatchAppSettings(db.PatchAppSettingsParams{
		Slug: slug, SetWorkerIsolation: true, WorkerIsolation: "per_session",
		SetWorkerMaxWorkers: true, WorkerMaxWorkers: 3,
	}); err != nil {
		t.Fatal(err)
	}

	s := NewStandalone(&config.Config{Auth: config.AuthConfig{Secret: "test-secret"}}, store, nil, proxy.New())
	entered := make(chan struct{}, 1)
	s.SetDeployRunForTest(func(deploy.Params) (*deploy.PoolResult, error) {
		entered <- struct{}{}
		return &deploy.PoolResult{}, nil
	})
	token, _ := auth.IssueJWT(app.OwnerID, "bob", "admin", "test-secret")

	patch := func(body map[string]any) {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest("PATCH", "/api/apps/"+slug, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH %v: got %d, want 200: %s", body, rec.Code, rec.Body.String())
		}
	}
	countUpdateApp := func() int {
		events, _ := store.ListAuditEvents("", 50, 0)
		n := 0
		for _, e := range events {
			if e.Action == "update_app" && e.ResourceID == slug {
				n++
			}
		}
		return n
	}
	redeployed := func() bool {
		select {
		case <-entered:
			return true
		case <-time.After(150 * time.Millisecond):
			return false
		}
	}

	patch(map[string]any{"worker_isolation": "per_session"})
	if redeployed() {
		t.Error("unchanged worker_isolation triggered a pool redeploy")
	}
	if s.isRedeployInFlight(slug) {
		t.Error("unchanged worker_isolation left redeploy_in_flight set")
	}
	if n := countUpdateApp(); n != 0 {
		t.Errorf("no-op worker_isolation PATCH logged %d update_app events, want 0", n)
	}

	patch(map[string]any{"worker_isolation": "grouped", "worker_grouped_size": 2})
	// The asynchronous redeploy reads from the database before entering the
	// runner. Allow PostgreSQL to finish those reads under integration-test load.
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("changed worker_isolation did not trigger a pool redeploy")
	}
	if n := countUpdateApp(); n != 1 {
		t.Errorf("real worker_isolation change logged %d update_app events, want 1", n)
	}
	events, _ := store.ListAuditEvents("update_app", 10, 0)
	if len(events) == 0 || !strings.Contains(events[0].Detail, "worker_isolation") {
		t.Errorf("audit detail missing worker_isolation: %+v", events)
	}
}

// newRedeployTestStore returns an in-memory store seeded with one admin user
// and an app at the given status, plus the app row, for redeployApp tests.
func newRedeployTestStore(t *testing.T, slug, status string) (*db.Store, *db.App) {
	t.Helper()
	store := dbtest.New(t)
	hash, _ := testHashPassword("pass")
	if err := store.CreateUser(db.CreateUserParams{Username: "bob", PasswordHash: hash, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: status}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatal(err)
	}
	return store, app
}

// armRedeploySeq launches the next settings redeploy seq for slug the way a
// committed pool-shape PATCH does, and returns it.
// armRedeploySeq launches a seq that needs the whole pool cycled, as a
// placement, resource or worker change does.
func armRedeploySeq(t *testing.T, store *db.Store, slug string) int64 {
	t.Helper()
	return armSeq(t, store, slug, `UPDATE apps SET redeploy_seq_launched = redeploy_seq_launched + 1, redeploy_full_seq = redeploy_seq_launched + 1 WHERE slug = ?`)
}

// armResizeSeq launches a replica-count-only seq, served by a live resize.
func armResizeSeq(t *testing.T, store *db.Store, slug string) int64 {
	t.Helper()
	return armSeq(t, store, slug, `UPDATE apps SET redeploy_seq_launched = redeploy_seq_launched + 1 WHERE slug = ?`)
}

func armSeq(t *testing.T, store *db.Store, slug, arm string) int64 {
	t.Helper()
	if _, err := store.DB().Exec(arm, slug); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatal(err)
	}
	return app.RedeploySeqLaunched
}

// TestRedeployApp_BlocksUntilLockFreeThenClears proves the async redeploy waits
// for the per-slug deploy lock rather than skipping when an UNRELATED operation
// (upload deploy, restart, rollback, stop, delete) holds it. Skipping would
// drop the replica change entirely and either wedge the in-flight marker (if it
// never cleared) or falsely report the pool ready (if it cleared). The marker
// must stay set while the holder runs, and only clear once the redeploy
// actually gets its turn.
func TestRedeployApp_BlocksUntilLockFreeThenClears(t *testing.T) {
	const slug = "busy-app"
	// status "stopped" makes redeployApp short-circuit after it finally
	// acquires the lock, so the test exercises the lock-wait + marker balance
	// without needing a live process manager.
	store, _ := newRedeployTestStore(t, slug, "stopped")
	s := NewStandalone(&config.Config{}, store, nil, nil)
	seq := armRedeploySeq(t, store, slug)

	// An unrelated operation holds the deploy lock for this slug.
	release := s.acquireDeployLock(slug)

	s.markRedeployInFlight(slug)
	done := make(chan struct{})
	go func() {
		s.redeployApp(slug, seq)
		close(done)
	}()

	// While the lock is held, redeployApp must block: the marker stays set and
	// the goroutine has not returned.
	time.Sleep(50 * time.Millisecond)
	if !s.isRedeployInFlight(slug) {
		release()
		t.Fatal("redeployApp cleared the marker while the deploy lock was held; " +
			"it must block until the holder releases, not skip-and-clear")
	}
	select {
	case <-done:
		release()
		t.Fatal("redeployApp returned while the deploy lock was held; it must wait for the holder")
	default:
	}

	// Once the holder releases, redeployApp proceeds and clears the marker.
	release()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("redeployApp did not complete after the deploy lock was released")
	}
	if s.isRedeployInFlight(slug) {
		t.Fatal("redeployApp completed but left redeploy_in_flight set")
	}
}

// TestRedeployApp_DoesNotResurrectStoppedApp proves that when a concurrent stop
// (or hibernate/delete) changes the app away from running while the redeploy is
// waiting for the deploy lock, the redeploy honours that terminal intent
// instead of cycling the pool back up. Without the guard the blocking redeploy
// would always win the race and resurrect an app the operator just tore down.
func TestRedeployApp_DoesNotResurrectStoppedApp(t *testing.T) {
	const slug = "torn-down"
	store, app := newRedeployTestStore(t, slug, "stopped")
	// A live (promoted) deployment exists, so without the status guard
	// redeployApp would reach deploy.Run and (failing to boot the empty bundle)
	// drive the app to "degraded" - an observable resurrection attempt.
	// ListDeployments excludes pending rows, so the deployment must be promoted.
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	s := NewStandalone(&config.Config{}, store, process.NewManager(t.TempDir(), process.NewNativeRuntime()), proxy.New())

	seq := armRedeploySeq(t, store, slug)
	s.markRedeployInFlight(slug)
	s.redeployApp(slug, seq)

	got, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "stopped" {
		t.Fatalf("redeployApp altered a stopped app to %q; a concurrent stop must win over a queued replica redeploy", got.Status)
	}
	if got.LastRedeploy == nil || got.LastRedeploy.Seq != seq || got.LastRedeploy.Outcome != db.RedeploySkipped || got.LastRedeploy.Reason != "not_running" {
		t.Fatalf("last_redeploy = %+v, want seq %d skipped/not_running", got.LastRedeploy, seq)
	}
	if s.isRedeployInFlight(slug) {
		t.Fatal("redeployApp must clear the marker even when it skips a torn-down app")
	}
}

// TestRedeployInFlight_RefcountedAcrossCoalescedMarks proves the in-flight
// marker is reference counted: a coalesced second PATCH marks again, and its
// goroutine then clears one reference, but the marker must stay set while the
// FIRST redeploy is still cycling the pool. Only the last clear (the active
// pool-cycler completing) reports the pool idle. Without refcounting the
// coalesced clear would prematurely advertise the pool ready and a --wait
// client would return against the old pool.
func TestRedeployInFlight_RefcountedAcrossCoalescedMarks(t *testing.T) {
	s := &Server{cfg: &config.Config{}}
	const slug = "demo"
	s.markRedeployInFlight(slug)  // first PATCH
	s.markRedeployInFlight(slug)  // second (coalesced) PATCH
	s.clearRedeployInFlight(slug) // second goroutine completes and clears one ref
	if !s.isRedeployInFlight(slug) {
		t.Fatal("first redeploy still cycling the pool; marker must remain set " +
			"until its goroutine clears the last reference")
	}
	s.clearRedeployInFlight(slug) // first redeploy completes
	if s.isRedeployInFlight(slug) {
		t.Fatal("after the last clear the pool is idle and must report not in flight")
	}
}

func TestSessionReloadPauseExcludesAdmittedAndNewOperations(t *testing.T) {
	s := &Server{cfg: &config.Config{}, appOperationLockDir: t.TempDir()}
	active := s.acquireDeployLock("dashboard")
	if release, ok := s.TryPauseAppOperations(); ok {
		release()
		t.Fatal("reload crossed an admitted operation")
	}
	active()
	release, ok := s.TryPauseAppOperations()
	if !ok {
		t.Fatal("idle fleet could not pause")
	}
	defer release()
	if operation, ok := s.TryAcquireAppOperation("dashboard"); ok {
		operation()
		t.Fatal("background mutation admitted during reload")
	}
	if _, err := s.AcquireAppOperation("dashboard"); err == nil {
		t.Fatal("foreground mutation admitted during reload")
	}
	// Another process instance must see the kernel fleet fence as well.
	peer := &Server{cfg: &config.Config{}, appOperationLockDir: s.appOperationLockDir}
	if operation, ok := peer.TryAcquireAppOperation("dashboard"); ok {
		operation()
		t.Fatal("peer crossed reload fence")
	}
	release()
	operation, ok := s.TryAcquireAppOperation("dashboard")
	if !ok {
		t.Fatal("failed reload did not restore admission")
	}
	operation()
}
