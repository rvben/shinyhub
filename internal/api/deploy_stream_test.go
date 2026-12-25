package api

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/deployevent"
	"github.com/rvben/shinyhub/internal/deployfail"
)

func TestDeployResponderPreservesLegacyJSONResponse(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/deploy", nil)
	responder := newDeployResponder(rec, req)
	responder.event(deployevent.Phase("dependencies", deployevent.StatusStarted, "building"))
	responder.result(map[string]any{"status": "running"})

	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status/content-type = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"status":"running"}` {
		t.Fatalf("legacy body = %s", got)
	}
}

func TestDeployResponderStreamsAndPreservesFailedPhase(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/deploy", nil)
	req.Header.Set("Accept", "application/json, "+deployevent.MediaType)
	responder := newDeployResponder(rec, req)
	responder.event(deployevent.Phase("dependencies", deployevent.StatusStarted, "building"))
	responder.event(deployevent.Phase("dependencies", deployevent.StatusFailed, "build failed"))
	responder.event(deployevent.Phase("recovery", deployevent.StatusCompleted, "previous version restored"))
	responder.fail(http.StatusInternalServerError, "uv sync failed", deployfail.BuildFailed, "deploy")

	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != deployevent.MediaType {
		t.Fatalf("status/content-type = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var events []deployevent.Event
	scanner := bufio.NewScanner(rec.Body)
	for scanner.Scan() {
		var event deployevent.Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	terminal := events[len(events)-1]
	if terminal.Type != deployevent.TypeError || terminal.Phase != "dependencies" || terminal.FailureKind != "build_failed" {
		t.Fatalf("terminal event = %#v", terminal)
	}
}

// A streamed response gives us a deterministic boundary between publication
// and the final read of app metadata.
type afterManifestApplied struct {
	*httptest.ResponseRecorder
	after func()
}

func (w *afterManifestApplied) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	var event deployevent.Event
	if json.Unmarshal(p, &event) == nil && event.Type == deployevent.TypePhase && event.Phase == "configuration" && event.Status == deployevent.StatusCompleted {
		w.after()
	}
	return n, err
}

func TestDeploy_PostCommitMetadataUnavailable(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	defer srv.Close()
	const slug = "commit-reload"
	defer srv.manager.Stop(slug)
	app := createGenerationTestApp(t, store, slug, 1, 16)
	body, ctype := buildMultiFileBundleUpload(t, map[string]string{
		"app.py":        "from shiny import App\n",
		"shinyhub.toml": "[access]\nviewer_groups=[\"team\"]\n",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/apps/"+slug+"/deploy", body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("Accept", deployevent.MediaType)
	unavailable := false
	rec := &afterManifestApplied{ResponseRecorder: httptest.NewRecorder(), after: func() {
		if _, err := store.DB().Exec("ALTER TABLE apps RENAME COLUMN description TO unreadable_description"); err != nil {
			t.Fatal(err)
		}
		unavailable = true
	}}
	srv.Router().ServeHTTP(rec, req)
	if !unavailable {
		t.Fatalf("the manifest was not applied: %s", rec.Body)
	}
	if _, err := store.GetAppBySlug(slug); err == nil {
		t.Fatal("metadata read did not fail")
	}
	if _, err := store.DB().Exec("ALTER TABLE apps RENAME COLUMN unreadable_description TO description"); err != nil {
		t.Fatal(err)
	}
	active, err := store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	var last deployevent.Event
	dec := json.NewDecoder(rec.Body)
	for dec.More() {
		var event deployevent.Event
		if err := dec.Decode(&event); err != nil {
			t.Fatal(err)
		}
		last = event
	}
	if last.Type != deployevent.TypeResult {
		t.Fatalf("version %s committed but terminal event was %+v", active.Version, last)
	}
	var got map[string]any
	if err := json.Unmarshal(last.Result, &got); err != nil {
		t.Fatal(err)
	}
	if got["slug"] != slug || got["current_version"] != active.Version || got["content_digest"] != active.ContentDigest || got["manifest"] == nil || got["deploy_count"] != nil || got["status"] != nil {
		t.Fatalf("unreliable result: %s", last.Result)
	}
	if warning, _ := got["warning"].(string); !strings.Contains(warning, "committed") || !strings.Contains(warning, "metadata") {
		t.Fatalf("missing warning: %s", last.Result)
	}
}

func TestDeploy_PostCommitCounterFailure(t *testing.T) {
	srv, store, token := newManifestE2EServer(t)
	defer srv.Close()
	const slug = "commit-count"
	defer srv.manager.Stop(slug)
	app := createGenerationTestApp(t, store, slug, 1, 16)
	installDBFailureTrigger(t, store, dbFailureTrigger{
		name: "reject_deploy_count", table: "apps", event: "UPDATE",
		condition: "NEW.deploy_count > OLD.deploy_count",
	})
	rec := deployManifest(t, srv, token, slug, "[access]\nviewer_groups=[\"team\"]\n")
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body)
	}
	active, err := store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if count, ok := got["deploy_count"]; !ok || count != nil || got["current_version"] != active.Version || got["status"] == nil {
		t.Errorf("version=%v, status=%v, count=%v, present=%t", got["current_version"], got["status"], count, ok)
	}
	if warning, _ := got["warning"].(string); !strings.Contains(warning, "count") {
		t.Errorf("missing counter warning: %q", warning)
	}
	events, err := store.ListAuditEvents("deploy", 1, 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("deploy audit events: %v %v", events, err)
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(events[0].Detail), &detail); err != nil {
		t.Fatal(err)
	}
	if count, ok := detail["deploy_count"]; !ok || count != nil || detail["version"] != active.Version {
		t.Errorf("inaccurate audit: %s", events[0].Detail)
	}
}
