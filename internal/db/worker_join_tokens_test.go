package db_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

func joinTokenAdmin(t *testing.T, store *db.Store) int64 {
	t.Helper()
	if err := store.CreateUser(db.CreateUserParams{Username: "root", PasswordHash: "h", Role: "admin"}); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	u, err := store.GetUserByUsername("root")
	if err != nil {
		t.Fatalf("get admin: %v", err)
	}
	return u.ID
}

func addJoinToken(t *testing.T, store *db.Store, admin int64, id, tier string, ttl time.Duration) {
	t.Helper()
	now := time.Now()
	if err := store.CreateWorkerJoinToken(db.WorkerJoinToken{
		ID: id, Tier: tier, Name: "for " + id, CreatedBy: admin, CreatedAt: now, ExpiresAt: now.Add(ttl),
	}, "hash-"+id); err != nil {
		t.Fatalf("create token %s: %v", id, err)
	}
}

func joiningWorker(node, tier, addr string) db.Worker {
	return db.Worker{NodeID: node, Tier: tier, AdvertiseAddr: addr, Status: "joining"}
}

func claim(token, key string) *db.WorkerJoinClaim {
	return &db.WorkerJoinClaim{TokenHash: "hash-" + token, KeyHash: key}
}

func listedJoinToken(t *testing.T, store *db.Store, id string) *db.WorkerJoinToken {
	t.Helper()
	tokens, err := store.ListWorkerJoinTokens()
	if err != nil {
		t.Fatalf("list tokens: %v", err)
	}
	for _, tok := range tokens {
		if tok.ID == id {
			return &tok
		}
	}
	return nil
}

// A refused join leaves both the token and the workers as they were: the worker
// that is up at the address stays up, and the token still admits the worker it
// was made for.
func TestRefusedJoinChangesNothing(t *testing.T) {
	const addr = "192.0.2.10:9443"
	tests := []struct {
		name    string
		ttl     time.Duration
		tier    string
		token   string
		prepare func(t *testing.T, store *db.Store, admin int64)
	}{
		{name: "unknown token", ttl: time.Hour, tier: "remote", token: "other"},
		{name: "other tier", ttl: time.Hour, tier: "trusted", token: "tok"},
		{name: "expired", ttl: -time.Second, tier: "remote", token: "tok"},
		{name: "creator is not an admin any more", ttl: time.Hour, tier: "remote", token: "tok",
			prepare: func(t *testing.T, store *db.Store, admin int64) {
				if _, err := store.DB().Exec(`UPDATE users SET role = 'developer' WHERE username = 'root'`); err != nil {
					t.Fatalf("demote: %v", err)
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := dbtest.New(t)
			admin := joinTokenAdmin(t, store)
			if err := store.UpsertWorker(db.Worker{NodeID: "live", Tier: tt.tier, AdvertiseAddr: addr, Status: "up"}); err != nil {
				t.Fatalf("seed worker: %v", err)
			}
			addJoinToken(t, store, admin, "tok", "remote", tt.ttl)
			if tt.prepare != nil {
				tt.prepare(t, store, admin)
			}
			_, err := store.RegisterWorker(joiningWorker("new", tt.tier, addr), claim(tt.token, "key"))
			if !errors.Is(err, db.ErrWorkerJoinRefused) {
				t.Fatalf("register err = %v, want ErrWorkerJoinRefused", err)
			}
			if _, err := store.GetWorker("new"); !errors.Is(err, db.ErrNotFound) {
				t.Errorf("a refused worker was stored: %v", err)
			}
			live, err := store.GetWorker("live")
			if err != nil || live.Status != "up" {
				t.Errorf("worker at the address = %+v, %v; want it still up", live, err)
			}
			if tok := listedJoinToken(t, store, "tok"); tok == nil || tok.UsedAt != nil || tok.NodeID != "" {
				t.Errorf("token = %+v, want it unused", tok)
			}
		})
	}
}

func TestJoinTokenAdmitsOneWorker(t *testing.T) {
	store := dbtest.New(t)
	addJoinToken(t, store, joinTokenAdmin(t, store), "tok", "remote", time.Hour)

	const workers = 8
	results := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			_, results[i] = store.RegisterWorker(
				joiningWorker(fmt.Sprintf("node-%d", i), "remote", fmt.Sprintf("192.0.2.%d:9443", i+1)),
				claim("tok", fmt.Sprintf("key-%d", i)))
		})
	}
	wg.Wait()
	joined := -1
	for i, err := range results {
		switch {
		case err == nil && joined < 0:
			joined = i
		case err == nil:
			t.Fatalf("workers %d and %d both joined with one token", joined, i)
		case !errors.Is(err, db.ErrWorkerJoinRefused):
			t.Fatalf("worker %d: %v", i, err)
		}
	}
	if joined < 0 {
		t.Fatal("no worker joined")
	}
	all, err := store.ListWorkers()
	if err != nil || len(all) != 1 || all[0].NodeID != fmt.Sprintf("node-%d", joined) {
		t.Fatalf("stored workers = %+v, %v; want only the one that joined", all, err)
	}
	tok := listedJoinToken(t, store, "tok")
	if tok == nil || tok.UsedAt == nil || tok.NodeID != all[0].NodeID {
		t.Fatalf("token = %+v, want it used by %s", tok, all[0].NodeID)
	}
}

// A worker that did not get the answer to its join asks again with the same key.
func TestRepeatedJoinGetsTheSameNode(t *testing.T) {
	store := dbtest.New(t)
	addJoinToken(t, store, joinTokenAdmin(t, store), "tok", "remote", time.Hour)
	first, err := store.RegisterWorker(joiningWorker("node-1", "remote", "192.0.2.1:9443"), claim("tok", "key"))
	if err != nil || first.JoinTokenID != "tok" || first.Repeated {
		t.Fatalf("first join = %+v, %v", first, err)
	}

	again, err := store.RegisterWorker(joiningWorker("node-2", "remote", "192.0.2.2:9443"), claim("tok", "key"))
	if err != nil {
		t.Fatalf("repeated join: %v", err)
	}
	if !again.Repeated || again.JoinTokenID != "tok" || again.Worker.NodeID != "node-1" || again.Worker.AdvertiseAddr != "192.0.2.2:9443" {
		t.Fatalf("repeated join = %+v, want node-1 at its new address", again)
	}

	// Nor does it matter how long the worker needs to ask again: one that stays
	// silent after its join is marked down.
	if err := store.ReapWorker("node-1"); err != nil {
		t.Fatal(err)
	}
	late, err := store.RegisterWorker(joiningWorker("node-3", "remote", "192.0.2.3:9443"), claim("tok", "key"))
	if err != nil || late.Worker.NodeID != "node-1" || late.Worker.AdvertiseAddr != "192.0.2.3:9443" || late.Worker.Status != again.Worker.Status {
		t.Fatalf("repeated join of a worker marked down = %+v, %v; want node-1 at its new address", late.Worker, err)
	}

	// Once the worker runs, a repeat does not touch its row.
	if err := store.TouchWorkerHeartbeat("node-1", "fingerprint", "up"); err != nil {
		t.Fatal(err)
	}
	running, err := store.RegisterWorker(joiningWorker("node-4", "remote", "192.0.2.4:9443"), claim("tok", "key"))
	if err != nil {
		t.Fatalf("repeated join of a running worker: %v", err)
	}
	if w := running.Worker; w.NodeID != "node-1" || w.Status != "up" || w.AdvertiseAddr != "192.0.2.3:9443" || w.Fingerprint != "fingerprint" {
		t.Fatalf("worker after the repeat = %+v, want it unchanged", w)
	}

	if _, err := store.RegisterWorker(joiningWorker("node-5", "trusted", "192.0.2.4:9443"), claim("tok", "key")); !errors.Is(err, db.ErrWorkerJoinRefused) {
		t.Errorf("repeat for another tier: %v, want ErrWorkerJoinRefused", err)
	}
	if err := store.RevokeWorker("node-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RegisterWorker(joiningWorker("node-6", "remote", "192.0.2.6:9443"), claim("tok", "key")); !errors.Is(err, db.ErrWorkerJoinRefused) {
		t.Errorf("repeat of a revoked worker: %v, want ErrWorkerJoinRefused", err)
	}
}

func TestRepeatedJoinEndsWithTheToken(t *testing.T) {
	store := dbtest.New(t)
	addJoinToken(t, store, joinTokenAdmin(t, store), "tok", "remote", time.Hour)
	if _, err := store.RegisterWorker(joiningWorker("node-1", "remote", "192.0.2.1:9443"), claim("tok", "key")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE worker_join_tokens SET expires_at = ? WHERE id = ?`, time.Now().UTC().Add(-time.Second), "tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RegisterWorker(joiningWorker("node-2", "remote", "192.0.2.1:9443"), claim("tok", "key")); !errors.Is(err, db.ErrWorkerJoinRefused) {
		t.Fatalf("repeat after expiry: %v, want ErrWorkerJoinRefused", err)
	}
}

func TestWorkerJoinTokenListAndRevoke(t *testing.T) {
	store := dbtest.New(t)
	admin := joinTokenAdmin(t, store)
	addJoinToken(t, store, admin, "old", "remote", -time.Minute)
	if tok := listedJoinToken(t, store, "old"); tok == nil {
		t.Fatal("an expired token must stay listed until the next one is created")
	}
	addJoinToken(t, store, admin, "used", "remote", time.Hour)
	addJoinToken(t, store, admin, "free", "remote", time.Hour)
	if tok := listedJoinToken(t, store, "old"); tok != nil {
		t.Errorf("expired token was not removed: %+v", tok)
	}
	if tok := listedJoinToken(t, store, "free"); tok == nil || tok.Tier != "remote" || tok.Name != "for free" ||
		tok.CreatedBy != admin || !tok.ExpiresAt.After(time.Now()) || tok.CreatedAt.IsZero() {
		t.Errorf("listed token = %+v", tok)
	}
	if _, err := store.RegisterWorker(joiningWorker("node-1", "remote", "192.0.2.1:9443"), claim("used", "key")); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]error{"free": nil, "used": db.ErrNotFound, "unknown": db.ErrNotFound} {
		if _, err := store.RevokeWorkerJoinToken(id); !errors.Is(err, want) {
			t.Errorf("revoke %s: %v, want %v", id, err, want)
		}
	}
	if _, err := store.RegisterWorker(joiningWorker("node-2", "remote", "192.0.2.2:9443"), claim("free", "key")); !errors.Is(err, db.ErrWorkerJoinRefused) {
		t.Errorf("join with a revoked token: %v, want ErrWorkerJoinRefused", err)
	}
}
