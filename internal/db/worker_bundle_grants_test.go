package db_test

import (
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/dbtest"
)

// A grant covers one worker and one bundle until it expires, can be extended,
// and is removed once it is over.
func TestWorkerBundleGrants(t *testing.T) {
	store := dbtest.New(t)
	allowed := func(node, digest string, want bool) {
		t.Helper()
		got, err := store.WorkerMayFetchBundle(node, digest)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("worker %s may fetch %s = %v, want %v", node, digest, got, want)
		}
	}
	grant := func(node, digest string) {
		t.Helper()
		if err := store.GrantWorkerBundle(node, digest, time.Minute); err != nil {
			t.Fatal(err)
		}
	}

	allowed("node-a", "sha256:1", false)
	grant("node-a", "sha256:1")
	allowed("node-a", "sha256:1", true)
	allowed("node-b", "sha256:1", false)
	allowed("node-a", "sha256:2", false)

	if _, err := store.DB().Exec(`UPDATE worker_bundle_grants SET expires_at = '2020-01-01 00:00:00'`); err != nil {
		t.Fatal(err)
	}
	allowed("node-a", "sha256:1", false)
	grant("node-a", "sha256:1")
	allowed("node-a", "sha256:1", true)

	if _, err := store.DB().Exec(`UPDATE worker_bundle_grants SET expires_at = '2020-01-01 00:00:00'`); err != nil {
		t.Fatal(err)
	}
	grant("node-b", "sha256:1")
	var rows int
	if err := store.DB().QueryRow(`SELECT COUNT(*) FROM worker_bundle_grants`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Errorf("%d grants stored, want only the live one", rows)
	}

	for _, bad := range []struct {
		node, digest string
		ttl          time.Duration
	}{{"", "sha256:1", time.Minute}, {"node-a", "", time.Minute}, {"node-a", "sha256:1", 0}, {"node-a", "sha256:1", -time.Minute}} {
		if err := store.GrantWorkerBundle(bad.node, bad.digest, bad.ttl); err == nil {
			t.Errorf("grant %+v was accepted", bad)
		}
	}
}
