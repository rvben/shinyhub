package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rvben/shinyhub/internal/deployevent"
	"github.com/rvben/shinyhub/internal/fleet"
)

func TestDeploymentFailureLogs(t *testing.T) {
	const sources = `{"sources":[
		{"run_id":"healthy","replica":0,"deployment_id":6,"current":true},
		{"run_id":"unknown","replica":0},
		{"run_id":"empty","replica":0,"deployment_id":7,"status":"crashed","has_log":false},
		{"run_id":"sibling","replica":1,"deployment_id":7,"status":"stopped"},
		{"run_id":"broken","replica":2,"deployment_id":7,"status":"crashed","current":false}
	]}`
	for _, tc := range []struct {
		name, header, sources string
		stream, fleet         bool
		wantSources, wantRun  int32
	}{
		{"plain", "7", sources, false, false, 1, 1},
		{"stream", "7", sources, true, false, 1, 1},
		{"wait", "7", sources, false, false, 1, 1},
		{"fleet-plain", "7", sources, false, true, 1, 1},
		{"fleet-stream", "7", sources, true, true, 1, 1},
		{"ignored-filter", "7", `{"sources":[{"run_id":"healthy","replica":0,"deployment_id":6}]}`, true, false, 1, 0},
		{"no-run", "7", `{"sources":[{"deployment_id":7,"replica":0}]}`, false, true, 1, 0},
		{"unavailable", "7", "", false, false, 1, 0},
		{"invalid-id", "garbage", sources, false, false, 0, 0},
		{"zero-id", "0", sources, true, false, 0, 0},
		{"legacy-run", "7", `{"sources":[{"replica":0,"deployment_id":7,"run_id":"legacy"}]}`, true, false, 1, 0},
		{"no-deployment", "none", sources, true, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var uploads, lookups, reads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if answerCreate(w, r) {
					return
				}
				switch r.URL.Path {
				case "/api/apps/demo":
					if tc.name == "wait" && uploads.Load() != 0 {
						fmt.Fprint(w, `{"app":{"status":"crashed"}}`)
						return
					}
					fmt.Fprint(w, `{"app":{"status":"running"}}`)
				case "/api/apps/demo/deploy":
					uploads.Add(1)
					w.Header().Set("X-ShinyHub-Deployment-ID", tc.header)
					if tc.name == "wait" {
						fmt.Fprint(w, `{"slug":"demo","deploy_count":2,"status":"running"}`)
					} else if tc.stream {
						w.Header().Set("Content-Type", deployevent.MediaType)
						fmt.Fprintln(w, `{"type":"error","phase":"replicas","status_code":500,"message":"candidate exited"}`)
					} else {
						w.WriteHeader(500)
						fmt.Fprint(w, `{"error":"deploy failed: candidate exited"}`)
					}
				case "/api/apps/demo/logs/sources":
					lookups.Add(1)
					if r.URL.Query().Get("deployment_id") != "7" {
						t.Errorf("unscoped lookup %s", r.URL)
					}
					if tc.sources == "" {
						http.Error(w, "unavailable", 503)
						return
					}
					fmt.Fprint(w, tc.sources)
				case "/api/apps/demo/logs":
					reads.Add(1)
					q := r.URL.Query()
					if q.Get("run") != "broken" || q.Get("replica") != "2" || q.Get("follow") != "false" {
						fmt.Fprintln(w, "healthy traffic")
						return
					}
					fmt.Fprintln(w, "candidate traceback")
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			dir := t.TempDir()
			writeFile(t, dir, "app.py", "print('demo')")
			writeFile(t, dir, "requirements.txt", "shiny\n")
			var out string
			if tc.fleet {
				cfg := &cliConfig{Host: srv.URL, Token: "shk_test"}
				r := convergeApp(cfg, fleet.AppDiff{Slug: "demo", Action: fleet.ActionCreate}, fleet.AppEntry{Slug: "demo", Source: "./x", Visibility: "private"}, fleet.ObservedApp{}, dir, convergeOpts{fleetID: "eu", runID: "r"}, "fleet:eu", io.Discard)
				if r.status != statusFailed || r.err == nil {
					t.Fatalf("expected deploy failure, got %+v", r)
				}
				out = strings.Join(resultToJSON(r).LogTail, "\n")
			} else {
				writeTestCLIConfig(t, srv.URL)
				var err error
				out, err = execCLI(t, "deploy", dir, "--slug", "demo", "--wait", "--wait-timeout", "2")
				if err == nil {
					t.Fatal("expected deploy failure")
				}
			}
			if strings.Contains(out, "healthy traffic") || strings.Contains(out, "candidate traceback") != (tc.wantRun == 1) {
				t.Errorf("wrong deployment log output: %s", out)
			}
			if uploads.Load() != 1 || lookups.Load() != tc.wantSources || reads.Load() != tc.wantRun {
				t.Fatalf("uploads=%d sources=%d logs=%d, want 1/%d/%d", uploads.Load(), lookups.Load(), reads.Load(), tc.wantSources, tc.wantRun)
			}
		})
	}
}

func TestDeploymentFailureLogsFleetRetry(t *testing.T) {
	var uploads, reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answerCreate(w, r) {
			return
		}
		switch r.URL.Path {
		case "/api/apps/demo":
			fmt.Fprint(w, `{"app":{"status":"running"}}`)
		case "/api/apps/demo/deploy":
			w.Header().Set("X-ShinyHub-Deployment-ID", fmt.Sprint(uploads.Add(1)))
			w.WriteHeader(500)
			fmt.Fprint(w, `{"error":"deploy failed","failure_kind":"server_error"}`)
		case "/api/apps/demo/logs/sources":
			if r.URL.Query().Get("deployment_id") != "2" {
				t.Errorf("looked up wrong attempt: %v", r.URL)
			}
			fmt.Fprint(w, `{"sources":[{"run_id":"first","replica":0,"deployment_id":1},{"run_id":"second","replica":0,"deployment_id":2}]}`)
		case "/api/apps/demo/logs":
			reads.Add(1)
			if r.URL.Query().Get("run") != "second" {
				t.Errorf("read wrong attempt: %v", r.URL)
			}
			http.Error(w, `{"error":"no log available"}`, 404)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	writeFile(t, dir, "app.py", "print('demo')")
	cfg := &cliConfig{Host: srv.URL, Token: "shk_test"}
	r := convergeApp(cfg, fleet.AppDiff{Slug: "demo", Action: fleet.ActionCreate}, fleet.AppEntry{Slug: "demo", Source: "./x", Visibility: "private"}, fleet.ObservedApp{}, dir, convergeOpts{fleetID: "eu", runID: "r", retries: 1}, "fleet:eu", io.Discard)
	if r.status != statusFailed || r.err == nil || len(r.logTail) != 0 || uploads.Load() != 2 || reads.Load() != 1 {
		t.Fatalf("status=%v error=%v tail=%q uploads=%d reads=%d", r.status, r.err, r.logTail, uploads.Load(), reads.Load())
	}
}

func TestFleetFailureLogScope(t *testing.T) {
	for _, tc := range []struct {
		name             string
		code             int
		body             string
		retries          int
		stream, wantTail bool
	}{
		{"health", 200, `{"status":"ok"}`, 0, false, true},
		{"health-retry", 200, `{"status":"ok"}`, 1, false, true},
		{"digest", 200, `{"status":"ok"}`, 0, false, false},
		{"digest-then-crash", 200, `{"status":"ok"}`, 1, false, true},
		{"quota", 413, `{"error":"app disk quota exceeded"}`, 0, false, false},
		{"pressure", 409, `{"failure_kind":"capacity","error":"working version preserved"}`, 0, false, false},
		{"capacity", 503, `{"failure_kind":"capacity","error":"capacity unavailable"}`, 0, false, false},
		{"stream-capacity", 200, `{"type":"error","status_code":503,"failure_kind":"capacity","message":"capacity unavailable"}`, 0, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var uploads, lookups, reads, digestReads atomic.Int32
			digestFailure := strings.HasPrefix(tc.name, "digest")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if answerCreate(w, r) {
					return
				}
				switch r.URL.Path {
				case "/api/apps":
					digestReads.Add(1)
					http.Error(w, "readback unavailable", http.StatusServiceUnavailable)
				case "/api/apps/demo":
					if digestFailure && digestReads.Load() == 0 {
						fmt.Fprint(w, `{"app":{"status":"running"}}`)
						return
					}
					fmt.Fprint(w, `{"app":{"status":"crashed"}}`)
				case "/api/apps/demo/deploy":
					uploads.Add(1)
					if tc.wantTail || digestFailure {
						w.Header().Set("X-ShinyHub-Deployment-ID", "13")
					}
					if tc.stream {
						w.Header().Set("Content-Type", deployevent.MediaType)
					}
					w.WriteHeader(tc.code)
					fmt.Fprint(w, tc.body)
				case "/api/apps/demo/logs/sources":
					lookups.Add(1)
					if r.URL.Query().Get("deployment_id") != "13" {
						t.Errorf("unscoped lookup %s", r.URL)
					}
					fmt.Fprint(w, `{"sources":[{"run_id":"crash","replica":0,"deployment_id":13}]}`)
				case "/api/apps/demo/logs":
					reads.Add(1)
					if r.URL.Query().Get("run") != "crash" {
						fmt.Fprintln(w, "healthy traffic")
						return
					}
					fmt.Fprintln(w, "candidate traceback")
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			dir := t.TempDir()
			writeFile(t, dir, "app.py", "print('demo')")
			cfg := &cliConfig{Host: srv.URL, Token: "shk_test"}
			var progress strings.Builder
			r := convergeApp(cfg, fleet.AppDiff{Slug: "demo", Action: fleet.ActionCreate}, fleet.AppEntry{Slug: "demo", Source: "./x", Visibility: "private"}, fleet.ObservedApp{}, dir, convergeOpts{fleetID: "eu", runID: "r", retries: tc.retries}, "fleet:eu", &progress)
			want := int32(0)
			if tc.wantTail {
				want = 1
			}
			if digestFailure && digestReads.Load() != 1 {
				t.Fatalf("digest reads=%d, want 1", digestReads.Load())
			}
			if r.err == nil || uploads.Load() != 1 || lookups.Load() != want || reads.Load() != want || strings.Contains(progress.String(), "healthy traffic") || strings.Contains(strings.Join(r.logTail, "\n"), "candidate traceback") != tc.wantTail || len(r.warnings) > 0 {
				t.Fatalf("error=%v uploads=%d lookups=%d reads=%d tail=%q progress=%q warnings=%v", r.err, uploads.Load(), lookups.Load(), reads.Load(), r.logTail, progress.String(), r.warnings)
			}
		})
	}
}
