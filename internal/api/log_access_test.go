package api_test

import (
	"bufio"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
)

// logFixture is an app with output of its own and a scheduled run that is still
// going, both readable by a member who manages the app.
type logFixture struct {
	srv      *api.Server
	store    *db.Store
	memberID int64
	paths    map[string]string // the log file behind each URL
	runID    int64
}

func newLogFixture(t *testing.T) *logFixture {
	t.Helper()
	srv, store, appsDir := newLogsTestServer(t)
	ownerID, _ := mkUser(t, store, "owner", "developer")
	memberID, _ := mkUser(t, store, "member", "developer")
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "myapp", Name: "My App", OwnerID: ownerID}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug("myapp")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.GrantAppAccessWithRole("myapp", memberID, "manager"); err != nil {
		t.Fatal(err)
	}
	writeCurrentLogsTestOutput(t, store, appsDir, []byte("first\n"))
	schedID, err := store.CreateSchedule(db.CreateScheduleParams{
		AppID: app.ID, Name: "x", CronExpr: "* * * * *", CommandJSON: `["true"]`,
		Enabled: true, TimeoutSeconds: 10, OverlapPolicy: "skip", MissedPolicy: "skip",
	})
	if err != nil {
		t.Fatal(err)
	}
	runLog := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(runLog, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runID, err := store.InsertScheduleRun(db.InsertScheduleRunParams{
		ScheduleID: schedID, Status: "running", Trigger: "manual", StartedAt: time.Now().UTC(), LogPath: runLog,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &logFixture{srv: srv, store: store, memberID: memberID, runID: runID, paths: map[string]string{
		"/api/apps/myapp/logs": filepath.Join(appsDir, "myapp", "app-0.log"),
		fmt.Sprintf("/api/apps/myapp/schedules/%d/runs/%d/logs", schedID, runID): runLog,
	}}
}

// session signs the member in for ttl.
func (f *logFixture) session(t *testing.T, ttl time.Duration) string {
	t.Helper()
	member, err := f.store.GetUserByID(f.memberID)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := auth.IssueBrowserSession(member.ContextUser(), "test-secret", time.Now(), ttl, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + token
}

func getLogs(t *testing.T, host, path, credential string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, host+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", credential)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	return res
}

// readUntil returns what the stream sent up to and including the first line
// that contains want, and false when the stream ended without one.
func readUntil(t *testing.T, stream *bufio.Reader, want string) (string, bool) {
	t.Helper()
	type result struct {
		text  string
		found bool
	}
	done := make(chan result, 1)
	go func() {
		var got strings.Builder
		for {
			line, err := stream.ReadString('\n')
			got.WriteString(line)
			if err != nil || strings.Contains(line, want) {
				done <- result{got.String(), err == nil}
				return
			}
		}
	}()
	select {
	case r := <-done:
		return r.text, r.found
	case <-time.After(10 * time.Second):
		t.Fatalf("the stream neither ended nor sent %q within 10s", want)
		return "", false
	}
}

// A followed log ends when its reader could no longer open it.
func TestFollowedLogEndsWithTheAccessOfItsReader(t *testing.T) {
	rawKey := "shk_" + strings.Repeat("e", 64)
	for _, tc := range []struct {
		name string
		ttl  time.Duration
		key  bool
		lose func(*logFixture) error
		then int // the answer to a new request
	}{
		{name: "membership removed", lose: func(f *logFixture) error { return f.store.RevokeAppAccess("myapp", f.memberID) }, then: http.StatusNotFound},
		{name: "manager made viewer", lose: func(f *logFixture) error {
			return f.store.GrantAppAccessWithRole("myapp", f.memberID, "viewer")
		}, then: http.StatusForbidden},
		{name: "user deleted", lose: func(f *logFixture) error { return f.store.DeleteUser(f.memberID) }, then: http.StatusUnauthorized},
		{name: "sessions revoked", lose: func(f *logFixture) error { return f.store.BumpTokenEpoch(f.memberID) }, then: http.StatusUnauthorized},
		{name: "session expired", ttl: 4 * time.Second, lose: func(*logFixture) error { return nil }, then: http.StatusUnauthorized},
		{name: "key deleted", key: true, lose: func(f *logFixture) error {
			_, err := f.store.DB().Exec(`DELETE FROM api_keys WHERE name = 'laptop'`)
			return err
		}, then: http.StatusUnauthorized},
		{name: "key expired", key: true, ttl: 4 * time.Second, lose: func(*logFixture) error { return nil }, then: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLogFixture(t)
			f.srv.SetLogHeartbeat(50 * time.Millisecond)
			host := httptest.NewServer(f.srv.Router())
			t.Cleanup(host.Close)
			ttl := tc.ttl
			if ttl == 0 {
				ttl = time.Hour
			}
			var credential string
			if tc.key {
				expires := time.Now().Add(ttl).UTC()
				if _, _, err := f.store.CreateAPIKey(db.CreateAPIKeyParams{UserID: f.memberID, KeyHash: auth.HashAPIKey(rawKey), Name: "laptop", ExpiresAt: &expires}); err != nil {
					t.Fatal(err)
				}
				credential = "Token " + rawKey
			} else {
				credential = f.session(t, ttl)
			}

			streams := map[string]*bufio.Reader{}
			for path := range f.paths {
				res := getLogs(t, host.URL, path, credential)
				if res.StatusCode != http.StatusOK {
					t.Fatalf("%s: status %d", path, res.StatusCode)
				}
				streams[path] = bufio.NewReader(res.Body)
				if got, ok := readUntil(t, streams[path], "heartbeat"); !ok || !strings.Contains(got, "first") {
					t.Fatalf("%s: stream did not start: %q", path, got)
				}
			}
			if err := tc.lose(f); err != nil {
				t.Fatal(err)
			}
			for path, stream := range streams {
				// A run that is not over must not be reported as complete.
				if got, found := readUntil(t, stream, "event: complete"); found {
					t.Errorf("%s: reported a run that is still going as complete: %q", path, got)
				}
				if res := getLogs(t, host.URL, path, credential); res.StatusCode != tc.then {
					t.Errorf("%s: a new request got %d, want %d", path, res.StatusCode, tc.then)
				}
			}
		})
	}
}

// A database that cannot be asked takes nothing away from the reader.
func TestFollowedLogOutlastsADatabaseError(t *testing.T) {
	f := newLogFixture(t)
	if f.store.IsPostgres() {
		t.Skip("the output of an app is appended to a file here")
	}
	f.srv.SetLogHeartbeat(20 * time.Millisecond)
	host := httptest.NewServer(f.srv.Router())
	t.Cleanup(host.Close)
	for path, file := range f.paths {
		stream := bufio.NewReader(getLogs(t, host.URL, path, f.session(t, time.Hour)).Body)
		readUntil(t, stream, "heartbeat")
		if _, err := f.store.DB().Exec(`ALTER TABLE revoked_tokens RENAME TO revoked_tokens_away`); err != nil {
			t.Fatal(err)
		}
		for range 5 {
			if _, ok := readUntil(t, stream, "heartbeat"); !ok {
				t.Fatalf("%s: the stream ended on a database error", path)
			}
		}
		out, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := out.WriteString("second\n"); err != nil {
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
		if _, ok := readUntil(t, stream, "second"); !ok {
			t.Errorf("%s: later output did not arrive", path)
		}
		if _, err := f.store.DB().Exec(`ALTER TABLE revoked_tokens_away RENAME TO revoked_tokens`); err != nil {
			t.Fatal(err)
		}
	}
}

// The log of a queued run can take long to appear. Who may read it is decided
// again when it does.
func TestRunLogThatAppearsLateIsAuthorizedAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		ttl  time.Duration
		lose func(*logFixture) error
		want int
	}{
		{"nothing changed", time.Hour, func(*logFixture) error { return nil }, http.StatusOK},
		{"membership removed", time.Hour, func(f *logFixture) error { return f.store.RevokeAppAccess("myapp", f.memberID) }, http.StatusNotFound},
		{"sessions revoked", time.Hour, func(f *logFixture) error { return f.store.BumpTokenEpoch(f.memberID) }, http.StatusUnauthorized},
		{"session expired", 4 * time.Second, func(*logFixture) error { time.Sleep(5 * time.Second); return nil }, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLogFixture(t)
			var path, file string
			for path, file = range f.paths {
				if strings.Contains(path, "/runs/") {
					break
				}
			}
			setLogPath := func(value string) {
				if err := f.store.SetScheduleRunLogPath(f.runID, value); err != nil {
					t.Fatal(err)
				}
			}
			setLogPath("")
			admitted := make(chan struct{}, 1)
			f.srv.SetAppMutationAuthorizedHook(func(*http.Request) { admitted <- struct{}{} })
			host := httptest.NewServer(f.srv.Router())
			t.Cleanup(host.Close)
			credential := f.session(t, tc.ttl)
			status := make(chan int, 1)
			go func() {
				req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, host.URL+path, nil)
				req.Header.Set("Authorization", credential)
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					status <- 0
					return
				}
				res.Body.Close()
				status <- res.StatusCode
			}()
			<-admitted
			if err := tc.lose(f); err != nil {
				t.Fatal(err)
			}
			setLogPath(file)
			select {
			case got := <-status:
				if got != tc.want {
					t.Errorf("status = %d, want %d", got, tc.want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("no answer within 10s")
			}
		})
	}
}
