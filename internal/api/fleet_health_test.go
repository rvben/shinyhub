package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/worker"
)

type fleetHealthEnvelope struct {
	ServerVersion string   `json:"server_version"`
	Complete      bool     `json:"complete"`
	Unavailable   []string `json:"unavailable_components"`
	Apps          struct {
		Total    int `json:"total"`
		Degraded int `json:"degraded"`
		Crashed  int `json:"crashed"`
	} `json:"apps"`
	Replicas struct {
		Running int `json:"running"`
		Lost    int `json:"lost"`
	} `json:"replicas"`
	Workers struct {
		Total   int `json:"total"`
		Up      int `json:"up"`
		Down    int `json:"down"`
		Joining int `json:"joining"`
		Revoked int `json:"revoked"`
	} `json:"workers"`
	Tiers []struct {
		Tier            string `json:"tier"`
		Runtime         string `json:"runtime"`
		ReplicasRunning int    `json:"replicas_running"`
		ReplicasLost    int    `json:"replicas_lost"`
	} `json:"tiers"`
	DegradedApps []struct {
		Slug   string `json:"slug"`
		Tier   string `json:"tier"`
		Lost   int    `json:"lost"`
		Reason string `json:"reason"`
	} `json:"degraded_apps"`
	ActivationAttention     int `json:"activation_attention"`
	ActivationAttentionList []struct {
		Slug     string `json:"slug"`
		Schedule string `json:"schedule"`
		Status   string `json:"status"`
		Phase    string `json:"phase"`
		Error    string `json:"error"`
	} `json:"activation_attention_list"`
}

func TestFleetHealth_ReportsActivationRepairAttention(t *testing.T) {
	srv, store := newFleetHealthServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	admin, _ := store.GetUserByUsername("admin")
	tok, _ := auth.IssueJWT(admin.ID, "admin", "admin", "test-secret")
	store.CreateApp(db.CreateAppParams{Slug: "repairing-app", Name: "Repairing", OwnerID: admin.ID})
	app, _ := store.GetAppBySlug("repairing-app")
	scheduleID, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "refresh", CronExpr: "0 * * * *", CommandJSON: `["true"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip", OnSuccess: "roll",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Minute)
	runID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: scheduleID, Status: "running", Trigger: "schedule", StartedAt: now, OnSuccess: "roll",
	})
	if err != nil {
		t.Fatal(err)
	}
	exit := 0
	if _, err := store.CompleteScheduleRunAndEnqueueActivation(db.CompleteScheduleRunParams{
		RunID: runID, Status: "succeeded", ExitCode: &exit, FinishedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimNextScheduleActivation(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateScheduleActivationProgress(claimed.ID, "draining_slot", 1, 0); err != nil {
		t.Fatal(err)
	}
	now = time.Now()
	if err := store.DeferScheduleActivation(claimed.ID, "repairing", "canonical stop unconfirmed", now, now); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodGet, "/api/fleet/health", nil, tok))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got fleetHealthEnvelope
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.ActivationAttention != 1 || len(got.ActivationAttentionList) != 1 {
		t.Fatalf("activation attention=%d list=%+v, want one", got.ActivationAttention, got.ActivationAttentionList)
	}
	item := got.ActivationAttentionList[0]
	if item.Slug != "repairing-app" || item.Schedule != "refresh" || item.Status != "repairing" ||
		item.Phase != "draining_slot" || item.Error != "canonical stop unconfirmed" {
		t.Fatalf("activation attention item=%+v", item)
	}
}

func TestFleetHealth_InvalidScheduleMakesObservationIncomplete(t *testing.T) {
	srv, store := newFleetHealthServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	admin, _ := store.GetUserByUsername("admin")
	tok, _ := auth.IssueJWT(admin.ID, "admin", "admin", "test-secret")
	store.CreateApp(db.CreateAppParams{Slug: "corrupt", Name: "corrupt", OwnerID: admin.ID})
	app, _ := store.GetAppBySlug("corrupt")
	id, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "refresh", CronExpr: "0 6 * * *", CommandJSON: `["true"]`,
		Enabled: true, TimeoutSeconds: 60, OverlapPolicy: "skip", MissedPolicy: "skip",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE app_schedules SET cron_expr = 'invalid' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodGet, "/api/fleet/health", nil, tok))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got fleetHealthEnvelope
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Complete || len(got.Unavailable) != 1 || got.Unavailable[0] != "schedule:corrupt/refresh" {
		t.Fatalf("health completeness = %v unavailable=%v", got.Complete, got.Unavailable)
	}
}

func newFleetHealthServer(t *testing.T) (*api.Server, *db.Store) {
	t.Helper()
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Storage: config.StorageConfig{AppsDir: t.TempDir(), AppDataDir: t.TempDir()},
		Runtime: config.RuntimeConfig{Tiers: []config.TierConfig{
			{Name: "local", Runtime: "native"},
			{Name: "remote", Runtime: "remote_docker"},
		}},
	}
	srv := api.NewStandalone(cfg, store, nil, nil)
	srv.SetVersion("9.9.9")
	reg, err := worker.NewRegistry(store)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	srv.SetWorkerRegistry(reg)
	return srv, store
}

// GET /api/fleet/health aggregates app/replica/worker health across backends.
func TestFleetHealth_AggregatesAcrossBackends(t *testing.T) {
	srv, store := newFleetHealthServer(t)

	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	admin, _ := store.GetUserByUsername("admin")
	adminTok, _ := auth.IssueJWT(admin.ID, "admin", "admin", "test-secret")

	// ops: healthy, one running replica on the local/native tier.
	store.CreateApp(db.CreateAppParams{Slug: "ops", Name: "Ops", OwnerID: admin.ID})
	ops, _ := store.GetAppBySlug("ops")
	store.UpsertReplica(db.UpsertReplicaParams{AppID: ops.ID, Index: 0, Status: db.ReplicaStatusRunning, Tier: "local", Provider: "native"})
	// dash: degraded, one lost replica on the remote tier with no healthy worker.
	store.CreateApp(db.CreateAppParams{Slug: "dash", Name: "Dash", OwnerID: admin.ID})
	dash, _ := store.GetAppBySlug("dash")
	store.UpsertReplica(db.UpsertReplicaParams{AppID: dash.ID, Index: 0, Status: db.ReplicaStatusLost, Tier: "remote", Provider: "remote_docker"})
	// broke: the durable app status is stale/benign, but its desired-running
	// replica crashed. Fleet health must follow replica reality too.
	store.CreateApp(db.CreateAppParams{Slug: "broke", Name: "Broke", OwnerID: admin.ID})
	broke, _ := store.GetAppBySlug("broke")
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: "broke", Status: "hibernated"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID:        broke.ID,
		Index:        0,
		Status:       "crashed",
		DesiredState: "running",
		Reason:       "ModuleNotFoundError: No module named 'pandas'",
	}); err != nil {
		t.Fatal(err)
	}

	req := authedRequest(t, "GET", "/api/fleet/health", nil, adminTok)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var got fleetHealthEnvelope
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.ServerVersion != "9.9.9" {
		t.Errorf("server_version = %q, want 9.9.9", got.ServerVersion)
	}
	if got.Apps.Total != 3 {
		t.Errorf("apps.total = %d, want 3", got.Apps.Total)
	}
	if got.Apps.Degraded != 1 {
		t.Errorf("apps.degraded = %d, want 1", got.Apps.Degraded)
	}
	if got.Apps.Crashed != 1 {
		t.Errorf("apps.crashed = %d, want 1", got.Apps.Crashed)
	}
	if got.Replicas.Running != 1 || got.Replicas.Lost != 1 {
		t.Errorf("replicas = %+v, want running=1 lost=1", got.Replicas)
	}
	byTier := map[string]struct{ run, lost int }{}
	for _, tr := range got.Tiers {
		byTier[tr.Tier] = struct{ run, lost int }{tr.ReplicasRunning, tr.ReplicasLost}
	}
	if byTier["local"].run != 1 || byTier["local"].lost != 0 {
		t.Errorf("tier local = %+v, want run=1 lost=0", byTier["local"])
	}
	if byTier["remote"].run != 0 || byTier["remote"].lost != 1 {
		t.Errorf("tier remote = %+v, want run=0 lost=1", byTier["remote"])
	}
	if len(got.DegradedApps) != 1 {
		t.Fatalf("degraded_apps len = %d, want 1: %+v", len(got.DegradedApps), got.DegradedApps)
	}
	d := got.DegradedApps[0]
	if d.Slug != "dash" || d.Tier != "remote" || d.Lost != 1 {
		t.Errorf("degraded_apps[0] = %+v, want dash/remote/1", d)
	}
	if d.Reason != "worker unavailable" {
		t.Errorf("degraded reason = %q, want 'worker unavailable'", d.Reason)
	}
}

// TestFleetHealth_JoiningWorkerNotCountedDown asserts a transitional "joining"
// worker (registered, not yet promoted by its first heartbeat) is reported in
// its own bucket, never as "down". Counting it down would make a fleet look
// degraded - workers.down > 0 drives the warning banner - for the moment between
// a worker joining and its first heartbeat.
func TestFleetHealth_JoiningWorkerNotCountedDown(t *testing.T) {
	srv, store := newFleetHealthServer(t)

	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	admin, _ := store.GetUserByUsername("admin")
	adminTok, _ := auth.IssueJWT(admin.ID, "admin", "admin", "test-secret")

	// One worker that completed its handshake (up) and one still joining.
	if err := store.UpsertWorker(db.Worker{NodeID: "up-node", AdvertiseAddr: "a:8443", Tier: "remote", Status: "up"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertWorker(db.Worker{NodeID: "joining-node", AdvertiseAddr: "b:8443", Tier: "remote", Status: "joining"}); err != nil {
		t.Fatal(err)
	}

	req := authedRequest(t, "GET", "/api/fleet/health", nil, adminTok)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var got fleetHealthEnvelope
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Workers.Total != 2 {
		t.Errorf("workers.total = %d, want 2", got.Workers.Total)
	}
	if got.Workers.Up != 1 {
		t.Errorf("workers.up = %d, want 1", got.Workers.Up)
	}
	if got.Workers.Joining != 1 {
		t.Errorf("workers.joining = %d, want 1", got.Workers.Joining)
	}
	if got.Workers.Down != 0 {
		t.Errorf("workers.down = %d, want 0 (a joining worker must not count as down)", got.Workers.Down)
	}
}

// The endpoint is admin-only.
func TestFleetHealth_AdminOnly(t *testing.T) {
	srv, store := newFleetHealthServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "dev", PasswordHash: hash, Role: "developer"})
	dev, _ := store.GetUserByUsername("dev")
	devTok, _ := auth.IssueJWT(dev.ID, "dev", "developer", "test-secret")

	req := authedRequest(t, "GET", "/api/fleet/health", nil, devTok)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin status = %d, want 403", rec.Code)
	}
}

func TestFleetHealth_CountsStaleSchedules(t *testing.T) {
	srv, store := newFleetHealthServer(t)
	hash, _ := testHashPassword("pass")
	store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"})
	admin, _ := store.GetUserByUsername("admin")
	adminTok, _ := auth.IssueJWT(admin.ID, "admin", "admin", "test-secret")

	store.CreateApp(db.CreateAppParams{Slug: "alpha-dash", Name: "alpha-dash", OwnerID: admin.ID})
	app, _ := store.GetAppBySlug("alpha-dash")
	schedID, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "refresh-data", CronExpr: "0 6 * * *",
		CommandJSON: `["echo","hi"]`, Enabled: true, TimeoutSeconds: 3600,
		OverlapPolicy: "skip", MissedPolicy: "skip",
	})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	// Last success ~30h ago -> a daily schedule is now stale.
	old := time.Now().Add(-30 * time.Hour)
	runID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: schedID, Status: "running", Trigger: "schedule", StartedAt: old, LogPath: "x.log",
	})
	if err != nil {
		t.Fatalf("InsertScheduleRun: %v", err)
	}
	exit := 0
	if err := store.FinishScheduleRun(db.FinishScheduleRunParams{
		RunID: runID, Status: "succeeded", ExitCode: &exit, FinishedAt: old.Add(time.Minute),
	}); err != nil {
		t.Fatalf("FinishScheduleRun: %v", err)
	}
	if _, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: schedID, Status: "running", Trigger: "schedule", StartedAt: time.Now(), LogPath: "active.log",
	}); err != nil {
		t.Fatalf("Insert active ScheduleRun: %v", err)
	}

	req := authedRequest(t, "GET", "/api/fleet/health", nil, adminTok)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		StaleSchedules    int `json:"stale_schedules"`
		StaleScheduleList []struct {
			Slug       string `json:"slug"`
			Schedule   string `json:"schedule"`
			Refreshing bool   `json:"refreshing"`
		} `json:"stale_schedule_list"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.StaleSchedules != 1 {
		t.Fatalf("stale_schedules = %d, want 1", got.StaleSchedules)
	}
	if len(got.StaleScheduleList) != 1 || got.StaleScheduleList[0].Slug != "alpha-dash" {
		t.Fatalf("stale_schedule_list = %+v, want [alpha-dash/refresh-data]", got.StaleScheduleList)
	}
	if !got.StaleScheduleList[0].Refreshing {
		t.Fatalf("stale schedule with an active run must report refreshing: %+v", got.StaleScheduleList[0])
	}
}
