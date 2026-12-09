package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// An upload admitted before the app was deleted must not write once the
// deletion has removed the app's data: it would recreate a directory nothing
// owns and nothing cleans up. The upload here queues behind the per-app quota
// lock, the window between the request's authorization and its write.
func TestDataPut_QueuedBehindDeletionDoesNotRecreateTheDataDir(t *testing.T) {
	srv, token := newDataLockTestServer(t, 100)
	putOnce(t, srv, token, "seed.txt", []byte("seed"))
	dataDir := filepath.Join(srv.cfg.Storage.AppDataDir, "demo")
	if _, err := os.Stat(dataDir); err != nil {
		t.Fatalf("seed upload did not create the data dir: %v", err)
	}

	release := srv.acquireDataLock("demo")
	waiting := make(chan struct{}, 1)
	srv.dataLockWait = func(string) {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	released := false
	t.Cleanup(func() {
		if !released {
			release()
		}
	})
	body := []byte("late write")
	putDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPut, "/api/apps/demo/data/late.txt", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.ContentLength = int64(len(body))
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, req)
		putDone <- rr
	}()
	// The upload is past authorization once it waits on the lock.
	select {
	case <-waiting:
	case rr := <-putDone:
		t.Fatalf("upload answered %d without waiting for the data lock: %s", rr.Code, rr.Body.String())
	}

	del := httptest.NewRequest(http.MethodDelete, "/api/apps/demo", nil)
	del.Header.Set("Authorization", "Bearer "+token)
	delRR := httptest.NewRecorder()
	deleted := make(chan struct{})
	go func() { srv.Router().ServeHTTP(delRR, del); close(deleted) }()

	// The queued upload holds nothing deletion needs, so deletion finishes
	// before the upload gets the lock.
	select {
	case <-deleted:
	case <-time.After(10 * time.Second):
		t.Fatal("deletion waited for an upload queued on the data lock")
	}
	release()
	released = true

	var putRR *httptest.ResponseRecorder
	select {
	case putRR = <-putDone:
	case <-time.After(10 * time.Second):
		t.Fatal("upload did not finish")
	}
	select {
	case <-deleted:
	case <-time.After(10 * time.Second):
		t.Fatal("deletion did not finish")
	}
	if delRR.Code != http.StatusOK {
		t.Fatalf("DELETE = %d: %s", delRR.Code, delRR.Body.String())
	}
	if putRR.Code == http.StatusOK {
		t.Fatalf("upload after deletion answered 200: %s", putRR.Body.String())
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("data dir of the deleted app exists after the upload (stat err %v); want it gone", err)
	}
}

// An upload whose destination cannot hold a file, here one under a path that
// is already a regular file, is refused before its body is received.
func TestDataPut_RefusesAnUnwritableDestinationBeforeReadingTheBody(t *testing.T) {
	srv, token := newDataLockTestServer(t, 100)
	putOnce(t, srv, token, "file", []byte("seed"))

	payload := []byte("nested write")
	body := &countingBody{r: bytes.NewReader(payload)}
	req := httptest.NewRequest(http.MethodPut, "/api/apps/demo/data/file/nested", body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.ContentLength = int64(len(payload))
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)
	if rr.Code < 400 {
		t.Fatalf("upload under a regular file = %d %s, want it refused", rr.Code, rr.Body.String())
	}
	if body.read != 0 {
		t.Errorf("server read %d of %d body bytes before refusing the destination, want 0", body.read, len(payload))
	}
}
