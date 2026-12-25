package api_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/storage"
)

// newDataTestServer wires a Server with a custom appsDir, appDataDir, and
// quota so data-push tests can control all three config knobs independently.
func newDataTestServer(t *testing.T, appsDir, appDataDir string, quotaMB int) (*api.Server, *db.Store) {
	t.Helper()
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth: config.AuthConfig{Secret: "test-secret"},
		Storage: config.StorageConfig{
			AppsDir:    appsDir,
			AppDataDir: appDataDir,
			AppQuotaMB: quotaMB,
		},
	}
	mgr := process.NewManager(appsDir, process.NewNativeRuntime())
	prx := proxy.New()
	srv := api.NewStandalone(cfg, store, mgr, prx)
	return srv, store
}

// seedOwnerAndApp creates a user and an app owned by that user. It returns the
// user and a JWT token that can be used in requests.
func seedOwnerAndApp(t *testing.T, store *db.Store, username, slug string) (*db.User, string) {
	t.Helper()
	hash, _ := testHashPassword("pass")
	if err := store.CreateUser(db.CreateUserParams{Username: username, PasswordHash: hash, Role: "developer"}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	u, err := store.GetUserByUsername(username)
	if err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: u.ID}); err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	token, err := auth.IssueJWT(u.ID, u.Username, u.Role, "test-secret")
	if err != nil {
		t.Fatalf("IssueJWT: %v", err)
	}
	return u, token
}

// dataPutReq builds a PUT /api/apps/{slug}/data/{rel} request with the given body.
func dataPutReq(t *testing.T, slug, rel string, body []byte, token string) *http.Request {
	t.Helper()
	path := "/api/apps/" + slug + "/data/" + rel
	req := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.ContentLength = int64(len(body))
	return req
}

// TestDataPut_HappyPath verifies that an owner can push a file, the response
// JSON is correct, and the file lands on disk with the expected content.
func TestDataPut_HappyPath(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	content := []byte("hello world")
	req := dataPutReq(t, "demo", "seed.txt", content, token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp struct {
		Path      string `json:"path"`
		Size      int64  `json:"size"`
		SHA256    string `json:"sha256"`
		Restarted bool   `json:"restarted"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Path != "seed.txt" {
		t.Errorf("path = %q, want %q", resp.Path, "seed.txt")
	}
	if resp.Size != int64(len(content)) {
		t.Errorf("size = %d, want %d", resp.Size, len(content))
	}
	if resp.SHA256 == "" {
		t.Error("sha256 should not be empty")
	}
	if resp.Restarted {
		t.Error("restarted should be false (app is stopped)")
	}

	// Verify file is on disk.
	dest := filepath.Join(dataDir, "demo", "seed.txt")
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read file on disk: %v", err)
	}
	if string(got) != string(content) {
		t.Errorf("disk content = %q, want %q", got, content)
	}
}

// TestDataPut_MissingContentLength verifies that chunked requests (no known
// Content-Length) are rejected with 411 Length Required.
func TestDataPut_MissingContentLength(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	req := httptest.NewRequest(http.MethodPut, "/api/apps/demo/data/file.txt",
		strings.NewReader("some content"))
	req.Header.Set("Authorization", "Bearer "+token)
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}

	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusLengthRequired {
		t.Fatalf("expected 411, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestDataPut_PathTraversal verifies that a path containing ".." is rejected
// with 400 Bad Request.
func TestDataPut_PathTraversal(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	// Use URL-encoded traversal attempt.
	req := httptest.NewRequest(http.MethodPut,
		"/api/apps/demo/data/..%2Fetc%2Fpasswd",
		strings.NewReader("bad"))
	req.Header.Set("Authorization", "Bearer "+token)
	req.ContentLength = 3

	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestDataPut_ReservedPrefix verifies that paths starting with ".shinyhub-"
// are rejected with 400 Bad Request.
func TestDataPut_ReservedPrefix(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	req := httptest.NewRequest(http.MethodPut,
		"/api/apps/demo/data/.shinyhub-evil",
		strings.NewReader("bad"))
	req.Header.Set("Authorization", "Bearer "+token)
	req.ContentLength = 3

	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestDataPut_QuotaOverwriteAware exercises the overwrite-aware quota logic:
//   - a.bin (900 KiB) → 200 OK
//   - b.bin (200 KiB) → 413 (would exceed 1 MiB cap)
//   - overwrite a.bin with 50 KiB → 200 OK (replaces existing, stays under cap)
func TestDataPut_QuotaOverwriteAware(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 1) // 1 MiB cap

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	send := func(t *testing.T, rel string, sizeBytes int) int {
		t.Helper()
		body := bytes.Repeat([]byte("x"), sizeBytes)
		req := dataPutReq(t, "demo", rel, body, token)
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, req)
		return rr.Code
	}

	const KiB = 1024

	// First write: 900 KiB → should succeed.
	if code := send(t, "a.bin", 900*KiB); code != http.StatusOK {
		t.Fatalf("a.bin (900 KiB): expected 200, got %d", code)
	}

	// Second write: 200 KiB → 900+200=1100 KiB > 1024 KiB quota → should fail.
	if code := send(t, "b.bin", 200*KiB); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("b.bin (200 KiB): expected 413, got %d", code)
	}

	// Overwrite a.bin with 50 KiB → (900-900)+50=50 KiB → should succeed.
	if code := send(t, "a.bin", 50*KiB); code != http.StatusOK {
		t.Fatalf("overwrite a.bin (50 KiB): expected 200, got %d", code)
	}
}

// The packages an app's builds cached give way to an upload that needs their
// room, but not to one that would be refused anyway.
func TestDataPut_BuildCacheGivesWay(t *testing.T) {
	appsDir, dataDir := t.TempDir(), t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 1) // 1 MiB cap
	_, token := seedOwnerAndApp(t, store, "owner", "demo")
	cached := filepath.Join(appsDir, "demo", storage.BuildCacheDirName, "uv", "pkg.so")
	if err := os.MkdirAll(filepath.Dir(cached), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, make([]byte, 900<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	send := func(rel string, size int) int {
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, dataPutReq(t, "demo", rel, make([]byte, size), token))
		return rr.Code
	}

	if code := send("huge.bin", 2<<20); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("2 MiB into a 1 MiB quota: got %d, want 413", code)
	}
	if _, err := os.Stat(cached); err != nil {
		t.Fatalf("build cache dropped for an upload that could not fit: %v", err)
	}
	if code := send("a.bin", 900<<10); code != http.StatusOK {
		t.Fatalf("an upload that fits without the build cache: got %d, want 200", code)
	}
	if _, err := os.Stat(cached); !os.IsNotExist(err) {
		t.Fatalf("build cache still there: %v", err)
	}
	if code := send("b.bin", 900<<10); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over quota with nothing left to drop: got %d, want 413", code)
	}
}

// A build that is using the cache keeps it from being dropped. That must not
// refuse an upload that fits without the cache either.
func TestDataPut_BuildCacheInUseIsNotCounted(t *testing.T) {
	appsDir, dataDir := t.TempDir(), t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 1) // 1 MiB cap
	_, token := seedOwnerAndApp(t, store, "owner", "demo")
	cached := filepath.Join(appsDir, "demo", storage.BuildCacheDirName, "uv", "pkg.so")
	if err := os.MkdirAll(filepath.Dir(cached), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, make([]byte, 900<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	// What a build step holds while it runs.
	lock, err := os.Create(filepath.Join(appsDir, "demo", storage.BuildCacheDirName, ".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	send := func(rel string, size int) int {
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, dataPutReq(t, "demo", rel, make([]byte, size), token))
		return rr.Code
	}

	if code := send("a.bin", 900<<10); code != http.StatusOK {
		t.Fatalf("an upload that fits without the build cache: got %d, want 200", code)
	}
	if _, err := os.Stat(cached); err != nil {
		t.Fatalf("build cache dropped from under a build: %v", err)
	}
	if code := send("b.bin", 900<<10); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over quota without the build cache: got %d, want 413", code)
	}
}

func TestDataPut_RejectsOverflowingContentLength(t *testing.T) {
	appsDir, dataDir := t.TempDir(), t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 1)
	_, token := seedOwnerAndApp(t, store, "owner", "demo")
	appDataDir := filepath.Join(dataDir, "demo")
	if err := os.MkdirAll(appDataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDataDir, "existing.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := dataPutReq(t, "demo", "incoming.txt", []byte("body must not be stored"), token)
	req.ContentLength = math.MaxInt64
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("huge declared upload must be rejected before writing, got %d: %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(filepath.Join(appDataDir, "incoming.txt")); !os.IsNotExist(err) {
		t.Fatalf("rejected upload reached storage: %v", err)
	}
}

// TestDataPut_QuotaConcurrentWritesDoNotExceed exercises the per-slug quota
// race: without serialization, N concurrent uploads each read used_bytes
// before any of them have written, every one passes its quota check, and the
// final on-disk usage blows past the cap. With the per-slug data lock the
// reads and writes are serialized so at least one upload is rejected with
// 413 and the on-disk total stays within the quota.
func TestDataPut_QuotaConcurrentWritesDoNotExceed(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 1) // 1 MiB cap

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	const KiB = 1024
	const concurrency = 8
	const writeSize = 200 * KiB // 8 * 200 KiB = 1600 KiB > 1 MiB cap

	var wg sync.WaitGroup
	codes := make([]int, concurrency)
	body := bytes.Repeat([]byte("x"), writeSize)
	for i := 0; i < concurrency; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := dataPutReq(t, "demo", fmt.Sprintf("a%d.bin", i), body, token)
			rr := httptest.NewRecorder()
			srv.Router().ServeHTTP(rr, req)
			codes[i] = rr.Code
		}()
	}
	wg.Wait()

	// At least one upload must have been rejected — 8 * 200 KiB = 1600 KiB
	// exceeds the 1 MiB cap, so the quota gate must reject some writes.
	rejected := 0
	for _, c := range codes {
		if c == http.StatusRequestEntityTooLarge {
			rejected++
		}
	}
	if rejected == 0 {
		t.Fatalf("expected at least one 413 with %d concurrent writes summing %d KiB > 1 MiB; got codes=%v",
			concurrency, concurrency*writeSize/KiB, codes)
	}

	// Final on-disk usage must respect the 1 MiB cap.
	used, err := deploy.DirSize(filepath.Join(dataDir, "demo"))
	if err != nil {
		t.Fatalf("measure dataDir: %v", err)
	}
	const quotaBytes = 1 << 20
	if used > quotaBytes {
		t.Fatalf("on-disk usage %d bytes exceeds quota %d bytes; codes=%v",
			used, quotaBytes, codes)
	}
}

// TestDataPut_StrangerRejected verifies that a non-owner non-member receives
// 404 (requireManageApp calls requireViewApp which returns 404 for strangers,
// to avoid leaking slug existence).
func TestDataPut_StrangerRejected(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	// Create the app owned by "owner".
	seedOwnerAndApp(t, store, "owner", "demo")

	// Create a separate user "stranger" with no access.
	hash, _ := testHashPassword("pass")
	_ = store.CreateUser(db.CreateUserParams{Username: "stranger", PasswordHash: hash, Role: "developer"})
	stranger, _ := store.GetUserByUsername("stranger")
	strangerToken, _ := auth.IssueJWT(stranger.ID, stranger.Username, stranger.Role, "test-secret")

	req := dataPutReq(t, "demo", "file.txt", []byte("data"), strangerToken)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	// requireManageApp → requireViewApp returns 404 for strangers on
	// non-public/non-shared apps, to avoid leaking slug existence.
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestDataPut_AuditRecorded verifies that a successful push produces exactly
// one "data.push" audit event whose Detail JSON contains the expected path.
func TestDataPut_AuditRecorded(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	content := []byte("hello world")
	req := dataPutReq(t, "demo", "seed.txt", content, token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	events, err := store.ListAuditEvents("", 10, 0)
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}

	var found []db.AuditEvent
	for _, e := range events {
		if e.Action == db.AuditDataPush {
			found = append(found, e)
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected 1 data.push audit event, got %d", len(found))
	}

	var detail struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(found[0].Detail), &detail); err != nil {
		t.Fatalf("parse audit detail JSON: %v", err)
	}
	if detail.Path != "seed.txt" {
		t.Errorf("audit detail path = %q, want %q", detail.Path, "seed.txt")
	}
}

// An empty file has a known length and is stored like any other, also when it
// replaces a file and when the app has a quota.
func TestDataPut_ZeroContentLength(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 1)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")
	if err := os.MkdirAll(filepath.Join(dataDir, "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "demo", "old.txt"), []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"new.txt", "old.txt"} {
		req := httptest.NewRequest(http.MethodPut, "/api/apps/demo/data/"+name, http.NoBody)
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		srv.Router().ServeHTTP(rr, req)

		var stored struct {
			Path   string `json:"path"`
			Size   *int64 `json:"size"`
			SHA256 string `json:"sha256"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &stored); rr.Code != http.StatusOK || err != nil {
			t.Fatalf("PUT %s: %d %s (%v)", name, rr.Code, rr.Body.String(), err)
		}
		const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		if stored.Path != name || stored.Size == nil || *stored.Size != 0 || stored.SHA256 != emptySHA256 {
			t.Errorf("PUT %s answered %s", name, rr.Body.String())
		}
		if got, err := os.ReadFile(filepath.Join(dataDir, "demo", name)); err != nil || len(got) != 0 {
			t.Errorf("%s = %q, %v; want an empty file", name, got, err)
		}
	}

	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, dataListReq(t, "demo", token))
	for _, name := range []string{"new.txt", "old.txt"} {
		if !strings.Contains(rr.Body.String(), `"path":"`+name+`","size":0`) {
			t.Errorf("listing lacks the empty %s: %s", name, rr.Body.String())
		}
	}
}

// dataListReq builds a GET /api/apps/{slug}/data request.
func dataListReq(t *testing.T, slug, token string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/apps/"+slug+"/data", http.NoBody)
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

// seedVisitor creates an unprivileged user with no app memberships and returns
// a valid JWT for that user.
func seedVisitor(t *testing.T, store *db.Store, username string) (*db.User, string) {
	t.Helper()
	hash, _ := testHashPassword("pass")
	if err := store.CreateUser(db.CreateUserParams{Username: username, PasswordHash: hash, Role: "developer"}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	u, err := store.GetUserByUsername(username)
	if err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}
	token, err := auth.IssueJWT(u.ID, u.Username, u.Role, "test-secret")
	if err != nil {
		t.Fatalf("IssueJWT: %v", err)
	}
	return u, token
}

// TestDataList_OwnerSeesEnvelope verifies that the app owner gets a 200 with a
// populated files list, correct quota_mb, and used_bytes >= the seeded content.
func TestDataList_OwnerSeesEnvelope(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 5) // 5 MiB quota

	owner, token := seedOwnerAndApp(t, store, "owner", "demo")
	_ = owner

	// Pre-seed two files in the app data dir.
	appDataDir := filepath.Join(dataDir, "demo")
	if err := os.MkdirAll(appDataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDataDir, "a.txt"), []byte("hello"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDataDir, "b.txt"), []byte("world"), 0o640); err != nil {
		t.Fatal(err)
	}

	req := dataListReq(t, "demo", token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp struct {
		Files     []any `json:"items"`
		QuotaMB   int   `json:"quota_mb"`
		UsedBytes int64 `json:"used_bytes"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Files) != 2 {
		t.Errorf("expected 2 files, got %d", len(resp.Files))
	}
	if resp.QuotaMB != 5 {
		t.Errorf("quota_mb = %d, want 5", resp.QuotaMB)
	}
	if resp.UsedBytes < 5 {
		t.Errorf("used_bytes = %d, want >= 5", resp.UsedBytes)
	}
}

// TestDataList_PublicVisitorRejected verifies that a user with no membership is
// rejected with 404 even when the app is public, because requireExplicitAppAccess
// is stricter than requireViewApp.
func TestDataList_PublicVisitorRejected(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	seedOwnerAndApp(t, store, "owner", "demo")
	// Make the app public.
	if err := store.SetAppAccess("demo", "public"); err != nil {
		t.Fatalf("SetAppAccess: %v", err)
	}

	_, visitorToken := seedVisitor(t, store, "visitor")

	req := dataListReq(t, "demo", visitorToken)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestDataList_ExplicitViewerAllowed verifies that a user with an explicit
// app_members row (viewer role) receives 200 from the list endpoint.
func TestDataList_ExplicitViewerAllowed(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	seedOwnerAndApp(t, store, "owner", "demo")

	viewer, viewerToken := seedVisitor(t, store, "viewer")

	// Grant the viewer explicit access.
	if err := store.GrantAppAccess("demo", viewer.ID); err != nil {
		t.Fatalf("GrantAppAccess: %v", err)
	}

	req := dataListReq(t, "demo", viewerToken)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestDataList_MissingDataDir verifies that when the per-app data dir does not
// yet exist the handler responds 200 with an empty (non-null) files array.
func TestDataList_MissingDataDir(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	// Deliberately do NOT create <dataDir>/demo — directory is absent.

	req := dataListReq(t, "demo", token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp struct {
		Files json.RawMessage `json:"items"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	// items must be [] not null
	if string(resp.Files) == "null" {
		t.Error("items must be an empty array [], got null")
	}
}

// TestDataList_TooManyFiles verifies that a data dir with more than
// dataListMaxEntries files results in a 422 Unprocessable Entity response.
func TestDataList_TooManyFiles(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	// Seed dataListMaxEntries+1 files.
	appDataDir := filepath.Join(dataDir, "demo")
	if err := os.MkdirAll(appDataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= 10000; i++ { // 10001 files > dataListMaxEntries (10000)
		name := filepath.Join(appDataDir, fmt.Sprintf("f%05d.txt", i))
		if err := os.WriteFile(name, []byte("x"), 0o640); err != nil {
			t.Fatalf("WriteFile %s: %v", name, err)
		}
	}

	req := dataListReq(t, "demo", token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rr.Code, rr.Body.String())
	}
}

// dataDeleteReq builds a DELETE /api/apps/{slug}/data/{rel} request.
func dataDeleteReq(t *testing.T, slug, rel string, token string) *http.Request {
	t.Helper()
	path := "/api/apps/" + slug + "/data/" + rel
	req := httptest.NewRequest(http.MethodDelete, path, http.NoBody)
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

// TestDataDelete_HappyPath verifies that a pre-seeded file is removed and the
// handler responds 204 No Content.
func TestDataDelete_HappyPath(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	// Pre-seed the file on disk.
	appDataDir := filepath.Join(dataDir, "demo")
	if err := os.MkdirAll(appDataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(appDataDir, "x.txt")
	if err := os.WriteFile(dest, []byte("content"), 0o640); err != nil {
		t.Fatal(err)
	}

	req := dataDeleteReq(t, "demo", "x.txt", token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rr.Code, rr.Body.String())
	}

	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Error("expected file to be gone after DELETE, but it still exists")
	}
}

// TestDataDelete_NotFound verifies that deleting a non-existent file returns 404.
func TestDataDelete_NotFound(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	req := dataDeleteReq(t, "demo", "does-not-exist.txt", token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestDataDelete_RefusesDirectory verifies that attempting to delete a directory
// returns 400 Bad Request.
func TestDataDelete_RefusesDirectory(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	// Pre-create a subdirectory.
	subDir := filepath.Join(dataDir, "demo", "sub")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatal(err)
	}

	req := dataDeleteReq(t, "demo", "sub", token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestDataDelete_RefusesReservedPrefix verifies that paths beginning with the
// reserved ".shinyhub-" prefix are rejected with 400 Bad Request.
func TestDataDelete_RefusesReservedPrefix(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	req := dataDeleteReq(t, "demo", ".shinyhub-upload-tmp/x", token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestDataDelete_AuditRecorded verifies that a successful DELETE produces
// exactly one "data.delete" audit event whose Detail JSON contains the
// expected path.
func TestDataDelete_AuditRecorded(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	// Pre-seed the file.
	appDataDir := filepath.Join(dataDir, "demo")
	if err := os.MkdirAll(appDataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDataDir, "tracked.txt"), []byte("data"), 0o640); err != nil {
		t.Fatal(err)
	}

	req := dataDeleteReq(t, "demo", "tracked.txt", token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rr.Code, rr.Body.String())
	}

	events, err := store.ListAuditEvents("", 10, 0)
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}

	var found []db.AuditEvent
	for _, e := range events {
		if e.Action == db.AuditDataDelete {
			found = append(found, e)
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected 1 data.delete audit event, got %d", len(found))
	}

	var detail struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(found[0].Detail), &detail); err != nil {
		t.Fatalf("parse audit detail JSON: %v", err)
	}
	if detail.Path != "tracked.txt" {
		t.Errorf("audit detail path = %q, want %q", detail.Path, "tracked.txt")
	}
}

// seedRunningApp marks an existing app as running and inserts a deployment row
// so maybeRestartForChange can find a bundle directory to re-launch.
// It returns the fake PID used for the running status.
func seedRunningApp(t *testing.T, store *db.Store, slug, bundleDir string) int {
	t.Helper()
	app, err := store.GetAppBySlug(slug)
	if err != nil {
		t.Fatalf("GetAppBySlug(%q): %v", slug, err)
	}
	_, err = store.CreateDeployment(db.CreateDeploymentParams{
		AppID:     app.ID,
		Version:   "v1",
		BundleDir: bundleDir,
	})
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	fakePID := 42
	fakePort := 20001
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{
		Slug:   slug,
		Status: "running",
	}); err != nil {
		t.Fatalf("UpdateAppStatus: %v", err)
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID:  app.ID,
		Index:  0,
		PID:    &fakePID,
		Port:   &fakePort,
		Status: "running",
	}); err != nil {
		t.Fatalf("UpsertReplica: %v", err)
	}
	return fakePID
}

// TestDataPut_RestartTrue_RestartsRunningApp verifies that PUT with ?restart=true
// calls the deploy hook and the response reports restarted=true with the new
// PID/port reflected in the database.
func TestDataPut_RestartTrue_RestartsRunningApp(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")
	bundleDir := t.TempDir()
	seedRunningApp(t, store, "demo", bundleDir)

	called := make(chan struct{}, 1)
	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		called <- struct{}{}
		return &deploy.PoolResult{Replicas: []deploy.Result{{Index: 0, PID: 1234, Port: 9999}}}, nil
	})

	req := dataPutReq(t, "demo", "seed.txt", []byte("hi"), token)
	req.URL.RawQuery = "restart=true"
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp struct {
		Restarted    bool   `json:"restarted"`
		RestartError string `json:"restart_error"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Restarted {
		t.Errorf("expected restarted=true, got false (restart_error=%q)", resp.RestartError)
	}

	// The deploy stub must have been called.
	select {
	case <-called:
		// good
	default:
		t.Error("deploy hook was not called")
	}

	// DB must reflect the new PID and port.
	app, err := store.GetAppBySlug("demo")
	if err != nil {
		t.Fatalf("GetAppBySlug: %v", err)
	}
	if app.Status != "running" {
		t.Errorf("app.Status = %q, want %q", app.Status, "running")
	}
	reps, err := store.ListReplicas(app.ID)
	if err != nil {
		t.Fatalf("ListReplicas: %v", err)
	}
	if len(reps) == 0 {
		t.Fatal("expected at least one replica row")
	}
	if reps[0].PID == nil || *reps[0].PID != 1234 {
		t.Errorf("replica PID = %v, want 1234", reps[0].PID)
	}
	if reps[0].Port == nil || *reps[0].Port != 9999 {
		t.Errorf("replica Port = %v, want 9999", reps[0].Port)
	}
}

// TestDataPut_RestartFailure_SurfacedInResponse verifies that when the deploy
// hook fails the response still returns 200 with restarted=false and a
// non-empty restart_error, and the app's DB status is reset to "stopped".
func TestDataPut_RestartFailure_SurfacedInResponse(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 0)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")
	bundleDir := t.TempDir()
	seedRunningApp(t, store, "demo", bundleDir)

	srv.SetDeployRunForTest(func(p deploy.Params) (*deploy.PoolResult, error) {
		return nil, errors.New("boom")
	})

	req := dataPutReq(t, "demo", "seed.txt", []byte("hi"), token)
	req.URL.RawQuery = "restart=true"
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp struct {
		Restarted    bool   `json:"restarted"`
		RestartError string `json:"restart_error"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Restarted {
		t.Error("expected restarted=false, got true")
	}
	if resp.RestartError != "boom" {
		t.Errorf("restart_error = %q, want %q", resp.RestartError, "boom")
	}

	// DB status must be "stopped" after the failed re-launch.
	app, err := store.GetAppBySlug("demo")
	if err != nil {
		t.Fatalf("GetAppBySlug: %v", err)
	}
	if app.Status != "stopped" {
		t.Errorf("app.Status = %q, want %q", app.Status, "stopped")
	}
}

// TestDataList_DataBytesExcludesTheBundle pins the distinction the listing
// exists to make. used_bytes is the quota denominator, so it has to count the
// bundle, its retained versions, and the restored dependency library; a
// listing of pushed files reporting only that number tells an author who
// pushed one 5-byte CSV that their data directory holds megabytes. data_bytes
// is the per-app data dir alone, and the two must not collapse into each other.
func TestDataList_DataBytesExcludesTheBundle(t *testing.T) {
	appsDir := t.TempDir()
	dataDir := t.TempDir()
	srv, store := newDataTestServer(t, appsDir, dataDir, 500)

	_, token := seedOwnerAndApp(t, store, "owner", "demo")

	// One small pushed file.
	appDataDir := filepath.Join(dataDir, "demo")
	if err := os.MkdirAll(appDataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDataDir, "a.csv"), []byte("hello"), 0o640); err != nil {
		t.Fatal(err)
	}

	// A bundle an order of magnitude larger, standing in for a restored
	// library. Its size has to dominate the pushed file so a swapped field is
	// unambiguous rather than a rounding argument.
	bundleDir := filepath.Join(appsDir, "demo", "versions", "1", "renv", "library")
	if err := os.MkdirAll(bundleDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "pkg.so"), make([]byte, 40000), 0o640); err != nil {
		t.Fatal(err)
	}

	req := dataListReq(t, "demo", token)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp struct {
		UsedBytes int64 `json:"used_bytes"`
		DataBytes int64 `json:"data_bytes"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	// Two bounds, not one: an exact 5 rules out the bundle leaking in, and the
	// non-zero floor rules out a field that is simply always absent or zero.
	if resp.DataBytes != 5 {
		t.Errorf("data_bytes = %d, want exactly 5 (the pushed file, nothing else)", resp.DataBytes)
	}
	// used_bytes keeps its meaning: it is what the quota is checked against, so
	// it must still carry the bundle.
	if resp.UsedBytes < 40000 {
		t.Errorf("used_bytes = %d, want >= 40000; the quota denominator must still count the bundle", resp.UsedBytes)
	}
	if resp.UsedBytes <= resp.DataBytes {
		t.Errorf("used_bytes = %d and data_bytes = %d; with a bundle on disk the two must not be equal", resp.UsedBytes, resp.DataBytes)
	}
}

// readHook runs onRead before the first byte of an upload is read.
type readHook struct {
	io.Reader
	onRead func()
}

func (h *readHook) Read(b []byte) (int, error) {
	if h.onRead != nil {
		h.onRead()
		h.onRead = nil
	}
	return h.Reader.Read(b)
}

// An app that starts while a file is being uploaded runs without that file, so
// the requested restart must look at the app after the upload.
func TestDataPut_RestartsAppThatStartedDuringTheUpload(t *testing.T) {
	srv, store := newDataTestServer(t, t.TempDir(), t.TempDir(), 0)
	_, token := seedOwnerAndApp(t, store, "owner", "demo")
	srv.SetDeployRunForTest(func(deploy.Params) (*deploy.PoolResult, error) {
		return &deploy.PoolResult{Replicas: []deploy.Result{{Index: 0, PID: 1234, Port: 9999}}}, nil
	})
	req := dataPutReq(t, "demo", "seed.txt", []byte("hi"), token)
	req.URL.RawQuery = "restart=true"
	req.Body = io.NopCloser(&readHook{Reader: req.Body, onRead: func() {
		seedRunningApp(t, store, "demo", t.TempDir())
	}})
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, req)
	var resp struct {
		Restarted bool `json:"restarted"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil || rr.Code != http.StatusOK || !resp.Restarted {
		t.Fatalf("status %d, restarted %t, decode error %v; want a restart", rr.Code, resp.Restarted, err)
	}
}
