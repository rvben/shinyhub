package db_test

import (
	"errors"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

func TestDesktopCLIRedemptionBoundaries(t *testing.T) {
	for _, tc := range []struct{ name, mutation string }{
		{"expired callback", `UPDATE cli_connect_requests SET handoff_until=0`},
		{"session revoked", `UPDATE users SET token_epoch=token_epoch+1`},
		{"account became managed", `UPDATE users SET managed_by='provisioning'`},
		{"user removed", `DELETE FROM users`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := dbtest.New(t)
			if err := store.CreateUser(db.CreateUserParams{Username: "tester", PasswordHash: "unused", Role: "developer"}); err != nil {
				t.Fatal(err)
			}
			u, err := store.GetUserByUsername("tester")
			if err != nil {
				t.Fatal(err)
			}
			if err = store.RegisterDesktopCLI("key-hash", "desktop", 24000); err != nil {
				t.Fatal(err)
			}
			if _, _, err = store.ConsumeCLIConnectRequest("desktop:key-hash"); !errors.Is(err, db.ErrNotFound) {
				t.Fatalf("typed-consume on desktop: %v", err)
			}
			if _, err = store.ApproveDesktopCLI("key-hash", "nonce-hash", u.ID, u.TokenEpoch); err != nil {
				t.Fatal(err)
			}
			if _, err = store.DB().Exec(tc.mutation); err != nil {
				t.Fatal(err)
			}
			if _, _, _, err = store.CompleteDesktopCLI(t.Context(), "key-hash", "nonce-hash", time.Now().Add(time.Hour)); !errors.Is(err, db.ErrNotFound) {
				t.Fatalf("redeem after %s: %v", tc.name, err)
			}
			if exists, err := store.APIKeyHashExists("key-hash"); err != nil || exists {
				t.Fatalf("key exists: %t, %v", exists, err)
			}
		})
	}
}

func TestDesktopCLICompletionIsAtomic(t *testing.T) {
	store := dbtest.New(t)
	if err := store.CreateUser(db.CreateUserParams{Username: "tester", Role: "developer"}); err != nil {
		t.Fatal(err)
	}
	u, err := store.GetUserByUsername("tester")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.RegisterDesktopCLI("new-key", "desktop", 24000); err != nil {
		t.Fatal(err)
	}
	if _, err = store.ApproveDesktopCLI("new-key", "nonce", u.ID, u.TokenEpoch); err != nil {
		t.Fatal(err)
	}
	id, _, err := store.CreateAPIKey(db.CreateAPIKeyParams{UserID: u.ID, KeyHash: "existing-key", Name: "desktop"})
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().UTC().Add(time.Hour)
	if _, _, _, err = store.CompleteDesktopCLI(t.Context(), "new-key", "nonce", expires); !errors.Is(err, db.ErrAPIKeyNameExists) {
		t.Fatalf("expected name conflict, got %v", err)
	}
	if _, err = store.DB().Exec(`DELETE FROM api_keys WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			_, _, _, redeemErr := store.CompleteDesktopCLI(t.Context(), "new-key", "nonce", expires)
			results <- redeemErr
		}()
	}
	close(start)
	first, second := <-results, <-results
	if !((first == nil && errors.Is(second, db.ErrNotFound)) || (second == nil && errors.Is(first, db.ErrNotFound))) {
		t.Fatalf("two completions: %v, %v", first, second)
	}
}
