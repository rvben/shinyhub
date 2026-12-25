package api_test

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/deployevent"
)

func eventDeployRequest(t *testing.T, srv interface{ Router() http.Handler }, token, slug string) *httptest.ResponseRecorder {
	t.Helper()
	return eventDeployRequestTo(t, srv, token, slug, func(rec *httptest.ResponseRecorder) http.ResponseWriter { return rec })
}

// eventDeployRequestTo is eventDeployRequest with a wrapper around the response.
func eventDeployRequestTo(t *testing.T, srv interface{ Router() http.Handler }, token, slug string, wrap func(*httptest.ResponseRecorder) http.ResponseWriter) *httptest.ResponseRecorder {
	t.Helper()
	body, contentType := buildBundleUpload(t, "app.py", "print('events')\n")
	req := httptest.NewRequest(http.MethodPost, "/api/apps/"+slug+"/deploy", body)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", deployevent.MediaType)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(wrap(rec), req)
	return rec
}

func decodeDeployEvents(t *testing.T, rec *httptest.ResponseRecorder) []deployevent.Event {
	t.Helper()
	var events []deployevent.Event
	scanner := bufio.NewScanner(rec.Body)
	for scanner.Scan() {
		var event deployevent.Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatalf("decode event %q: %v", scanner.Text(), err)
		}
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return events
}

func seedEventDeployApp(t *testing.T, store *db.Store, slug string) string {
	t.Helper()
	hash, _ := testHashPassword("pass")
	if err := store.CreateUser(db.CreateUserParams{Username: "admin", PasswordHash: hash, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	u, _ := store.GetUserByUsername("admin")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: u.ID}); err != nil {
		t.Fatal(err)
	}
	token, _ := auth.IssueJWT(u.ID, u.Username, u.Role, "test-secret")
	return token
}

func TestDeployEventsNegotiationStreamsLifecycleAndOriginalResult(t *testing.T) {
	srv, store := newQuotaTestServer(t, t.TempDir(), 0)
	token := seedEventDeployApp(t, store, "event-ok")
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		p.Progress(deployevent.Phase("dependencies", deployevent.StatusStarted, "Building Python dependencies"))
		p.Progress(deployevent.Phase("dependencies", deployevent.StatusCompleted, "Dependencies ready"))
		return &deploy.PoolResult{Replicas: []deploy.Result{{Index: 0, PID: 1, Port: 20001}}}, nil
	})

	rec := eventDeployRequest(t, srv, token, "event-ok")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != deployevent.MediaType {
		t.Fatalf("status/content-type = %d %q: %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	events := decodeDeployEvents(t, rec)
	var lifecycle []string
	for _, event := range events {
		lifecycle = append(lifecycle, strings.TrimSuffix(event.Phase+" "+event.Status, " "))
	}
	if want := []string{"dependencies started", "dependencies completed", "commit started", "commit completed", ""}; !slices.Equal(lifecycle, want) {
		t.Fatalf("lifecycle events = %q, want %q", lifecycle, want)
	}
	terminal := events[len(events)-1]
	if terminal.Type != deployevent.TypeResult || len(terminal.Result) == 0 {
		t.Fatalf("terminal event = %#v", terminal)
	}
	var result map[string]any
	if err := json.Unmarshal(terminal.Result, &result); err != nil || result["deploy_count"] != float64(1) {
		t.Fatalf("normal deploy result was not preserved: %#v, %v", result, err)
	}
}

// resultWatcher calls onResult as a streaming client receives the deploy result.
type resultWatcher struct {
	*httptest.ResponseRecorder
	onResult func()
}

func (w resultWatcher) Write(line []byte) (int, error) {
	var event deployevent.Event
	if err := json.Unmarshal(line, &event); err == nil && event.Type == deployevent.TypeResult {
		w.onResult()
	}
	return w.ResponseRecorder.Write(line)
}

// A client does not wait for the deletion of old versions, which only takes
// longer the more packages they have. With a disk quota it does: a data upload
// right after the deploy would be refused for the space they still take.
func TestDeployResultDoesNotWaitForOldVersions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		quotaMB    int
		goneBefore bool
	}{{"no quota", 0, false}, {"quota", 100, true}} {
		t.Run(tc.name, func(t *testing.T) {
			appsDir := t.TempDir()
			srv, store := newQuotaTestServer(t, appsDir, tc.quotaMB)
			token := seedEventDeployApp(t, store, "event-prune")
			srv.SetDeployRunForTest(func(deploy.Params) (*deploy.PoolResult, error) {
				return &deploy.PoolResult{Replicas: []deploy.Result{{Index: 0, PID: 1, Port: 20001}}}, nil
			})
			// The server keeps five versions besides the active one.
			for i := range 6 {
				if err := os.MkdirAll(deploy.BundleDir(appsDir, "event-prune", fmt.Sprint(i)), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			oldest := deploy.BundleDir(appsDir, "event-prune", "0")
			gone := func() bool {
				_, err := os.Stat(oldest)
				return errors.Is(err, os.ErrNotExist)
			}
			results := 0
			rec := eventDeployRequestTo(t, srv, token, "event-prune", func(rec *httptest.ResponseRecorder) http.ResponseWriter {
				return resultWatcher{rec, func() {
					results++
					if gone() != tc.goneBefore {
						t.Errorf("the oldest version is gone as the client gets the result: %t, want %t", gone(), tc.goneBefore)
					}
				}}
			})
			if results != 1 {
				t.Fatalf("got %d results, want one: %s", results, rec.Body.String())
			}
			if !gone() {
				t.Error("the oldest version is still there after the deploy")
			}
		})
	}
}

func TestDeployEventsFailureNamesEnginePhaseAndRetainsFailureKind(t *testing.T) {
	srv, store := newQuotaTestServer(t, t.TempDir(), 0)
	token := seedEventDeployApp(t, store, "event-fail")
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		p.Progress(deployevent.Phase("dependencies", deployevent.StatusStarted, "Building Python dependencies"))
		p.Progress(deployevent.Phase("dependencies", deployevent.StatusFailed, "Python dependency build failed"))
		return nil, errors.New("uv sync: package not found")
	})

	rec := eventDeployRequest(t, srv, token, "event-fail")
	if rec.Code != http.StatusOK {
		t.Fatalf("a begun stream must retain HTTP 200, got %d", rec.Code)
	}
	events := decodeDeployEvents(t, rec)
	terminal := events[len(events)-1]
	if terminal.Type != deployevent.TypeError || terminal.Phase != "dependencies" || terminal.FailureKind != "build_failed" || terminal.StatusCode != 500 {
		t.Fatalf("terminal event = %#v", terminal)
	}
}

func TestDeployEventsNegotiationKeepsEarlyValidationHTTPStatus(t *testing.T) {
	srv, store := newQuotaTestServer(t, t.TempDir(), 0)
	token := seedEventDeployApp(t, store, "event-bad")
	req := httptest.NewRequest(http.MethodPost, "/api/apps/event-bad/deploy", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", deployevent.MediaType)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Content-Type") == deployevent.MediaType {
		t.Fatalf("early validation changed protocol: %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
}
