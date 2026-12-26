package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/worker/api"
)

// appDataFixture is a worker with the routes the control plane uses.
type appDataFixture struct {
	t      *testing.T
	root   string
	rt     *fakeRuntime
	srv    *replicaServer
	router http.Handler
}

func newAppDataFixture(t *testing.T) *appDataFixture {
	t.Helper()
	rt, root := &fakeRuntime{}, t.TempDir()
	srv := NewReplicaServer(ReplicaServerConfig{
		Runtime: rt, DataDir: root, NodeID: "node-a", Advertise: "w:8443",
		AllocatePort: func() int { return 49001 },
	})
	r := chi.NewRouter()
	srv.Routes(r)
	return &appDataFixture{t: t, root: root, rt: rt, srv: srv, router: r}
}

// post asks the worker to run a one-shot of the app, the way the control plane
// does.
func (f *appDataFixture) post(req api.ReplicaStartRequest) *httptest.ResponseRecorder {
	f.t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		f.t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/replicas/run-once", bytes.NewReader(body)))
	return rec
}

// run runs a one-shot of the app and returns the parameters its container got.
func (f *appDataFixture) run(req api.ReplicaStartRequest) process.StartParams {
	f.t.Helper()
	if rec := f.post(req); rec.Code != http.StatusOK {
		f.t.Fatalf("start %s (app %d): %d %s", req.Slug, req.AppID, rec.Code, rec.Body)
	}
	return f.rt.startParams
}

func (f *appDataFixture) delete(path string) int {
	f.t.Helper()
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, path, nil))
	return rec.Code
}

func (f *appDataFixture) write(dir, name string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *appDataFixture) trash() []os.DirEntry {
	f.t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.root, "app-data", appDataTrashDir))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return entries
}

func has(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

// An app starts with an empty data directory even when an earlier app had its
// name on this worker, and keeps its files over its own restarts.
func TestAppDataBelongsToOneApp(t *testing.T) {
	f := newAppDataFixture(t)
	first := f.run(api.ReplicaStartRequest{Slug: "app", AppID: 1}).AppDataPath
	f.write(first, "data.csv")
	if again := f.run(api.ReplicaStartRequest{Slug: "app", AppID: 1}).AppDataPath; again != first || !has(again, "data.csv") {
		t.Fatalf("a restart got %q without the app's file, want %q with it", again, first)
	}

	// The tree an app leaves can hold directories nothing can be unlinked from.
	sealed := filepath.Join(first, "sealed")
	if err := os.Mkdir(sealed, 0o755); err != nil {
		t.Fatal(err)
	}
	f.write(sealed, "file")
	for _, dir := range []string{sealed, first} {
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
	}

	second := f.run(api.ReplicaStartRequest{Slug: "app", AppID: 2}).AppDataPath
	if second != first {
		t.Errorf("the new app uses %q, want the same place %q", second, first)
	}
	if has(second, "data.csv") {
		t.Error("the new app sees its predecessor's file")
	}
	f.srv.appData.removals.Wait()
	if left := f.trash(); len(left) != 0 {
		t.Errorf("the predecessor's files are still on disk: %v", left)
	}
	f.write(second, "new.csv")
	if !has(f.run(api.ReplicaStartRequest{Slug: "app", AppID: 2}).AppDataPath, "new.csv") {
		t.Error("the new app lost its file on a restart")
	}
}

// Files written before owners were recorded stay with the app that has them.
func TestAppDataWithoutOwnerIsAdopted(t *testing.T) {
	f := newAppDataFixture(t)
	dir := filepath.Join(f.root, "app-data", "app")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	f.write(dir, "data.csv")
	if got := f.run(api.ReplicaStartRequest{Slug: "app", AppID: 4}).AppDataPath; !has(got, "data.csv") {
		t.Fatal("the app lost the files it had before owners were recorded")
	}
	if has(f.run(api.ReplicaStartRequest{Slug: "app", AppID: 5}).AppDataPath, "data.csv") {
		t.Error("the next app with the name sees the adopted files")
	}
}

// A control plane that sends no app ids gets the directory as it is.
func TestAppDataWithoutAppIDIsUnchecked(t *testing.T) {
	f := newAppDataFixture(t)
	f.write(f.run(api.ReplicaStartRequest{Slug: "app", AppID: 1}).AppDataPath, "data.csv")
	if !has(f.run(api.ReplicaStartRequest{Slug: "app"}).AppDataPath, "data.csv") {
		t.Error("a start without an app id removed files")
	}
	if !has(f.run(api.ReplicaStartRequest{Slug: "app", AppID: 1}).AppDataPath, "data.csv") {
		t.Error("a start without an app id changed the owner")
	}
}

// consumerOf is the start of an app that mounts the data of the app that has the
// slug "source", which the hub knows by sourceID.
func consumerOf(sourceID int64) api.ReplicaStartRequest {
	req := api.ReplicaStartRequest{Slug: "consumer", AppID: 9, SharedMountSlugs: []string{"source"}}
	if sourceID != 0 {
		req.SharedMountAppIDs = map[string]int64{"source": sourceID}
	}
	return req
}

// A consumer mounts the files of the app it was given access to.
func TestSharedMountShowsTheFilesOfTheSourceApp(t *testing.T) {
	f := newAppDataFixture(t)
	f.write(f.run(api.ReplicaStartRequest{Slug: "source", AppID: 1}).AppDataPath, "data.csv")
	for name, id := range map[string]int64{"with the source's id": 1, "without an id": 0} {
		mounts := f.run(consumerOf(id)).SharedMounts
		if len(mounts) != 1 || mounts[0].SourceSlug != "source" {
			t.Fatalf("%s: shared mounts = %+v, want the source", name, mounts)
		}
		if !has(mounts[0].HostPath, "data.csv") {
			t.Errorf("%s: the consumer does not see the source's file", name)
		}
	}
}

// Files of another app that had the source's name are not shown to a consumer.
// They also stay: a consumer that was asked to start before the source was
// replaced, but arrives after the new source started, names the old one, and
// the files are the new one's.
func TestSharedMountOfAnotherAppIsRefused(t *testing.T) {
	for name, wanted := range map[string]int64{"an earlier app's files": 3, "a later app's files": 1} {
		t.Run(name, func(t *testing.T) {
			f := newAppDataFixture(t)
			source := api.ReplicaStartRequest{Slug: "source", AppID: 2}
			dir := f.run(source).AppDataPath
			f.write(dir, "data.csv")
			f.rt.startParams = process.StartParams{}

			rec := f.post(consumerOf(wanted))
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"source"`) {
				t.Errorf("start = %d %q, want 409 with the name of the source", rec.Code, rec.Body)
			}
			if f.rt.startParams.Slug != "" {
				t.Errorf("the consumer ran with %+v", f.rt.startParams.SharedMounts)
			}
			f.srv.appData.removals.Wait()
			if !has(dir, "data.csv") || len(f.trash()) != 0 {
				t.Errorf("a start of the consumer removed the source's file (trash: %v)", f.trash())
			}
			if !has(f.run(source).AppDataPath, "data.csv") {
				t.Error("the source lost its file on a restart")
			}
		})
	}
}

// A consumer can start before its source has. Only a start of the source says
// whose the files are, so the source keeps those it had before owners were
// recorded, whichever id the consumer named.
func TestSharedMountDoesNotRecordAnOwner(t *testing.T) {
	f := newAppDataFixture(t)
	mounts := f.run(consumerOf(1)).SharedMounts
	if len(mounts) != 1 {
		t.Fatalf("shared mounts = %+v, want the source", mounts)
	}
	f.write(mounts[0].HostPath, "data.csv")
	if !has(f.run(api.ReplicaStartRequest{Slug: "source", AppID: 2}).AppDataPath, "data.csv") {
		t.Error("a start of the consumer decided whose the files are")
	}
}

// A worker that stopped after moving the old files away, but before it recorded
// the new owner, neither shows them to the new app nor keeps them.
func TestAppDataSurvivesAnInterruptedChangeOfOwner(t *testing.T) {
	f := newAppDataFixture(t)
	f.write(f.run(api.ReplicaStartRequest{Slug: "app", AppID: 1}).AppDataPath, "data.csv")
	if discarded, err := f.srv.appData.discard("app", 1); err != nil || discarded == "" {
		t.Fatalf("discard = %q, %v", discarded, err)
	}
	restarted := NewReplicaServer(ReplicaServerConfig{Runtime: f.rt, DataDir: f.root})
	dir, err := restarted.appData.claim("app", 2)
	if err != nil {
		t.Fatal(err)
	}
	if has(dir, "data.csv") {
		t.Error("the new app sees its predecessor's file")
	}
	restarted.RemoveDiscardedAppData()
	if left := f.trash(); len(left) != 0 {
		t.Errorf("files of the interrupted change are still on disk: %v", left)
	}
}

// Deleting an app removes its files and nobody else's.
func TestRemoveAppDeletesOnlyItsFiles(t *testing.T) {
	f := newAppDataFixture(t)
	dir := f.run(api.ReplicaStartRequest{Slug: "app", AppID: 2}).AppDataPath
	f.write(dir, "data.csv")
	other := f.run(api.ReplicaStartRequest{Slug: "other", AppID: 3}).AppDataPath
	f.write(other, "data.csv")

	// The deletion of the predecessor arrives after the successor started.
	if code := f.delete("/v1/apps/app/1"); code != http.StatusNoContent || !has(dir, "data.csv") {
		t.Fatalf("deleting an earlier app = %d, files left = %v; want 204 and the files", code, has(dir, "data.csv"))
	}
	if code := f.delete("/v1/apps/app/2"); code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", code)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) || len(f.trash()) != 0 {
		t.Errorf("files of the deleted app are still on disk (%v, %v)", err, f.trash())
	}
	if !has(other, "data.csv") {
		t.Error("deleting an app removed another app's files")
	}
	if code := f.delete("/v1/apps/app/2"); code != http.StatusNoContent {
		t.Errorf("repeated delete = %d, want 204", code)
	}

	unowned := filepath.Join(f.root, "app-data", "old")
	if err := os.MkdirAll(unowned, 0o750); err != nil {
		t.Fatal(err)
	}
	if code := f.delete("/v1/apps/old/8"); code != http.StatusNoContent || has(f.root, "app-data/old") {
		t.Errorf("deleting an app whose files have no recorded owner = %d, still there = %v", code, has(f.root, "app-data/old"))
	}
}

// The hub stops asking once the worker confirms, so the confirmation covers
// what an earlier request moved away and could not delete.
func TestRemoveAppFinishesAnEarlierRemoval(t *testing.T) {
	f := newAppDataFixture(t)
	mine, other := filepath.Join(".trash", "4-1", "app"), filepath.Join(".trash", "41-1", "app")
	for _, dir := range []string{mine, other} {
		dir = filepath.Join(f.root, "app-data", dir)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		f.write(dir, "data.csv")
	}
	if code := f.delete("/v1/apps/app/4"); code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", code)
	}
	if left := f.trash(); len(left) != 1 || left[0].Name() != "41-1" {
		t.Errorf("left in the trash: %v, want only the files of app 41", left)
	}
}

// The worker's own directories are not reachable as an app's.
func TestAppDataRefusesNamesThatAreNoApp(t *testing.T) {
	f := newAppDataFixture(t)
	f.run(api.ReplicaStartRequest{Slug: "app", AppID: 1})
	for _, slug := range []string{"", ".", "..", ".owners", ".trash", "../agent", "a/b"} {
		if dir, err := f.srv.appData.claim(slug, 1); err == nil {
			t.Errorf("claim(%q) = %q, want it refused", slug, dir)
		}
	}
	for _, path := range []string{"/v1/apps/.owners/1", "/v1/apps/app/0", "/v1/apps/app/x"} {
		if code := f.delete(path); code != http.StatusBadRequest {
			t.Errorf("DELETE %s = %d, want 400", path, code)
		}
	}
	if !has(f.root, "app-data/.owners/app") {
		t.Error("the recorded owners are gone")
	}
}

// An owner that cannot be read is not the same as no owner: the start fails and
// nobody gets the files.
func TestAppDataWithUnreadableOwnerRefusesTheStart(t *testing.T) {
	f := newAppDataFixture(t)
	f.write(f.run(api.ReplicaStartRequest{Slug: "app", AppID: 1}).AppDataPath, "data.csv")
	if err := os.WriteFile(f.srv.appData.ownerPath("app"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if dir, err := f.srv.appData.claim("app", 2); err == nil {
		t.Errorf("claim = %q, want an error", dir)
	}
	if err := f.srv.appData.remove("app", 2); err == nil {
		t.Error("remove succeeded without knowing whose files these are")
	}
	if !has(f.root, "app-data/app/data.csv") {
		t.Error("the files are gone")
	}
}

// Replicas of a new app start at the same time. None of them may see an old
// file, and none may lose a file another one has just written.
func TestAppDataConcurrentStartsAgree(t *testing.T) {
	f := newAppDataFixture(t)
	f.write(f.run(api.ReplicaStartRequest{Slug: "app", AppID: 1}).AppDataPath, "old.csv")
	const replicas = 8
	var wg sync.WaitGroup
	for i := range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dir, err := f.srv.appData.claim("app", 2)
			if err != nil {
				t.Error(err)
				return
			}
			if has(dir, "old.csv") {
				t.Error("a replica sees the predecessor's file")
			}
			if err := os.WriteFile(filepath.Join(dir, string(rune('a'+i))), nil, 0o600); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	f.srv.appData.removals.Wait()
	entries, err := os.ReadDir(filepath.Join(f.root, "app-data", "app"))
	if err != nil || len(entries) != replicas {
		t.Errorf("%d files left (%v), want the %d the replicas wrote", len(entries), err, replicas)
	}
}

// The control plane names the app behind every shared source, and leaves a
// source without a known id out rather than sending a zero.
func TestStartRequestNamesSharedSourceApps(t *testing.T) {
	req := toStartRequest(process.StartParams{Slug: "app", AppID: 3, SharedMounts: []process.SharedMount{
		{SourceSlug: "known", SourceAppID: 12}, {SourceSlug: "unknown"},
	}})
	if len(req.SharedMountSlugs) != 2 || len(req.SharedMountAppIDs) != 1 || req.SharedMountAppIDs["known"] != 12 {
		t.Errorf("shared mounts = %v with ids %v", req.SharedMountSlugs, req.SharedMountAppIDs)
	}
}

func TestRemoveAppFilesReachesTheWorker(t *testing.T) {
	f := newAppDataFixture(t)
	f.write(f.run(api.ReplicaStartRequest{Slug: "app", AppID: 6}).AppDataPath, "data.csv")
	ts := httptest.NewServer(f.router)
	defer ts.Close()
	dialer := &stubDialer{client: ts.Client(), base: ts.URL}
	if err := RemoveAppFiles(context.Background(), dialer, db.Worker{NodeID: "node-a"}, "app", 6); err != nil {
		t.Fatal(err)
	}
	if has(f.root, "app-data/app") {
		t.Error("the files are still there")
	}
	if err := RemoveAppFiles(context.Background(), dialer, db.Worker{NodeID: "node-a"}, ".owners", 6); err == nil {
		t.Error("a refusal of the worker is not reported")
	}
}
