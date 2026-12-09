package api

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stalledBody is a request body whose first Read reports on entered and
// then blocks until resume is closed, as a client that stops sending does.
type stalledBody struct {
	entered, resume chan struct{}
	r               *bytes.Reader
	started         bool
}

func newStalledBody(b []byte) *stalledBody {
	return &stalledBody{entered: make(chan struct{}), resume: make(chan struct{}), r: bytes.NewReader(b)}
}

func (b *stalledBody) Read(p []byte) (int, error) {
	if !b.started {
		b.started = true
		close(b.entered)
		<-b.resume
	}
	return b.r.Read(p)
}

// serveAsync serves req on srv's router and delivers the recorder once the
// handler returns.
func serveAsync(srv *Server, req *http.Request) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, req)
		done <- rr
	}()
	return done
}

// deleteDemoWithin deletes app "demo" and fails the test if the deletion
// does not answer within d.
func deleteDemoWithin(t *testing.T, srv *Server, token string, d time.Duration) {
	t.Helper()
	del := httptest.NewRequest(http.MethodDelete, "/api/apps/demo", nil)
	del.Header.Set("Authorization", "Bearer "+token)
	select {
	case rr := <-serveAsync(srv, del):
		if rr.Code != http.StatusOK {
			t.Fatalf("delete = %d %s", rr.Code, rr.Body.String())
		}
	case <-time.After(d):
		t.Fatalf("deletion waited more than %s for a request whose client stopped sending", d)
	}
}

// An upload reads its body outside the app mutation fence, so a client that
// stops sending mid-upload cannot hold a deletion that has already stopped
// the app. Once the body arrives the upload finds the app gone and writes
// nothing.
func TestDataPut_StalledBodyDoesNotHoldUpDeletion(t *testing.T) {
	srv, token := newDataLockTestServer(t, 100)
	putOnce(t, srv, token, "seed.txt", []byte("seed"))
	dataDir := filepath.Join(srv.cfg.Storage.AppDataDir, "demo")

	payload := []byte("late write")
	body := newStalledBody(payload)
	req := httptest.NewRequest(http.MethodPut, "/api/apps/demo/data/late.txt", body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.ContentLength = int64(len(payload))
	putDone := serveAsync(srv, req)
	released := false
	release := func() {
		if !released {
			released = true
			close(body.resume)
		}
	}
	t.Cleanup(release)
	select {
	case <-body.entered:
	case rr := <-putDone:
		t.Fatalf("upload answered %d before reading its body: %s", rr.Code, rr.Body.String())
	}

	deleteDemoWithin(t, srv, token, 5*time.Second)
	release()

	var rr *httptest.ResponseRecorder
	select {
	case rr = <-putDone:
	case <-time.After(10 * time.Second):
		t.Fatal("upload did not finish")
	}
	if rr.Code != http.StatusNotFound && rr.Code != http.StatusConflict {
		t.Errorf("upload to the deleted app = %d %s, want 404 or 409", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Errorf("data dir after deletion and a late upload: stat err = %v, want not exist", err)
	}
}

// A fenced route reads its body before taking the fence, for the same
// reason: a member revoke whose client stops sending must not keep a
// deletion waiting.
func TestFencedRoute_StalledBodyDoesNotHoldUpDeletion(t *testing.T) {
	srv, token := newDataLockTestServer(t, 0)
	body := newStalledBody([]byte(`{"username":"nobody"}`))
	req := httptest.NewRequest(http.MethodDelete, "/api/apps/demo/members", body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	revokeDone := serveAsync(srv, req)
	released := false
	release := func() {
		if !released {
			released = true
			close(body.resume)
		}
	}
	t.Cleanup(release)
	select {
	case <-body.entered:
	case rr := <-revokeDone:
		t.Fatalf("revoke answered %d before reading its body: %s", rr.Code, rr.Body.String())
	}

	deleteDemoWithin(t, srv, token, 5*time.Second)
	release()

	select {
	case rr := <-revokeDone:
		if rr.Code < 400 {
			t.Errorf("revoke on the deleted app = %d %s, want it refused", rr.Code, rr.Body.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("revoke did not finish")
	}
}

// The fences come from a fixed set, so slugs named by requests that are not
// yet authorized cannot grow the server's memory, while one slug always
// gets the same fence.
func TestAppMutationFence_IsDrawnFromAFixedSet(t *testing.T) {
	srv, _ := newDataLockTestServer(t, 0)
	first := &srv.appMutations[0]
	last := &srv.appMutations[appMutationStripes-1]
	for i := 0; i < 10000; i++ {
		slug := fmt.Sprintf("probe-%d", i)
		f := srv.appMutationFence(slug)
		found := false
		for j := range srv.appMutations {
			if f == &srv.appMutations[j] {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("fence for %q (%p) is not one of the server's %d stripes [%p..%p]", slug, f, appMutationStripes, first, last)
		}
		if again := srv.appMutationFence(slug); again != f {
			t.Fatalf("slug %q got two different fences", slug)
		}
	}
}

// countingBody counts the bytes the server reads from a request body.
type countingBody struct {
	r    io.Reader
	read int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

// The fence reads a body ahead only as far as its route accepts it. An icon
// declared over the icon cap is refused before any of it is read, and one of
// unknown length is read no further than one byte past the cap; both get the
// icon handlers' own 413.
func TestIconRoutes_RefuseAnOversizeBodyWithoutReadingIt(t *testing.T) {
	srv, token := newDataLockTestServer(t, 0)
	for _, tc := range []struct {
		path  string
		limit int64
	}{
		{"/api/apps/demo/icon", maxAppIconBytes},
		{"/api/apps/demo/icon/state", maxAppIconStateBytes},
	} {
		oversize := tc.limit + 100<<10
		for _, declared := range []bool{true, false} {
			body := &countingBody{r: bytes.NewReader(make([]byte, oversize))}
			req := httptest.NewRequest(http.MethodPut, tc.path, body)
			req.Header.Set("Authorization", "Bearer "+token)
			req.ContentLength = -1
			wantRead := tc.limit + 1
			if declared {
				req.ContentLength = oversize
				wantRead = 0
			}
			rr := httptest.NewRecorder()
			srv.Router().ServeHTTP(rr, req)
			if rr.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rr.Body.String(), iconTooLarge) {
				t.Errorf("%s (declared %v) = %d %s, want 413 %q", tc.path, declared, rr.Code, rr.Body.String(), iconTooLarge)
			}
			if body.read > wantRead {
				t.Errorf("%s (declared %v) read %d of %d bytes, want at most %d", tc.path, declared, body.read, oversize, wantRead)
			}
		}
	}
}

// A fenced JSON route refuses a body of unknown length over its cap with 413
// before its handler runs. The handler would otherwise decode the leading
// JSON value and apply it, ignoring the rest of an oversize body, whether
// the cap is the fence's own or the route's MaxBytesReader from LimitBody.
func TestFencedRoute_RefusesAnOversizeBodyOfUnknownLength(t *testing.T) {
	for _, tc := range []struct {
		name  string
		chain func(*Server) http.Handler
	}{
		{"fence cap", func(s *Server) http.Handler { return s.Router() }},
		{"route cap", func(s *Server) http.Handler { return s.LimitBody(s.Router()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, token := newDataLockTestServer(t, 0)
			before, err := srv.store.GetAppBySlug("demo")
			if err != nil {
				t.Fatalf("GetAppBySlug: %v", err)
			}
			want := "public"
			if before.Access == want {
				want = "private"
			}
			payload := append([]byte(`{"access":"`+want+`"}`), bytes.Repeat([]byte(" "), MaxJSONBody+1)...)
			req := httptest.NewRequest(http.MethodPatch, "/api/apps/demo/access", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			req.ContentLength = -1
			rr := httptest.NewRecorder()
			tc.chain(srv).ServeHTTP(rr, req)
			if rr.Code != http.StatusRequestEntityTooLarge {
				t.Errorf("oversize access PATCH = %d %s, want 413", rr.Code, rr.Body.String())
			}
			after, err := srv.store.GetAppBySlug("demo")
			if err != nil {
				t.Fatalf("GetAppBySlug: %v", err)
			}
			if after.Access != before.Access {
				t.Errorf("access after a refused oversize PATCH = %q, want %q unchanged", after.Access, before.Access)
			}
		})
	}
}

// A fenced request that times out while its body is still arriving has been
// answered as failed, so it must not apply its mutation once the body ends.
func TestFencedRoute_TimedOutRequestDoesNotMutate(t *testing.T) {
	srv, token := newDataLockTestServer(t, 0)
	before, err := srv.store.GetAppBySlug("demo")
	if err != nil {
		t.Fatalf("GetAppBySlug: %v", err)
	}
	want := "public"
	if before.Access == want {
		want = "private"
	}
	body := newStalledBody([]byte(`{"access":"` + want + `"}`))
	req := httptest.NewRequest(http.MethodPatch, "/api/apps/demo/access", body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	handlerDone := make(chan struct{})
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		srv.Router().ServeHTTP(w, r)
	})
	rr := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		http.TimeoutHandler(inner, 50*time.Millisecond, `{"error":"request timeout"}`).ServeHTTP(rr, req)
		close(served)
	}()
	<-body.entered
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("the timeout did not answer the request")
	}
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("timed-out PATCH = %d %s, want 503", rr.Code, rr.Body.String())
	}
	close(body.resume)
	select {
	case <-handlerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler did not finish after its body ended")
	}
	after, err := srv.store.GetAppBySlug("demo")
	if err != nil {
		t.Fatalf("GetAppBySlug: %v", err)
	}
	if after.Access != before.Access {
		t.Errorf("access after a timed-out PATCH = %q, want %q unchanged", after.Access, before.Access)
	}
}
