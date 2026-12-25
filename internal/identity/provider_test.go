package identity

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/rvben/shinyhub/internal/auth"
)

var errFake = errors.New("boom")

type fakeGroups struct {
	calls  atomic.Int64
	groups []string
	err    error
}

func (f *fakeGroups) GetUserGroups(userID int64) ([]string, error) {
	f.calls.Add(1)
	return f.groups, f.err
}

// AppMembershipForUser satisfies Source; the plain groups fake models a user
// with no ownership and no membership.
func (f *fakeGroups) AppMembershipForUser(string, int64) (bool, string, error) {
	return false, "", nil
}

func TestProvider_PayloadCarriesIdentity(t *testing.T) {
	src := &fakeGroups{groups: []string{"eng", "ops"}}
	p := NewProvider("secret", src)
	pl := p.PayloadFor(&auth.ContextUser{ID: 5, Username: "ana", Role: "developer", Email: "ana@example.com"}, "demo", 42)
	if pl.Username != "ana" || pl.UserID != "5" || pl.Role != "developer" {
		t.Fatalf("payload = %+v", pl)
	}
	if pl.Email != "ana@example.com" {
		t.Fatalf("payload email = %q, want ana@example.com", pl.Email)
	}
	if pl.GroupsHeader != "eng,ops" {
		t.Fatalf("groups header = %q", pl.GroupsHeader)
	}
	if pl.Token == "" {
		t.Fatal("token must be minted")
	}
}

func TestProvider_PayloadCarriesName(t *testing.T) {
	src := &fakeGroups{groups: []string{"eng"}}
	p := NewProvider("secret", src)
	pl := p.PayloadFor(&auth.ContextUser{ID: 5, Username: "ana", Role: "developer", DisplayName: "Ana Smith"}, "demo", 42)
	if pl.Name != "Ana Smith" {
		t.Fatalf("payload name = %q, want %q", pl.Name, "Ana Smith")
	}
}

func TestProvider_GroupsCachedWithinTTL(t *testing.T) {
	src := &fakeGroups{groups: []string{"eng"}}
	p := NewProvider("secret", src)
	u := &auth.ContextUser{ID: 9, Username: "u", Role: "viewer"}
	p.PayloadFor(u, "demo", 1)
	p.PayloadFor(u, "demo", 1)
	if got := src.calls.Load(); got != 1 {
		t.Fatalf("DB calls = %d, want 1 (cached)", got)
	}
}

func TestProvider_CacheExpires(t *testing.T) {
	src := &fakeGroups{groups: []string{"eng"}}
	p := NewProvider("secret", src)
	p.cacheTTL = time.Millisecond
	u := &auth.ContextUser{ID: 9, Username: "u", Role: "viewer"}
	p.PayloadFor(u, "demo", 1)
	time.Sleep(50 * time.Millisecond)
	p.PayloadFor(u, "demo", 1)
	if got := src.calls.Load(); got != 2 {
		t.Fatalf("DB calls = %d, want 2 (expired)", got)
	}
}

func TestProvider_LookupErrorYieldsEmptyGroupsNotFailure(t *testing.T) {
	// The advisory identity payload must never fail the request.
	src := &fakeGroups{err: errFake}
	p := NewProvider("secret", src)
	pl := p.PayloadFor(&auth.ContextUser{ID: 1, Username: "u", Role: "viewer"}, "demo", 1)
	if pl == nil || pl.GroupsHeader != "" || pl.Token == "" {
		t.Fatalf("payload = %+v; want token minted with no groups", pl)
	}
}

func TestProvider_SingleFlight_ConcurrentWaiters(t *testing.T) {
	src := &fakeGroups{groups: []string{"eng"}}
	p := NewProvider("secret", src)
	u := &auth.ContextUser{ID: 7, Username: "u", Role: "viewer"}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if pl := p.PayloadFor(u, "demo", 1); pl.GroupsHeader != "eng" {
				t.Errorf("groups header = %q", pl.GroupsHeader)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := src.calls.Load(); got != 1 {
		t.Fatalf("DB calls = %d, want 1 (single-flight)", got)
	}
}

func TestProvider_CacheBounded(t *testing.T) {
	src := &fakeGroups{groups: []string{"g"}}
	p := NewProvider("secret", src)
	p.cacheMax = 10
	for i := int64(0); i < 100; i++ {
		p.PayloadFor(&auth.ContextUser{ID: i, Username: "u", Role: "viewer"}, "demo", 1)
	}
	p.mu.Lock()
	n := len(p.cache)
	p.mu.Unlock()
	if n > 10 {
		t.Fatalf("cache size = %d, want <= 10", n)
	}
}

func TestProvider_SupportTokenExpiresWithTheSession(t *testing.T) {
	p := NewProvider("secret", &fakeGroups{})
	deadline := time.Now().Add(45 * time.Second)
	user := &auth.ContextUser{ID: 12, Username: "alice", Role: "viewer",
		SupportSession: &auth.SupportSessionContext{ID: "support-id", ActorID: 4, ActorUsername: "admin",
			AppID: 42, AppSlug: "demo", ExpiresAt: deadline}}
	pl := p.PayloadFor(user, "demo", 42)
	claims := &TokenClaims{}
	if _, err := jwt.ParseWithClaims(pl.Token, claims, func(*jwt.Token) (any, error) { return DeriveKey("secret", 42), nil },
		jwt.WithAudience("demo"), jwt.WithIssuer(Issuer)); err != nil {
		t.Fatal(err)
	}
	if claims.ExpiresAt == nil || claims.ExpiresAt.Time.After(deadline) {
		t.Fatalf("exp = %v outlives the support deadline %v", claims.ExpiresAt, deadline)
	}
	if claims.SupportSessionID != "support-id" || claims.Actor == nil || claims.Actor.Subject != "4" {
		t.Fatalf("support claims = %+v", claims)
	}
}

// ownerSource models a user row that owns the app.
type ownerSource struct{ fakeGroups }

func (*ownerSource) AppMembershipForUser(string, int64) (bool, string, error) {
	return true, "manager", nil
}

// Every service credential of an instance shares one user row. What that row
// owns, or the role another credential was just resolved with, must not decide
// what an app is told about the credential in use.
func TestProvider_ServiceCredentialAppRoleIsItsOwn(t *testing.T) {
	p := NewProvider("secret", &ownerSource{})
	for _, tc := range []struct{ role, want string }{
		{"operator", "manager"}, {"viewer", "viewer"}, {"developer", "manager"}, {"viewer", "viewer"}, {"admin", "manager"},
	} {
		user := &auth.ContextUser{ID: 5, Username: "deploy", Role: tc.role, PrincipalType: "service_account"}
		if pl := p.PayloadFor(user, "demo", 42); pl.AppRole != tc.want {
			t.Errorf("%s credential: app role %q, want %q", tc.role, pl.AppRole, tc.want)
		}
	}
	if pl := p.PayloadFor(&auth.ContextUser{ID: 5, Username: "ana", Role: "viewer"}, "demo", 42); pl.AppRole != "owner" {
		t.Errorf("person who owns the app: app role %q, want owner", pl.AppRole)
	}
}
