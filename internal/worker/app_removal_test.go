package worker

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/worker/api"
)

// removalStore is a hub that still owes the worker some removals.
type removalStore struct{ owed []db.WorkerAppRemoval }

func (s *removalStore) ListWorkerAppRemovals(string) ([]db.WorkerAppRemoval, error) {
	return slices.Clone(s.owed), nil
}

func (s *removalStore) CompleteWorkerAppRemoval(_ string, appID int64) error {
	s.owed = slices.DeleteFunc(s.owed, func(r db.WorkerAppRemoval) bool { return r.AppID == appID })
	return nil
}

func (*removalStore) GrantWorkerBundle(string, string, time.Duration) error { return nil }

// An app that ran before the worker recorded owners was deleted while the
// worker was away. The next app with its name, and one that mounts the data of
// that name, wait until its files are gone.
func TestStartFirstRemovesTheFilesOfADeletedApp(t *testing.T) {
	for name, params := range map[string]process.StartParams{
		"same name":    {Slug: "app", AppID: 5, ContentDigest: "sha256:d"},
		"shared mount": {Slug: "consumer", AppID: 9, ContentDigest: "sha256:d", SharedMounts: []process.SharedMount{{SourceSlug: "app", SourceAppID: 5}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAppDataFixture(t)
			dir := filepath.Join(f.root, "app-data", "app")
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			f.write(dir, "of-app-4.csv")
			store := &removalStore{owed: []db.WorkerAppRemoval{{NodeID: "node-a", AppID: 4, Slug: "app"}, {NodeID: "node-a", AppID: 3, Slug: "other"}}}
			var before []string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					f.router.ServeHTTP(w, r)
					return
				}
				if has(dir, "of-app-4.csv") {
					before = append(before, r.URL.Path)
				}
				w.WriteHeader(http.StatusTeapot)
			}))
			defer ts.Close()
			lookup := newStubLookup(db.Worker{NodeID: "node-a", Tier: "remote", Status: "up", AdvertiseAddr: "192.0.2.1:9443"})
			rt := NewRemoteRuntime(lookup, "remote", &stubDialer{client: ts.Client(), base: ts.URL}, store)
			_, _ = rt.Start(context.Background(), params, io.Discard)
			_, _ = rt.RunOnce(context.Background(), params, io.Discard)
			if len(before) != 0 {
				t.Errorf("asked to run %v while the deleted app's file was still there", before)
			}
			if has(dir, "of-app-4.csv") {
				t.Error("the deleted app's file is still there")
			}
			if len(store.owed) != 1 || store.owed[0].Slug != "other" {
				t.Errorf("still owed = %v, want only the app with another name", store.owed)
			}
		})
	}
}

// newHub returns a hub's runtime for the tier the fixture's worker is on.
func (f *appDataFixture) newHub(store HubStore) process.Runtime {
	f.t.Helper()
	ts := httptest.NewServer(f.router)
	f.t.Cleanup(ts.Close)
	lookup := newStubLookup(db.Worker{NodeID: "node-a", Tier: "remote", Status: "up", AdvertiseAddr: "192.0.2.1:9443"})
	return NewRemoteRuntime(lookup, "remote", &stubDialer{client: ts.Client(), base: ts.URL}, store)
}

// startAndRunOnce are the two ways the hub has a worker run an app. A started
// replica is let go at the end of the test.
func startAndRunOnce(t *testing.T, rt process.Runtime) map[string]func(process.StartParams) error {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return map[string]func(process.StartParams) error{
		"start":    func(p process.StartParams) error { _, err := rt.Start(ctx, p, io.Discard); return err },
		"run once": func(p process.StartParams) error { _, err := rt.RunOnce(ctx, p, io.Discard); return err },
	}
}

// consumerParams is a start of an app that mounts the data of the app that has
// the slug "source", with id sourceID.
func consumerParams(sourceID int64) process.StartParams {
	return process.StartParams{Slug: "consumer", AppID: 9, ContentDigest: "sha256:d", SharedMounts: []process.SharedMount{{SourceSlug: "source", SourceAppID: sourceID}}}
}

// The source was deleted and created again while the worker was away. The first
// app to start there mounts the data of the new source, which has not started
// yet: it sees none of the old one's files.
func TestSharedMountOfARecreatedSourceStartsWithoutTheOldFiles(t *testing.T) {
	for _, how := range []string{"start", "run once"} {
		t.Run(how, func(t *testing.T) {
			f := newAppDataFixture(t)
			f.write(f.run(api.ReplicaStartRequest{Slug: "source", AppID: 1}).AppDataPath, "old.csv")
			store := &removalStore{owed: []db.WorkerAppRemoval{{NodeID: "node-a", AppID: 1, Slug: "source"}}}
			if err := startAndRunOnce(t, f.newHub(store))[how](consumerParams(2)); err != nil {
				t.Fatalf("%s: %v", how, err)
			}
			mounts := f.rt.startParams.SharedMounts
			if len(mounts) != 1 || mounts[0].SourceSlug != "source" {
				t.Fatalf("shared mounts = %+v, want the source", mounts)
			}
			if has(mounts[0].HostPath, "old.csv") {
				t.Error("the consumer sees the file of the deleted source")
			}
			if len(store.owed) != 0 {
				t.Errorf("still owed = %v", store.owed)
			}
		})
	}
}

// The error the hub gets says why the worker refused a mount and what to do,
// because it is what a deploy or a job's log shows.
func TestRefusedSharedMountReachesTheHubWithItsReason(t *testing.T) {
	for _, how := range []string{"start", "run once"} {
		t.Run(how, func(t *testing.T) {
			f := newAppDataFixture(t)
			f.run(api.ReplicaStartRequest{Slug: "source", AppID: 1})
			err := startAndRunOnce(t, f.newHub(&removalStore{}))[how](consumerParams(2))
			if err == nil || !strings.Contains(err.Error(), "node-a") || !strings.Contains(err.Error(), `start "source" on it`) {
				t.Errorf("%s = %v, want the worker, and the source to start on it", how, err)
			}
		})
	}
}

// A worker that does not know the request keeps the files, so the app does not
// start on it.
func TestStartIsRefusedOnAWorkerThatCannotRemoveFiles(t *testing.T) {
	var started bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started = started || r.Method == http.MethodPost
		http.NotFound(w, r)
	}))
	defer ts.Close()
	store := &removalStore{owed: []db.WorkerAppRemoval{{NodeID: "node-a", AppID: 4, Slug: "app"}}}
	lookup := newStubLookup(db.Worker{NodeID: "node-a", Tier: "remote", Status: "up", AdvertiseAddr: "192.0.2.1:9443"})
	rt := NewRemoteRuntime(lookup, "remote", &stubDialer{client: ts.Client(), base: ts.URL}, store)
	_, err := rt.Start(context.Background(), process.StartParams{Slug: "app", AppID: 5, ContentDigest: "sha256:d"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "too old") {
		t.Errorf("start = %v, want it refused with the reason", err)
	}
	if started || len(store.owed) != 1 {
		t.Errorf("started = %v, still owed = %v", started, store.owed)
	}
}
