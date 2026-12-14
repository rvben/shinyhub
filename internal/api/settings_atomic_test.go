package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/entitlementpolicy"
	"github.com/rvben/shinyhub/internal/usage"
)

func TestPatchApp_SettingsWriteFailureRollsBack(t *testing.T) {
	for _, tc := range []struct{ field, condition string }{
		{"owner", "NEW.managed_by = 'fleet:sample'"},
		{"description", "NEW.description = 'New description'"},
		{"emoji", "NEW.icon_emoji = '📈'"},
		{"storage", "NEW.ephemeral_data_ack = 1"},
		{"autoscale", "NEW.autoscale_enabled = 1"},
		{"redeploy", "NEW.redeploy_seq_launched > OLD.redeploy_seq_launched"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			testSettingsRollback(t, tc.condition)
		})
	}
}

func testSettingsRollback(t *testing.T, condition string) {
	const slug = "atomic"
	h := newOutcomeHarness(t, slug, true)
	defer h.srv.Close()
	if err := h.store.SetAppIcon(slug, "image/png", []byte("original image")); err != nil {
		t.Fatal(err)
	}
	read := func() *db.App {
		t.Helper()
		app, err := h.store.GetAppBySlug(slug)
		if err != nil {
			t.Fatal(err)
		}
		return app
	}
	before := read()
	patch := map[string]any{
		"name": "New name", "description": "New description", "replicas": 2,
		"project_slug": "new-project", "managed_by": "fleet:sample",
		"icon_emoji": "📈", "ephemeral_data_ack": true,
		"autoscale": map[string]any{"enabled": true, "min_replicas": 1, "max_replicas": 3, "target": 0.7},
	}
	remove := installDBFailureTrigger(t, h.store, dbFailureTrigger{
		name: "fail_settings", table: "apps", event: "UPDATE", condition: condition,
	})
	apply := func(want int) {
		t.Helper()
		rec := h.request(http.MethodPatch, "/api/apps/"+slug, patch)
		waitResize(t, func() bool { return !h.srv.isRedeployInFlight(slug) })
		if rec.Code != want {
			t.Fatalf("PATCH got %d, want %d: %s", rec.Code, want, rec.Body)
		}
	}
	apply(http.StatusInternalServerError)
	if rows, err := h.store.ListReplicas(before.ID); err != nil || len(rows) != 0 {
		t.Errorf("replica rows after failure: %d %v", len(rows), err)
	}
	got := read()
	if appResourceRevision(got) != appResourceRevision(before) || got.EphemeralDataAck || got.RedeploySeqLaunched != before.RedeploySeqLaunched {
		t.Errorf("failed PATCH persisted name=%q description=%q replicas=%d ack=%v redeploy=%d", got.Name, got.Description, got.Replicas, got.EphemeralDataAck, got.RedeploySeqLaunched)
	}
	if _, err := h.store.GetProject("new-project"); !errors.Is(err, db.ErrProjectNotFound) {
		t.Errorf("project after failure: %v, want not found", err)
	}
	if mime, data, err := h.store.GetAppIcon(slug); err != nil || mime != "image/png" || string(data) != "original image" {
		t.Errorf("uploaded image after failure: %q %q %v", mime, data, err)
	}
	checkAudits := func(want int) {
		t.Helper()
		for _, action := range []string{db.AuditAppIconEmoji, "update_app", db.AuditProjectCreate} {
			events, err := h.store.ListAuditEvents(action, 10, 0)
			if err != nil || len(events) != want {
				t.Errorf("%s audits: got %d, want %d, err=%v", action, len(events), want, err)
			}
		}
	}
	checkAudits(0)

	remove()
	apply(http.StatusOK)
	got = read()
	if got.Name != "New name" || got.Description != "New description" || got.ProjectSlug != "new-project" || got.IconEmoji != "📈" {
		t.Errorf("retry metadata: name=%q description=%q project=%q emoji=%q", got.Name, got.Description, got.ProjectSlug, got.IconEmoji)
	}
	if got.ManagedBy == nil || *got.ManagedBy != "fleet:sample" || !got.EphemeralDataAck {
		t.Error("retry did not persist fleet ownership and storage acknowledgment")
	}
	if !got.AutoscaleEnabled || got.AutoscaleTarget != 0.7 || got.AutoscaleMinReplicas != 1 || got.AutoscaleMaxReplicas != 3 {
		t.Errorf("retry autoscaling: enabled=%v range=%d..%d target=%g", got.AutoscaleEnabled, got.AutoscaleMinReplicas, got.AutoscaleMaxReplicas, got.AutoscaleTarget)
	}
	if got.Replicas != 2 || got.RedeploySeqLaunched != before.RedeploySeqLaunched+1 {
		t.Errorf("retry: replicas=%d redeploy=%d, want one resize to two replicas", got.Replicas, got.RedeploySeqLaunched)
	}
	if _, err := h.store.GetProject("new-project"); err != nil {
		t.Errorf("project after retry: %v", err)
	}
	if _, _, err := h.store.GetAppIcon(slug); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("uploaded image after replacement: %v, want not found", err)
	}
	checkAudits(1)
}

func TestPatchApp_FleetConflictRollsBack(t *testing.T) {
	h := newOutcomeHarness(t, "protected", true)
	defer h.srv.Close()
	const owner = "fleet:primary"
	if err := h.store.SetAppFleetOwner(h.app.ID, owner); err != nil {
		t.Fatal(err)
	}
	desired := entitlementpolicy.Policy{"power": {Groups: []string{"team"}}}
	preview, err := h.store.PreviewEntitlementPolicy(t.Context(), h.app.ID, owner, desired)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.ApplyEntitlementPolicy(h.app.ID, owner, preview.Token, desired, db.AuditEventParams{UserID: &h.app.OwnerID}); err != nil {
		t.Fatal(err)
	}

	rec := h.request(http.MethodPatch, "/api/apps/protected", map[string]any{
		"managed_by": "fleet:other", "name": "Changed", "replicas": 2,
	})
	waitResize(t, func() bool { return !h.srv.isRedeployInFlight(h.app.Slug) })
	if rec.Code != http.StatusConflict {
		t.Fatalf("ownership conflict: %d %s", rec.Code, rec.Body)
	}
	got, err := h.store.GetAppBySlug(h.app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.ManagedBy == nil || *got.ManagedBy != owner {
		t.Errorf("ownership conflict did not preserve %q", owner)
	}
	if got.Name != h.app.Name || got.Replicas != h.app.Replicas || got.RedeploySeqLaunched != h.app.RedeploySeqLaunched {
		t.Errorf("ownership conflict changed settings: name=%q replicas=%d redeploy=%d", got.Name, got.Replicas, got.RedeploySeqLaunched)
	}
}

// A retained-data failure happens after the settings transaction commits.
// The caller needs the error, and the saved changes still apply to live traffic.
func TestPatchApp_CommittedSettingsSurviveUsageReconciliationFailure(t *testing.T) {
	h := newOutcomeHarness(t, "privacy", true)
	defer h.srv.Close()
	h.srv.cfg.Usage = config.UsageConfig{Enabled: true, IdentityMode: config.UsageIdentityIdentified}
	policy, err := usage.LoadOrInitPolicy(h.store, config.UsageIdentityIdentified, h.srv.cfg.Auth.Secret)
	if err != nil {
		t.Fatal(err)
	}
	h.srv.SetUsagePolicy(policy)
	if err := h.store.BeginUsageSession(db.UsageSessionStart{
		ID: "before-change", Slug: h.app.Slug, UserID: h.app.OwnerID,
		PrincipalKind: "person", IdentityMode: "identified", InstanceID: "cp", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	remove := installDBFailureTrigger(t, h.store, dbFailureTrigger{
		name: "fail_scrub", table: "usage_sessions", event: "UPDATE", condition: "OLD.user_id IS NOT NULL AND NEW.user_id IS NULL",
	})
	rec := h.request(http.MethodPatch, "/api/apps/privacy", map[string]any{
		"usage_identity_mode": "unattributed", "max_sessions_per_replica": 7, "description": "Saved", "project_slug": "new-project",
	})
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "committed") {
		t.Fatalf("privacy reconciliation: %d %s", rec.Code, rec.Body)
	}
	got, err := h.store.GetAppBySlug(h.app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.UsageIdentityMode == nil || *got.UsageIdentityMode != "unattributed" || got.MaxSessionsPerReplica != 7 || got.Description != "Saved" {
		t.Fatal("committed settings missing")
	}
	if cap := h.srv.proxy.PoolCap(h.app.Slug); cap != 7 {
		t.Errorf("live pool cap = %d, want committed 7", cap)
	}
	for _, action := range []string{"update_app", db.AuditProjectCreate} {
		if events, err := h.store.ListAuditEvents(action, 10, 0); err != nil || len(events) != 1 {
			t.Errorf("%s audits: %d %v", action, len(events), err)
		}
	}
	remove()
	retry := h.request(http.MethodPatch, "/api/apps/privacy", map[string]any{"usage_identity_mode": "unattributed"})
	if retry.Code != http.StatusOK {
		t.Fatalf("retry: %d %s", retry.Code, retry.Body)
	}
	if rows, err := h.store.ListUsageIdentityRows(&h.app.ID, 500); err != nil || len(rows) != 0 {
		t.Errorf("identifiable sessions after retry: %d %v", len(rows), err)
	}
}

// A CPU-only patch must preserve a memory limit committed by a writer it
// waited for. Reading before the row lock would merge against the old limit.
func TestPatchAppSettings_PostgresMergesAfterConcurrentWrite(t *testing.T) {
	store, dsn := dbtest.NewPostgres(t)
	srv, token, mgr, _, rt := buildManifestE2EServerWithStore(t, config.RuntimeConfig{
		Tiers: []config.TierConfig{{Name: "local", Runtime: "native"}},
	}, store)
	mgr.RegisterRuntime("local", rt)
	mgr.SetDefaultTier("local")
	app := createGenerationTestApp(t, store, "limits", 1, 512)
	defer mgr.Stop(app.Slug)
	defer srv.Close()
	if rec := deployBareGeneration(t, srv, token, app.Slug, "print('v1')", false); rec.Code != http.StatusOK {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body)
	}
	updater := &liveResourceRuntime{Runtime: rt}
	mgr.RegisterRuntime("local", updater)
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	writer, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback() //nolint:errcheck
	var pid int
	if err := writer.QueryRowContext(ctx, `UPDATE apps SET memory_limit_mb = 256 WHERE id = $1 RETURNING pg_backend_pid()`, app.ID).Scan(&pid); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/api/apps/"+app.Slug, strings.NewReader(`{"cpu_quota_percent":75}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	done := serveAsync(srv, req)
	// Commit only once the patch has reached the conflicting row.
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE wait_event_type='Lock' AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case rec := <-done:
			t.Fatalf("PATCH finished before memory commit: %d %s", rec.Code, rec.Body)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if rec := awaitSettingsPatch(t, done); rec.Code != http.StatusOK {
		t.Fatalf("PATCH: %d %s", rec.Code, rec.Body)
	}
	got, err := store.GetAppBySlug(app.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if got.MemoryLimitMB == nil || *got.MemoryLimitMB != 256 {
		t.Error("CPU patch lost the concurrent 256 MB memory limit")
	}
	if got.CPUQuotaPercent == nil || *got.CPUQuotaPercent != 75 {
		t.Error("CPU patch did not apply 75 percent quota")
	}
	if len(updater.calls) != 1 || updater.calls[0].CPUQuotaPercent == nil || *updater.calls[0].CPUQuotaPercent != 75 {
		t.Fatalf("expected one live CPU update, got %+v", updater.calls)
	}
	if limit := updater.calls[0].MemoryLimitMB; limit != nil {
		t.Errorf("CPU-only patch sent a stale %d MB memory limit to the worker", *limit)
	}
}
