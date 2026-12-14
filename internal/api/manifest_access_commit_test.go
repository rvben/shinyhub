package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
)

func TestDeployAccessCommit(t *testing.T) {
	srv, store, token, mgr, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{})
	defer srv.Close()
	rt.serveTraffic = true
	rt.nextPID = 99000000
	const slug = "access-commit"
	defer mgr.Stop(slug)
	app := createGenerationTestApp(t, store, slug, 1, 16)
	if err := store.CreateUser(db.CreateUserParams{Username: "viewer", PasswordHash: "h", Role: "viewer"}); err != nil {
		t.Fatal(err)
	}
	user, err := store.GetUserByUsername("viewer")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceUserGroups(user.ID, []string{"team"}); err != nil {
		t.Fatal(err)
	}
	if err := store.GrantAppGroupAccess(slug, "manual", "viewer", "manual"); err != nil {
		t.Fatal(err)
	}
	if rec := deployManifest(t, srv, token, slug, "[access]\nmanager_groups=[\"team\"]\n"); rec.Code != 200 {
		t.Fatalf("first: %d %s", rec.Code, rec.Body)
	}
	prev, err := store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want *db.Deployment, wantRole string, count int) {
		t.Helper()
		fresh, err := store.GetAppBySlug(slug)
		if err != nil {
			t.Fatal(err)
		}
		active, err := store.GetServingDeployment(app.ID)
		if err != nil {
			t.Fatal(err)
		}
		code, body := proxyGenerationBody(srv, slug, "")
		if active.ID != want.ID || fresh.ContentDigest != want.ContentDigest || fresh.DeployCount != count || code != 200 || body != want.Version {
			t.Errorf("active=%d digest=%s deploys=%d HTTP %d %.40q, want deployment %d version %s count %d", active.ID, fresh.ContentDigest, fresh.DeployCount, code, body, want.ID, want.Version, count)
		}
		if role, ok, err := store.GroupRoleForUserOnApp(slug, user.ID); err != nil || !ok || role != wantRole {
			t.Errorf("role=%q ok=%v err=%v want %q", role, ok, err, wantRole)
		}
	}
	check(prev, "manager", 1)
	const next = "[access]\nviewer_groups=[\"team\",\"manual\"]\nmanager_groups=[\"manual\"]\n"
	remove := installDBFailureTrigger(t, store, dbFailureTrigger{name: "deny_manifest_grant", table: "app_group_access", event: "INSERT", condition: "NEW.source='manifest' AND NEW.group_name='team'"})
	rec := deployManifest(t, srv, token, slug, next)
	remove()
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected rejection: %d %s", rec.Code, rec.Body)
	}
	check(prev, "manager", 1)
	history, err := store.ListDeploymentsBySlug(slug)
	if err != nil || len(history) != 2 || history[0].Status != db.DeploymentFailed {
		t.Errorf("want one failed attempt after the serving version, history=%+v err=%v", history, err)
	}
	rec = deployManifest(t, srv, token, slug, next)
	if rec.Code != 200 {
		t.Fatalf("retry: %d %s", rec.Code, rec.Body)
	}
	active, err := store.GetServingDeployment(app.ID)
	if err != nil || active.ID == prev.ID {
		t.Fatalf("retry not promoted: %+v %v", active, err)
	}
	check(active, "viewer", 2)
	var response struct {
		Manifest ManifestApplied `json:"manifest"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	groups := response.Manifest.AccessGroups
	if len(groups) != 2 {
		t.Fatalf("response groups: %+v", groups)
	}
	for _, rule := range groups {
		if rule.Skipped != (rule.Group == "manual") {
			t.Errorf("wrong manual precedence: %+v", rule)
		}
	}
}

func TestDeployAccessHandoff(t *testing.T) {
	for _, scenario := range []string{"unchanged", "revoked", "manual"} {
		t.Run(scenario, func(t *testing.T) {
			srv, store, token, mgr, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{})
			defer srv.Close()
			rt.serveTraffic = true
			rt.nextPID = 99000000
			zero := 0
			srv.cfg.Server.MinAvailableMemoryMB = &zero
			const slug = "access-handoff"
			defer mgr.Stop(slug)
			app := createGenerationTestApp(t, store, slug, 1, 16)
			const manifest = "[access]\nmanager_groups=[\"team\"]\n"
			if rec := deployManifest(t, srv, token, slug, manifest); rec.Code != 200 {
				t.Fatalf("seed: %d %s", rec.Code, rec.Body)
			}
			prev, err := store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "revoked" {
				if err := store.GrantAppGroupAccess(slug, "team", "viewer", "manual"); err != nil {
					t.Fatal(err)
				}
			}
			run := srv.deployRun
			ready := false
			srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
				result, err := run(p)
				if err == nil && p.GenerationScoped && !p.PrepareOnly {
					ready = true
					switch scenario {
					case "unchanged":
						installDBFailureTrigger(t, store, dbFailureTrigger{name: "reject_access_rewrite", table: "app_group_access", event: "DELETE", condition: "OLD.source='manifest'"})
					case "revoked":
						req := httptest.NewRequest(http.MethodDelete, "/api/apps/"+slug+"/group-access/team", nil)
						req.Header.Set("Authorization", "Bearer "+token)
						rec := httptest.NewRecorder()
						srv.Router().ServeHTTP(rec, req)
						if rec.Code != http.StatusNoContent {
							t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
						}
					case "manual":
						if err := store.GrantAppGroupAccess(slug, "team", "viewer", "manual"); err != nil {
							t.Fatal(err)
						}
					}
				}
				return result, err
			})
			rec := deployManifest(t, srv, token, slug, "[app]\nname=\"Second\"\n"+manifest)
			if !ready {
				t.Fatalf("no handoff: %d %s", rec.Code, rec.Body)
			}
			active, err := store.GetServingDeployment(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if code, body := proxyGenerationBody(srv, slug, ""); code != 200 || body != active.Version {
				t.Fatalf("HTTP %d %.40q, active %s", code, body, active.Version)
			}
			rules, err := store.ListAppGroupAccess(slug)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "revoked" {
				if rec.Code != 500 || active.ID != prev.ID || len(rules) != 0 {
					t.Fatalf("revoked grant reapplied: status=%d active=%d rules=%+v", rec.Code, active.ID, rules)
				}
				return
			}
			if rec.Code != 200 || active.ID == prev.ID {
				t.Fatalf("handoff: %d %s", rec.Code, rec.Body)
			}
			var response struct {
				Manifest ManifestApplied `json:"manifest"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if len(response.Manifest.AccessGroups) != 1 || response.Manifest.AccessGroups[0].Skipped != (scenario == "manual") {
				t.Fatalf("access summary: %+v", response.Manifest.AccessGroups)
			}
			if scenario == "manual" && (len(rules) != 1 || rules[0].Source != "manual" || rules[0].Role != "viewer") {
				t.Fatalf("manual grant changed: %+v", rules)
			}
		})
	}
}
