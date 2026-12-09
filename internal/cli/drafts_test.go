package cli

import (
	"archive/zip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/bundle"
	"github.com/rvben/shinyhub/internal/db"
)

func TestDeployDraftUsesDedicatedEndpointAndRetainsDigest(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte("from shiny import App\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.URL.Path != "/api/apps/demo/drafts" {
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("ttl") != "2h0m0s" {
			t.Errorf("ttl=%s", r.URL.Query().Get("ttl"))
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
		}
		defer r.MultipartForm.RemoveAll()
		f, h, err := r.FormFile("bundle")
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		zr, err := zip.NewReader(f, h.Size)
		if err != nil {
			t.Error(err)
			return
		}
		digest, err := bundle.DigestZipReader(zr)
		if err != nil {
			t.Error(err)
			return
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(db.DeploymentDraft{ID: "draft123", ContentDigest: digest})
	}))
	defer srv.Close()
	t.Setenv("SHINYHUB_HOST", srv.URL)
	t.Setenv("SHINYHUB_TOKEN", "shk_test")
	stdout, _, err := execCLISplit(t, "deploy", dir, "--slug", "demo", "--draft", "--draft-ttl", "2h", "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatalf("draft unexpectedly mutated other endpoints: %v", calls)
	}
	var d db.DeploymentDraft
	if err := json.Unmarshal([]byte(stdout), &d); err != nil {
		t.Fatal(err)
	}
	if d.ID != "draft123" || d.ContentDigest == "" {
		t.Fatalf("output: %s", stdout)
	}
}

func TestDraftOldServerCannotFallBackToProductionDeploy(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "app.py"), []byte("from shiny import App\n"), 0600)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/apps/demo/drafts" {
			t.Errorf("unsafe fallback: %s", r.URL.Path)
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	t.Setenv("SHINYHUB_HOST", srv.URL)
	t.Setenv("SHINYHUB_TOKEN", "shk_test")
	_, err := execCLI(t, "deploy", dir, "--slug", "demo", "--draft")
	if err == nil || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestDraftFlagsRejectAmbiguousMutations(t *testing.T) {
	for _, flag := range []string{"--watch", "--start", "--wait", "--allow-downtime", "--wait-for-warm"} {
		_, err := execCLI(t, "deploy", ".", "--draft", flag)
		if err == nil || !strings.Contains(err.Error(), "--draft cannot") {
			t.Errorf("%s: %v", flag, err)
		}
	}
}

func TestDraftPromotePassesOnlyExplicitDowntime(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(map[bool]string{false: "guarded", true: "explicit"}[allow], func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/api/apps/demo/drafts/draft123/promote" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				if (r.Header.Get("X-ShinyHub-Allow-Downtime") == "1") != allow {
					t.Errorf("downtime header mismatch")
				}
				w.Write([]byte(`{"status":"stopped","kept_stopped":true}`))
			}))
			defer srv.Close()
			t.Setenv("SHINYHUB_HOST", srv.URL)
			t.Setenv("SHINYHUB_TOKEN", "shk_test")
			args := []string{"drafts", "promote", "demo", "draft123", "-o", "json"}
			if allow {
				args = append(args, "--allow-downtime")
			}
			stdout, err := execCLI(t, args...)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stdout, `"kept_stopped":true`) {
				t.Fatalf("lost deployment result: %s", stdout)
			}
		})
	}
}

// A draft preview runs the deploy handler and forwards its failure body, so a
// preview that fails with a stated failure kind carries the same hint as a
// deploy, and keeps its kind and exit code.
func TestDraftPreviewFailureHintsFromStatedFailureKind(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/apps/demo/drafts/draft123/preview" {
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Shinyhub-Draft-Preview", "demo-draft123")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"deploy failed: boom","failure_kind":"build_failed"}`)
	}))
	defer srv.Close()
	t.Setenv("SHINYHUB_HOST", srv.URL)
	t.Setenv("SHINYHUB_TOKEN", "shk_test")
	_, _, err := execCLISplit(t, "drafts", "preview", "demo", "draft123")
	if err == nil {
		t.Fatal("expected the preview to fail")
	}
	assertDeployFailureEnvelope(t, err, http.StatusInternalServerError,
		"preview demo-draft123 exists but did not start; retry preview once the cause is fixed: draft (500 Internal Server Error): deploy failed: boom",
		wantBuildFailedHint)
}

// A draft whose preview cleanup the server deferred is still deleted, but the
// caller is told the preview's files are not gone yet.
func TestDraftsDelete_WarnsAboutDeferredPreviewCleanup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/api/apps/demo/drafts/draft123" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"status":"deleted","id":"draft123","preview_cleanup":"deferred","message":"retried at next start"}`)
	}))
	defer srv.Close()
	t.Setenv("SHINYHUB_HOST", srv.URL)
	t.Setenv("SHINYHUB_TOKEN", "shk_test")
	stdout, stderr, err := execCLISplit(t, "drafts", "delete", "demo", "draft123", "-o", "table")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !strings.Contains(stdout, "Deleted draft draft123") || !strings.Contains(stderr, "preview cleanup deferred: retried at next start") {
		t.Fatalf("stdout %q / stderr %q do not report the deferred preview cleanup", stdout, stderr)
	}
}

// A draft deletion whose response does not say how preview cleanup went, an
// older server's or one cut short, still reports the draft deleted, with the
// preview cleanup unknown, so the caller does not retry an already-deleted
// draft. Only a stated "complete" passes without a warning.
func TestDraftsDelete_ReportsAnUnstatedPreviewCleanupAsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name        string
		respond     func(w http.ResponseWriter)
		wantUnknown bool
	}{
		{name: "truncated body", respond: func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "200")
			_, _ = io.WriteString(w, `{"status":"deleted","id":"dr`)
		}, wantUnknown: true},
		{name: "older server", respond: func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, `{"status":"deleted","id":"draft123"}`)
		}, wantUnknown: true},
		{name: "cleanup stated complete", respond: func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, `{"status":"deleted","id":"draft123","preview_cleanup":"complete"}`)
		}, wantUnknown: false},
	} {
		for _, format := range []string{"table", "json"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				resetFormatState(t)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { tc.respond(w) }))
				defer srv.Close()
				t.Setenv("SHINYHUB_HOST", srv.URL)
				t.Setenv("SHINYHUB_TOKEN", "shk_test")
				stdout, stderr, err := execCLISplit(t, "drafts", "delete", "demo", "draft123", "-o", format)
				if err != nil {
					t.Fatalf("delete: %v (stdout %q, stderr %q)", err, stdout, stderr)
				}
				if format == "table" {
					warned := strings.Contains(stderr, "preview cleanup unknown")
					if !strings.Contains(stdout, "Deleted draft draft123") || warned != tc.wantUnknown {
						t.Fatalf("stdout %q / stderr %q: want the draft deleted and an unknown-cleanup warning = %v", stdout, stderr, tc.wantUnknown)
					}
					return
				}
				var obj map[string]any
				if err := json.Unmarshal([]byte(stdout), &obj); err != nil {
					t.Fatalf("stdout not JSON: %q", stdout)
				}
				want := "complete"
				if tc.wantUnknown {
					want = "unknown"
				}
				if obj["status"] != "deleted" || obj["preview_cleanup"] != want {
					t.Fatalf("output = %v, want status deleted and preview_cleanup %s", obj, want)
				}
			})
		}
	}
}

// A deferred preview cleanup names the retry pinned to the preview app's ID,
// which another app cannot match once the deletion has finished and freed
// the slug.
func TestDraftsDelete_DeferredPreviewCleanupNamesTheGuardedRetry(t *testing.T) {
	resetFormatState(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"status":"deleted","id":"draft123","preview_cleanup":"deferred","preview_slug":"preview-abc","preview_app_id":12,"message":"the preview is gone, but its deletion could not be finished yet"}`)
	}))
	defer srv.Close()
	t.Setenv("SHINYHUB_HOST", srv.URL)
	t.Setenv("SHINYHUB_TOKEN", "shk_test")
	stdout, stderr, err := execCLISplit(t, "drafts", "delete", "demo", "draft123", "-o", "table")
	if err != nil {
		t.Fatalf("delete: %v (stdout %q, stderr %q)", err, stdout, stderr)
	}
	if !strings.Contains(stderr, "preview cleanup deferred") || !strings.Contains(stderr, "shinyhub apps delete preview-abc --if-app-id 12") {
		t.Fatalf("stderr %q does not report the deferred cleanup and its guarded retry", stderr)
	}
}
