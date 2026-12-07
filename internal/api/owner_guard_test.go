package api

import (
	"github.com/rvben/shinyhub/internal/config"
	"net/http"
	"net/http/httptest"
	"testing"
)

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
}

func TestOwnerGuard_NonOwnerBlocksMutations(t *testing.T) {
	s := &Server{
		isOwner:             func() bool { return false },
		appOperationLockDir: t.TempDir(),
	}
	h := s.ownerGuard(okHandler())

	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(m, "/api/apps/foo/deploy", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s mutation: code = %d, want 503", m, rec.Code)
		}
	}

	// Reads always pass.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/apps", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET read: code = %d, want 200", rec.Code)
	}

	for _, m := range []string{http.MethodHead, http.MethodOptions} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(m, "/api/apps", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s read: code = %d, want 200", m, rec.Code)
		}
	}

	// Auth endpoints pass even when mutating (login/logout during a handoff).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("auth POST: code = %d, want 200", rec.Code)
	}
}

func TestOwnerGuard_OwnerPasses(t *testing.T) {
	s := &Server{isOwner: AlwaysOwner, appOperationLockDir: t.TempDir()}
	h := s.ownerGuard(okHandler())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/apps", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
}

// A server whose ownership was never wired must refuse mutations: a forgotten
// SetOwnership call in the boot path has to surface as a refusal, never as an
// instance that mutates cluster state without holding the lease.
func TestOwnerGuard_UnwiredRefusesMutations(t *testing.T) {
	s := &Server{appOperationLockDir: t.TempDir()}
	h := s.ownerGuard(okHandler())

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/apps", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unwired mutation: code = %d, want 503", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/apps", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unwired read: code = %d, want 200", rec.Code)
	}
}

// An unwired lease source must fence writes, not run them unfenced: epoch 0 is
// rejected by every lease-checked write.
func TestCurrentOwnerLease_UnwiredIsFenced(t *testing.T) {
	lease := (&Server{}).currentOwnerLease()
	if lease == nil {
		t.Fatal("unwired lease = nil (unfenced), want a fenced zero-epoch lease")
	}
	if lease.Epoch != 0 {
		t.Fatalf("unwired lease epoch = %d, want 0", lease.Epoch)
	}
	if got := (&Server{ownerLease: Unfenced}).currentOwnerLease(); got != nil {
		t.Fatalf("Unfenced lease = %+v, want nil", got)
	}
}

func TestNewStandaloneIsOwnerAndUnfenced(t *testing.T) {
	s := NewStandalone(&config.Config{Storage: config.StorageConfig{AppsDir: t.TempDir()}}, nil, nil, nil)
	if s.isOwner == nil || !s.isOwner() {
		t.Fatal("standalone server is not owner")
	}
	if s.currentOwnerLease() != nil {
		t.Fatal("standalone server lease is fenced, want unfenced")
	}
	if plain := New(&config.Config{Storage: config.StorageConfig{AppsDir: t.TempDir()}}, nil, nil, nil); plain.isOwner != nil || plain.ownerLease != nil {
		t.Fatal("New wired ownership on its own; the boot path must choose it")
	}
}
