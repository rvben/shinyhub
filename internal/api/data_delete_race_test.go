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
	waitForDataLockWaiter(t, srv, "demo")

	del := httptest.NewRequest(http.MethodDelete, "/api/apps/demo", nil)
	del.Header.Set("Authorization", "Bearer "+token)
	delRR := httptest.NewRecorder()
	deleted := make(chan struct{})
	go func() { srv.Router().ServeHTTP(delRR, del); close(deleted) }()

	// Deletion may wait for the upload; either order must end without the
	// directory, so let the upload go once deletion has had its chance.
	select {
	case <-deleted:
	case <-time.After(2 * time.Second):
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

// waitForDataLockWaiter gives the upload time to pass authorization and block
// on the quota lock the test holds. sync.Mutex exposes no waiter count; an
// upload that has not got there yet meets the tombstone at authorization
// instead, which this test does not cover, so the negative control (the test
// failing without the fence) is what shows the queued path was exercised.
func waitForDataLockWaiter(t *testing.T, srv *Server, slug string) {
	t.Helper()
	if srv.dataLockFor(slug).TryLock() {
		t.Fatal("the test must hold the data lock")
	}
	time.Sleep(200 * time.Millisecond)
}
