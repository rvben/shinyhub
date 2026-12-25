package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
)

// seedStoppedTestApp creates an app owned by the E2E admin with deployCount
// prior successful deploys: each one is a promoted deployment row AND a counter
// increment, matching what a real deploy leaves behind. A prior successful
// deploy is what separates "an operator stopped this" from "this has never been
// deployed". Tests that need the two to disagree build that state themselves.
func seedStoppedTestApp(t *testing.T, store *db.Store, slug, status string, deployCount int) *db.App {
	t.Helper()
	admin, err := store.GetUserByUsername("admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{
		Slug: slug, Name: slug, OwnerID: admin.ID,
	}); err != nil {
		t.Fatal(err)
	}
	seeded, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < deployCount; i++ {
		dep, derr := store.BeginDeployment(seeded.ID, fmt.Sprintf("v%d", i+1), t.TempDir())
		if derr != nil {
			t.Fatal(derr)
		}
		if derr := store.PromoteDeployment(dep.ID); derr != nil {
			t.Fatal(derr)
		}
		if err := store.IncrementDeployCount(slug); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: status}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

// deployRespKeptStopped reads the deploy response's kept_stopped flag.
func deployRespKeptStopped(t *testing.T, rec *httptest.ResponseRecorder) bool {
	t.Helper()
	var body struct {
		KeptStopped bool `json:"kept_stopped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode deploy response: %v (%s)", err, rec.Body.String())
	}
	return body.KeptStopped
}

// postStoppedTestBundle deploys a minimal Python bundle to slug. query is
// appended to the deploy URL verbatim (e.g. "?start=true").
func postStoppedTestBundle(t *testing.T, srv *Server, token, slug, query string) *httptest.ResponseRecorder {
	t.Helper()
	return postTestBundleFiles(t, srv, token, slug, query, map[string]string{
		"app.py": "from shiny import App\n",
	})
}

func postTestBundleFiles(t *testing.T, srv *Server, token, slug, query string, files map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	body, ctype := buildMultiFileBundleUpload(t, files)
	req := httptest.NewRequest("POST", "/api/apps/"+slug+"/deploy"+query, body)
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-ShinyHub-Allow-Downtime", "1")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	return rec
}

// EC2 parity: a stopped instance stays stopped. An operator who stopped an app
// must not find it running again after the next CI deploy.
func TestDeploy_StoppedAppStaysStopped(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	seedStoppedTestApp(t, store, "downed", "stopped", 1)

	rec := postStoppedTestBundle(t, srv, token, "downed", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy failed: %d %s", rec.Code, rec.Body.String())
	}

	app, err := store.GetAppBySlug("downed")
	if err != nil {
		t.Fatal(err)
	}
	if app.Status != "stopped" {
		t.Errorf("status = %q, want stopped", app.Status)
	}
	// Status alone is not the point: overwriting it while the pool booted would
	// leave the app serving traffic anyway, which is what stopping it was meant
	// to prevent. TestDeploy_RunningAppStillEndsRunning makes the same two
	// assertions in the positive, so a broken probe cannot pass both.
	if srv.proxy.PoolHasAny("downed") {
		t.Error("a kept-stopped deploy registered a routable backend")
	}
	replicas, err := store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, rep := range replicas {
		if rep.Status == "running" {
			t.Errorf("replica %d is running after a kept-stopped deploy", rep.Index)
		}
	}
}

// Skipping the boot must not skip the bookkeeping: the deployment is still
// recorded and promoted, so a later `apps start` brings up the NEW bundle and
// the deployments list shows the version.
func TestDeploy_StoppedAppStillRecordsTheDeployment(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	app := seedStoppedTestApp(t, store, "downed", "stopped", 1)

	before, err := store.ListDeployments(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec := postStoppedTestBundle(t, srv, token, "downed", ""); rec.Code != http.StatusOK {
		t.Fatalf("deploy failed: %d %s", rec.Code, rec.Body.String())
	}
	after, err := store.ListDeployments(app.ID)
	if err != nil {
		t.Fatal(err)
	}

	if len(after) != len(before)+1 {
		t.Fatalf("deployments = %d, want %d", len(after), len(before)+1)
	}
	if after[0].Status != db.DeploymentSucceeded {
		t.Errorf("deployment status = %q, want succeeded", after[0].Status)
	}
	fresh, err := store.GetAppBySlug("downed")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.DeployCount != app.DeployCount+1 {
		t.Errorf("deploy_count = %d, want %d", fresh.DeployCount, app.DeployCount+1)
	}
}

// The response says so explicitly, so the CLI reports "stopped" rather than
// inferring it from a status field that a concurrent start could have changed.
func TestDeploy_StoppedAppReportsKeptStopped(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	seedStoppedTestApp(t, store, "downed", "stopped", 1)

	rec := postStoppedTestBundle(t, srv, token, "downed", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy failed: %d %s", rec.Code, rec.Body.String())
	}
	if !deployRespKeptStopped(t, rec) {
		t.Errorf("kept_stopped = false, want true: %s", rec.Body.String())
	}
}

// ?start=true is the explicit override for a pipeline that wants deploy to mean
// "make it live".
func TestDeploy_StartQueryOverridesStoppedState(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	seedStoppedTestApp(t, store, "downed", "stopped", 1)

	rec := postStoppedTestBundle(t, srv, token, "downed", "?start=true")
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy failed: %d %s", rec.Code, rec.Body.String())
	}

	app, err := store.GetAppBySlug("downed")
	if err != nil {
		t.Fatal(err)
	}
	if app.Status != "running" {
		t.Errorf("status = %q, want running", app.Status)
	}
	if deployRespKeptStopped(t, rec) {
		t.Error("kept_stopped = true on an explicit ?start=true deploy")
	}
}

// The negative control. Without it, an implementation that never starts
// anything would pass every test above.
func TestDeploy_RunningAppStillEndsRunning(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	seedStoppedTestApp(t, store, "live", "running", 1)

	if rec := postStoppedTestBundle(t, srv, token, "live", ""); rec.Code != http.StatusOK {
		t.Fatalf("deploy failed: %d %s", rec.Code, rec.Body.String())
	}

	app, err := store.GetAppBySlug("live")
	if err != nil {
		t.Fatal(err)
	}
	if app.Status != "running" {
		t.Errorf("status = %q, want running", app.Status)
	}
	replicas, err := store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(replicas) == 0 {
		t.Error("no replica rows recorded; a running deploy must still boot the pool")
	}
	if !srv.proxy.PoolHasAny("live") {
		t.Error("no routable backend registered; a running deploy must still register the pool")
	}
}

// A never-deployed app has no prior state to preserve, so a first deploy starts
// it. Its status is "stopped" before the first deploy, which must not be read
// as an operator decision.
func TestDeploy_FirstDeployStartsTheApp(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	seedStoppedTestApp(t, store, "fresh", "stopped", 0)

	if rec := postStoppedTestBundle(t, srv, token, "fresh", ""); rec.Code != http.StatusOK {
		t.Fatalf("deploy failed: %d %s", rec.Code, rec.Body.String())
	}

	app, err := store.GetAppBySlug("fresh")
	if err != nil {
		t.Fatal(err)
	}
	if app.Status != "running" {
		t.Errorf("status = %q, want running on first deploy", app.Status)
	}
}

// deploy_count is soft state: the handler logs and continues when
// IncrementDeployCount fails, so an app can carry a succeeded deployment while
// the counter still reads 0. Keying the decision off the counter would then
// treat the next deploy as a first deploy and start an app the operator had
// stopped. The durable deployments row is the authority.
func TestDeploy_StoppedAppWithZeroCounterStaysStopped(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	app := seedStoppedTestApp(t, store, "downed", "stopped", 0)
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}

	if rec := postStoppedTestBundle(t, srv, token, "downed", ""); rec.Code != http.StatusOK {
		t.Fatalf("deploy failed: %d %s", rec.Code, rec.Body.String())
	}

	fresh, err := store.GetAppBySlug("downed")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.DeployCount != 1 {
		t.Fatalf("precondition: deploy_count = %d, want the counter to have been 0 before this deploy", fresh.DeployCount)
	}
	if fresh.Status != "stopped" {
		t.Errorf("status = %q, want stopped", fresh.Status)
	}
}

// The other half of the same predicate: a first deploy that FAILED leaves a
// failed deployment row behind. The retry that fixes the bundle must still
// start the app, so the test is a succeeded deployment (what ListDeployments
// returns), not the mere existence of a row.
func TestDeploy_RetryAfterFailedFirstDeployStartsTheApp(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	app := seedStoppedTestApp(t, store, "fresh", "stopped", 0)
	dep, err := store.BeginDeployment(app.ID, "v1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FailDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}

	if rec := postStoppedTestBundle(t, srv, token, "fresh", ""); rec.Code != http.StatusOK {
		t.Fatalf("deploy failed: %d %s", rec.Code, rec.Body.String())
	}

	fresh, err := store.GetAppBySlug("fresh")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Status != "running" {
		t.Errorf("status = %q, want running: a failed first deploy is not an operator decision", fresh.Status)
	}
}

// A broken bundle must not be the thing that brings a withdrawn app back. The
// generic failure path restores the previous pool, which for a stopped app
// would boot the OLD version and mark it running - so a failing CI pipeline
// would silently undo the operator's stop.
func TestDeploy_FailedDeployLeavesAStoppedAppStopped(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	seedStoppedTestApp(t, store, "downed", "stopped", 0)

	// A real first deploy, so the app has a promoted deployment whose bundle
	// dir exists on disk: without it restorePreviousPool has nothing to boot
	// and the test would pass for the wrong reason.
	if rec := postStoppedTestBundle(t, srv, token, "downed", ""); rec.Code != http.StatusOK {
		t.Fatalf("first deploy failed: %d %s", rec.Code, rec.Body.String())
	}
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "downed", Status: "stopped"}); err != nil {
		t.Fatal(err)
	}
	srv.proxy.Deregister("downed")

	// Only the new bundle fails; the old one still boots, so the buggy
	// behaviour is a running app on the previous version rather than a
	// second failure.
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		if p.PrepareOnly {
			return nil, errors.New("bundle is broken")
		}
		p.HealthCheck = func(string, time.Duration, http.RoundTripper) error { return nil }
		return deploy.Run(p)
	})

	rec := postStoppedTestBundle(t, srv, token, "downed", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("a broken bundle must fail the deploy, got %d %s", rec.Code, rec.Body.String())
	}

	fresh, err := store.GetAppBySlug("downed")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Status != "stopped" {
		t.Errorf("status = %q, want stopped after a failed deploy", fresh.Status)
	}
	if srv.proxy.PoolHasAny("downed") {
		t.Error("a failed deploy restored a routable backend for a stopped app")
	}
}

// The control for the test above: for an app that was running, a failed deploy
// must still restore the previous pool. Without this, dropping the restore
// entirely would pass.
func TestDeploy_FailedDeployStillRestoresARunningApp(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	seedStoppedTestApp(t, store, "live", "stopped", 0)

	if rec := postStoppedTestBundle(t, srv, token, "live", ""); rec.Code != http.StatusOK {
		t.Fatalf("first deploy failed: %d %s", rec.Code, rec.Body.String())
	}

	var failNext bool
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		if !failNext {
			failNext = true
			return nil, errors.New("bundle is broken")
		}
		p.HealthCheck = func(string, time.Duration, http.RoundTripper) error { return nil }
		return deploy.Run(p)
	})

	rec := postStoppedTestBundle(t, srv, token, "live", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("a broken bundle must fail the deploy, got %d %s", rec.Code, rec.Body.String())
	}

	fresh, err := store.GetAppBySlug("live")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Status != "running" {
		t.Errorf("status = %q, want running: a failed deploy must restore a live app", fresh.Status)
	}
	if !srv.proxy.PoolHasAny("live") {
		t.Error("no routable backend after restoring a live app")
	}
}

// A first deploy that boots a replica and then fails its health check must not
// leave the replica's durable row stuck reporting "starting" forever: the
// process is stopped and its pool entry is gone, but restorePreviousPool has
// no previous pool to fall back to on a first deploy, so it must clear the row
// itself. Without that, GET /api/apps/<slug> reports a "starting" replica
// (with the failed attempt's real pid and port) with no way for an operator to
// ever clear it, since nothing is running to transition away from it.
func TestDeploy_FirstDeployHealthCheckFailureClearsStuckReplicaRow(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	seedStoppedTestApp(t, store, "fresh", "stopped", 0)

	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		p.HealthCheck = func(string, time.Duration, http.RoundTripper) error {
			return errors.New("app never became healthy")
		}
		return deploy.Run(p)
	})

	rec := postStoppedTestBundle(t, srv, token, "fresh", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("a failing health check must fail the deploy, got %d: %s", rec.Code, rec.Body.String())
	}

	app, err := store.GetAppBySlug("fresh")
	if err != nil {
		t.Fatal(err)
	}
	if app.Status != "stopped" {
		t.Fatalf("status = %q, want stopped after a failed first deploy", app.Status)
	}

	replicas, err := store.ListReplicas(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(replicas) == 0 {
		t.Fatal("no replica rows recorded; a health check failure still boots a replica before failing")
	}
	for _, rep := range replicas {
		if rep.Status != "stopped" {
			t.Errorf("replica %d status = %q, want stopped: a failed first deploy must not leave a replica row stuck reporting starting", rep.Index, rep.Status)
		}
		if rep.PID != nil {
			t.Errorf("replica %d pid = %d, want cleared", rep.Index, *rep.PID)
		}
	}

	// The operator-visible surface: GET /api/apps/<slug> must not report the
	// app, or any replica, as still starting once the failed attempt has been
	// cleaned up.
	getReq := httptest.NewRequest("GET", "/api/apps/fresh", nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getRec := httptest.NewRecorder()
	srv.Router().ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/apps/fresh failed: %d %s", getRec.Code, getRec.Body.String())
	}
	var getBody struct {
		App struct {
			Status string `json:"status"`
		} `json:"app"`
		ReplicasStatus []struct {
			Status string `json:"status"`
		} `json:"replicas_status"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &getBody); err != nil {
		t.Fatalf("decode GET response: %v (%s)", err, getRec.Body.String())
	}
	if getBody.App.Status == "starting" {
		t.Errorf("GET /api/apps/fresh reports app status %q, want not stuck starting", getBody.App.Status)
	}
	for i, rep := range getBody.ReplicasStatus {
		if rep.Status == "starting" {
			t.Errorf("replicas_status[%d].status = starting, want cleared after the failed attempt", i)
		}
	}
}

// A hibernated app is asleep, not withdrawn: the next request wakes it, so a
// deploy legitimately brings it back up rather than leaving it down.
func TestDeploy_HibernatedAppStillEndsRunning(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	seedStoppedTestApp(t, store, "napping", "hibernated", 1)

	if rec := postStoppedTestBundle(t, srv, token, "napping", ""); rec.Code != http.StatusOK {
		t.Fatalf("deploy failed: %d %s", rec.Code, rec.Body.String())
	}

	app, err := store.GetAppBySlug("napping")
	if err != nil {
		t.Fatal(err)
	}
	if app.Status != "running" {
		t.Errorf("status = %q, want running", app.Status)
	}
}

func TestDeploy_HibernatedIntentSurvivesQuarantine(t *testing.T) {
	for _, tc := range []struct{ name, status, recovery, query, want string }{
		{"hibernated", "hibernated", "", "", "running"},
		{"quarantined", "failed", "hibernated", "", "hibernated"},
		{"explicit start", "failed", "hibernated", "?start=true", "running"},
		{"running recovery", "failed", "running", "", "running"},
		{"independent failure", "failed", "", "", "running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, store, token := newManifestE2EServer(t)
			app := seedStoppedTestApp(t, store, "idle-deploy", tc.status, 1)
			// Persist the quarantine intent as it exists at deploy admission. The
			// producer's independent data fence is covered by the producer repair tests.
			if _, err := store.DB().Exec(`UPDATE apps SET producer_recovery_status = ? WHERE id = ?`, tc.recovery, app.ID); err != nil {
				t.Fatal(err)
			}
			rec := postStoppedTestBundle(t, srv, token, app.Slug, tc.query)
			if rec.Code != http.StatusOK {
				t.Fatalf("deploy: %d %s", rec.Code, rec.Body.String())
			}
			fresh, err := store.GetAppBySlug(app.Slug)
			if err != nil {
				t.Fatal(err)
			}
			if fresh.Status != tc.want || fresh.ProducerRecoveryStatus != "" {
				t.Fatalf("status=%s recovery=%s", fresh.Status, fresh.ProducerRecoveryStatus)
			}
			if live := srv.proxy.PoolHasAny(app.Slug); live != (tc.want == "running") {
				t.Fatalf("live pool=%v want status=%s", live, tc.want)
			}
			var response struct {
				KeptHibernated bool `json:"kept_hibernated"`
				KeptStopped    bool `json:"kept_stopped"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.KeptHibernated != (tc.want == "hibernated") || response.KeptStopped {
				t.Fatalf("deploy flags=%+v", response)
			}
			events, err := store.ListAuditEvents("app_status_changed", 20, 0)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, event := range events {
				var detail map[string]any
				if err := json.Unmarshal([]byte(event.Detail), &detail); err != nil {
					t.Fatal(err)
				}
				if detail["reason"] == "deploy_succeeded" {
					if event.UserID == nil || *event.UserID != app.OwnerID || event.IPAddress == "" || event.CredentialType != "session_token" {
						t.Fatalf("deploy transition lacks request attribution: %+v", event)
					}
					count++
					if detail["from"] != tc.status || detail["to"] != tc.want {
						t.Fatalf("transition=%v", detail)
					}
				}
			}
			wantCount := 1
			if tc.status == tc.want {
				wantCount = 0
			}
			if count != wantCount {
				t.Fatalf("deploy transitions=%d want=%d", count, wantCount)
			}
		})
	}
}

func TestDeploy_BrokenBundlePreservesQuarantineIntent(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	app := seedStoppedTestApp(t, store, "sleeping", "failed", 1)
	if _, err := store.DB().Exec(`UPDATE apps SET producer_recovery_status = 'hibernated' WHERE id = ?`, app.ID); err != nil {
		t.Fatal(err)
	}
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) { return nil, errors.New("broken bundle") })
	rec := postStoppedTestBundle(t, srv, token, "sleeping", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body.String())
	}
	fresh, err := store.GetAppBySlug("sleeping")
	if err != nil || fresh.Status != "failed" || fresh.ProducerRecoveryStatus != "hibernated" {
		t.Fatalf("app=%+v err=%v", fresh, err)
	}
	if srv.proxy.PoolHasAny("sleeping") {
		t.Fatal("failed deploy started sleeping app")
	}
}

func TestDeploy_CommitFailurePreservesQuarantineIntent(t *testing.T) {
	for _, tc := range []struct {
		name, condition, table, event string
	}{
		{"audit", `NEW.action = 'app_status_changed'`, "audit_events", "INSERT"},
		{"promotion", `NEW.status = 'succeeded'`, "deployments", "UPDATE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, store, token := newManifestE2EServer(t)
			app := seedStoppedTestApp(t, store, "commit-sleeper", "failed", 1)
			if _, err := store.DB().Exec(`UPDATE apps SET producer_recovery_status = 'hibernated' WHERE id = ?`, app.ID); err != nil {
				t.Fatal(err)
			}
			previous, err := store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			removeFailure := installDBFailureTrigger(t, store, dbFailureTrigger{name: "reject_commit", table: tc.table, event: tc.event, condition: tc.condition})
			rec := postStoppedTestBundle(t, srv, token, app.Slug, "")
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("failed commit reported success: %d %s", rec.Code, rec.Body.String())
			}
			fresh, err := store.GetAppBySlug(app.Slug)
			if err != nil || fresh.Status != "failed" || fresh.ProducerRecoveryStatus != "hibernated" {
				t.Fatalf("lost quarantine intent: %+v err=%v", fresh, err)
			}
			var failedDigest string
			if err := store.DB().QueryRow(`SELECT content_digest FROM deployments WHERE app_id = ? ORDER BY id DESC LIMIT 1`, app.ID).Scan(&failedDigest); err != nil {
				t.Fatal(err)
			}
			if fresh.ContentDigest == failedDigest {
				t.Fatal("same-digest fleet retry would skip unfinished recovery")
			}
			active, err := store.GetServingDeployment(app.ID)
			if err != nil || active.ID != previous.ID {
				t.Fatalf("unexpected publication state: %+v err=%v", active, err)
			}
			if srv.proxy.PoolHasAny(app.Slug) {
				t.Fatal("failed commit started sleeping app")
			}
			removeFailure()
			rec = postStoppedTestBundle(t, srv, token, app.Slug, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("retry failed: %d %s", rec.Code, rec.Body.String())
			}
			fresh, err = store.GetAppBySlug(app.Slug)
			if err != nil || fresh.Status != "hibernated" || fresh.ProducerRecoveryStatus != "" {
				t.Fatalf("retry did not restore hibernation: %+v err=%v", fresh, err)
			}
			if fresh.ContentDigest != failedDigest {
				t.Fatal("retry did not promote the same content digest")
			}
		})
	}
}

func TestDeploy_DeclarationRestoreFailurePreservesQuarantineIntent(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	app := seedStoppedTestApp(t, store, "restore-sleeper", "failed", 1)
	if _, err := store.DB().Exec(`UPDATE apps SET producer_recovery_status = 'hibernated' WHERE id = ?`, app.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSchedule(db.CreateScheduleParams{AppID: app.ID, Name: "disabled", CronExpr: "0 * * * *", CommandJSON: `["true"]`, Enabled: false, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip", DeployTrigger: "never", OnSuccess: "none"}); err != nil {
		t.Fatal(err)
	}
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		installDBFailureTrigger(t, store, dbFailureTrigger{name: "reject_restore", table: "app_schedules", event: "UPDATE", condition: "1 = 1"})
		return nil, errors.New("broken bundle")
	})
	rec := postStoppedTestBundle(t, srv, token, app.Slug, "")
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "restore previous schedule declarations") {
		t.Fatalf("restore failure: %d %s", rec.Code, rec.Body.String())
	}
	fresh, err := store.GetAppBySlug(app.Slug)
	if err != nil || fresh.Status != "failed" || fresh.ProducerRecoveryStatus != "hibernated" {
		t.Fatalf("declaration restore lost saved intent: %+v err=%v", fresh, err)
	}
}

func TestDeploy_CommitFailureStopsUncommittedConsumers(t *testing.T) {
	for _, initial := range []string{"hibernated", "stopped", "crashed"} {
		for _, fault := range []string{"audit", "promotion"} {
			t.Run(initial+"/"+fault, func(t *testing.T) {
				srv, store, token := newManifestE2EServer(t)
				t.Cleanup(func() { _ = srv.manager.StopAll(); srv.Close() })
				deploys := 1
				if initial == "stopped" {
					deploys = 0 // a first deploy must boot, rather than preserve operator stop
				}
				app := seedStoppedTestApp(t, store, "commit-live", initial, deploys)
				var faultTrigger dbFailureTrigger
				if fault == "audit" {
					faultTrigger = dbFailureTrigger{name: "reject_live_commit", table: "audit_events", event: "INSERT", condition: "NEW.action = 'app_status_changed'"}
				} else {
					faultTrigger = dbFailureTrigger{name: "reject_live_commit", table: "deployments", event: "UPDATE", condition: "NEW.status = 'succeeded'"}
				}
				installDBFailureTrigger(t, store, faultTrigger)
				original := srv.deployRun
				booted := false
				srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
					result, err := original(p)
					if err == nil && !p.PrepareOnly {
						booted = srv.manager.HasRunning(app.Slug)
					}
					return result, err
				})
				rec := postStoppedTestBundle(t, srv, token, app.Slug, "")
				if rec.Code != http.StatusInternalServerError || !booted {
					t.Fatalf("did not fail after consumer boot: booted=%v status=%d body=%s", booted, rec.Code, rec.Body.String())
				}
				if srv.proxy.PoolHasAny(app.Slug) || len(srv.manager.All()) != 0 {
					t.Fatalf("commit failure orphaned uncommitted consumers: %+v", srv.manager.All())
				}
				rows, err := store.ListReplicas(app.ID)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range rows {
					if row.PID != nil || row.Status == "running" {
						t.Fatalf("commit failure retained live identity: %+v", row)
					}
				}
			})
		}
	}
}

func TestDeploy_CommitFailureKeepsPreviouslyUpPoolServing(t *testing.T) {
	for _, initial := range []string{"running", "degraded"} {
		t.Run(initial, func(t *testing.T) {
			srv, store, token, _, _, runtime := buildManifestE2EServer(t, config.RuntimeConfig{})
			runtime.serveTraffic = true
			t.Cleanup(func() { _ = srv.manager.StopAll(); srv.Close() })
			app := seedStoppedTestApp(t, store, "commit-up", "stopped", 0)
			if rec := postStoppedTestBundle(t, srv, token, app.Slug, ""); rec.Code != http.StatusOK {
				t.Fatalf("seed deployment: %d %s", rec.Code, rec.Body.String())
			}
			prev, err := store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: initial}); err != nil {
				t.Fatal(err)
			}
			installDBFailureTrigger(t, store, dbFailureTrigger{name: "reject_up_commit", table: "deployments", event: "UPDATE", condition: "OLD.status = 'pending' AND NEW.status = 'succeeded'"})
			rec := deployManifest(t, srv, token, app.Slug, "[app]\nreplicas=2\n")
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("expected commit failure: %d %s", rec.Code, rec.Body.String())
			}
			if !srv.proxy.PoolHasAny(app.Slug) || !srv.manager.HasRunning(app.Slug) {
				t.Fatal("promotion failure stopped the serving pool of a previously up app")
			}
			visitor := httptest.NewRecorder()
			srv.proxy.ServeHTTP(visitor, httptest.NewRequest(http.MethodGet, "/app/"+app.Slug+"/", nil))
			if visitor.Code != http.StatusOK || visitor.Body.String() != prev.Version {
				t.Fatalf("previous version was not restored: %d %s", visitor.Code, visitor.Body.String())
			}
			fresh, err := store.GetAppByID(app.ID)
			if err != nil || fresh.Status != "running" {
				t.Fatalf("restored worker is not running: %+v err=%v", fresh, err)
			}
		})
	}
}

func TestDeploymentRestoreFailureUsesOnlyNewRestoreOutput(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	app := seedStoppedTestApp(t, store, "live", "stopped", 0)
	if rec := postStoppedTestBundle(t, srv, token, "live", ""); rec.Code != 200 {
		t.Fatal(rec.Body)
	}
	first := true
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		id, text := "11111111-1111-4111-8111-111111111111", "failed candidate"
		if !first {
			id, text = "22222222-2222-4222-8222-222222222222", "failed restoration"
		}
		first = false
		if err := store.CreateAppLogRun(db.CreateAppLogRunParams{RunID: id, AppID: app.ID, DeploymentID: &p.DeploymentID, ReplicaIndex: 0, Status: "starting", StartedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := store.AppendAppLogChunk(id, 0, 0, []byte(text+"\n"), db.AppLogRetentionBytes, time.Now()); err != nil {
			t.Fatal(err)
		}
		return nil, errors.New("boot failed")
	})
	if rec := postStoppedTestBundle(t, srv, token, "live", ""); rec.Code != 500 {
		t.Fatal(rec.Body)
	}
	got, err := store.GetApp("live")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "degraded" || !strings.Contains(got.LastError, "failed restoration") || strings.Contains(got.LastError, "failed candidate") {
		t.Fatalf("status %s, error %q", got.Status, got.LastError)
	}
}
