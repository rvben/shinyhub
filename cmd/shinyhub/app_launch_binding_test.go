package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/apporigin"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

const launchTestSecret = "http-handler-test-secret-http-handler-test"

// launchHub is a hub with a dedicated app origin that serves two private apps
// and a public one, built from the handler production serves.
type launchHub struct {
	*testHTTPHandler
	seen []*http.Request // what reached an app
}

func newLaunchHub(t *testing.T, store *db.Store) *launchHub {
	t.Helper()
	h := &launchHub{}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.seen = append(h.seen, r)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(backend.Close)
	h.testHTTPHandler = newTestHTTPHandlerOn(t, store, func(c *config.Config) {
		c.Server.BaseURL = "https://hub.example.com"
		c.Server.AppOrigin = "https://apps.example.com"
	})
	for _, slug := range []string{"sales", "stock", "open"} {
		if err := h.prx.Register(slug, backend.URL); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func newLaunchStore(t *testing.T) *db.Store {
	t.Helper()
	store := dbtest.New(t)
	for _, name := range []string{"alice", "bob"} {
		if err := store.CreateUser(db.CreateUserParams{Username: name, PasswordHash: "h", Role: "admin"}); err != nil {
			t.Fatal(err)
		}
	}
	for slug, visibility := range map[string]string{"sales": "private", "stock": "private", "open": "public"} {
		if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: 1, Access: visibility}); err != nil {
			t.Fatal(err)
		}
		app, err := store.GetAppBySlug(slug)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateDeployment(db.CreateDeploymentParams{AppID: app.ID, Version: "v1", BundleDir: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// signedIn is a browser in which name has signed in to the dashboard, or to
// nothing when name is empty.
func (h *launchHub) signedIn(t *testing.T, name string) *testBrowser {
	t.Helper()
	b := newTestBrowser(h.handler, nil)
	if name != "" {
		user, err := h.store.GetUserByUsername(name)
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := auth.IssueBrowserSession(user.ContextUser(), launchTestSecret, time.Now(), time.Hour, 12*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		b.set("hub.example.com", &http.Cookie{Name: auth.SessionCookieName, Value: token})
	}
	return b
}

// appUser is the user b is signed in as on the app origin.
func (h *launchHub) appUser(t *testing.T, b *testBrowser) string {
	t.Helper()
	c := b.cookies["apps.example.com"][auth.SessionCookieName]
	if c == nil {
		return ""
	}
	claims, err := auth.ValidateJWT(c.Value, launchTestSecret, nil)
	if err != nil {
		t.Fatal(err)
	}
	user, err := h.store.GetUserByID(claims.UserID)
	if err != nil {
		t.Fatal(err)
	}
	return user.Username
}

func (b *testBrowser) launchCookies() (names []string) {
	for name := range b.cookies["apps.example.com"] {
		if auth.IsLaunchBindingCookie(name) {
			names = append(names, name)
		}
	}
	return names
}

func TestAppLaunchReachesTheApp(t *testing.T) {
	h := newLaunchHub(t, newLaunchStore(t))
	b := h.signedIn(t, "alice")
	const query = "?_inputs_&q=a%20b&x=%2f&x=2"
	page, addresses := b.visit(t, "https://hub.example.com/app/sales/report"+query)
	last := addresses[len(addresses)-1]
	if page.Code != http.StatusOK || last != "https://apps.example.com/app/sales/report"+query || len(h.seen) != 1 {
		t.Fatalf("ended with %d on %v", page.Code, addresses)
	}
	if got := h.appUser(t, b); got != "alice" {
		t.Errorf("app origin session belongs to %q", got)
	}
	if left := b.launchCookies(); len(left) != 0 {
		t.Errorf("launch cookies left behind: %v", left)
	}
	if got := h.seen[0].RequestURI; got != "/report"+query && got != "/app/sales/report"+query {
		t.Errorf("app saw %q", got)
	}
}

// A launch link works in the browser that asked for it and in no other, so that
// opening somebody else's link never signs the visitor in as them.
func TestAppLaunchOfAnotherBrowserIsRefused(t *testing.T) {
	for _, known := range []bool{false, true} {
		h := newLaunchHub(t, newLaunchStore(t))
		alice, bob := h.signedIn(t, "alice"), h.signedIn(t, "bob")
		want := ""
		if known {
			bob.visit(t, "https://hub.example.com/app/sales/")
			want = "bob"
		}
		link := alice.launchURL(t, "https://hub.example.com/app/sales/?tab=one")

		page, _ := bob.visit(t, link)
		if page.Code != http.StatusForbidden || h.appUser(t, bob) != want {
			t.Fatalf("status %d, app origin session of %q", page.Code, h.appUser(t, bob))
		}
		if body := page.Body.String(); !strings.Contains(body, `href="https://hub.example.com/app/sales/?tab=one"`) {
			t.Errorf("page offers no way on: %s", body)
		}
		// The same when only the first half of the launch was somebody else's.
		start := next(t, "https://apps.example.com/", alice.get("https://apps.example.com/app/sales/?"+apporigin.LaunchStartParam+"=1"))
		if page, _ = bob.visit(t, start); page.Code != http.StatusForbidden || h.appUser(t, bob) != want {
			t.Errorf("binding of another browser: status %d, app origin session of %q", page.Code, h.appUser(t, bob))
		}
		if page, _ = bob.visit(t, "https://hub.example.com/app/sales/?tab=one"); page.Code != http.StatusOK || h.appUser(t, bob) != "bob" {
			t.Errorf("own launch afterwards: status %d, app origin session of %q", page.Code, h.appUser(t, bob))
		}
	}
}

// Apps opened side by side interleave their launches.
func TestAppLaunchesInSeveralTabsDoNotInterfere(t *testing.T) {
	h := newLaunchHub(t, newLaunchStore(t))
	b := h.signedIn(t, "alice")
	tabs := []string{"https://hub.example.com/app/sales/", "https://hub.example.com/app/stock/", "https://hub.example.com/app/sales/?tab=two"}
	want := []string{"https://apps.example.com/app/sales/", "https://apps.example.com/app/stock/", "https://apps.example.com/app/sales/?tab=two"}
	for range 3 { // start, bind, code
		for i := range tabs {
			w := b.get(tabs[i])
			if w.Code != http.StatusSeeOther {
				t.Fatalf("%s: %d %s", tabs[i], w.Code, w.Body)
			}
			tabs[i] = next(t, tabs[i], w)
		}
	}
	for i := len(tabs) - 1; i >= 0; i-- {
		page, addresses := b.visit(t, tabs[i])
		if page.Code != http.StatusOK || addresses[len(addresses)-1] != want[i] {
			t.Errorf("tab %d ended with %d on %v", i, page.Code, addresses)
		}
	}
	if left := b.launchCookies(); len(left) != 0 {
		t.Errorf("launch cookies left behind: %v", left)
	}
}

func TestAppLaunchWithoutCookiesEndsOnAPage(t *testing.T) {
	h := newLaunchHub(t, newLaunchStore(t))
	b := h.signedIn(t, "alice")
	b.blocked = true
	page, addresses := b.visit(t, "https://hub.example.com/app/sales/")
	if page.Code != http.StatusForbidden || !strings.Contains(page.Body.String(), "allow cookies") || len(h.seen) != 0 {
		t.Errorf("ended with %d on %v: %s", page.Code, addresses, page.Body)
	}
}

func TestAnonymousVisitorOfAPublicAppNeedsNoLaunch(t *testing.T) {
	h := newLaunchHub(t, newLaunchStore(t))
	for _, start := range []string{
		"https://hub.example.com/app/open/?tab=one",
		"https://apps.example.com/app/open/?tab=one&" + apporigin.LaunchStartParam + "=1",
	} {
		b := h.signedIn(t, "")
		page, addresses := b.visit(t, start)
		if page.Code != http.StatusOK || addresses[len(addresses)-1] != "https://apps.example.com/app/open/?tab=one" || h.appUser(t, b) != "" {
			t.Errorf("%s ended with %d on %v", start, page.Code, addresses)
		}
	}
}

// Somebody who has to sign in halfway continues to the app, not to a launch that
// may have run out by then.
func TestSignInDuringALaunchContinuesToTheApp(t *testing.T) {
	h := newLaunchHub(t, newLaunchStore(t))
	b := h.signedIn(t, "")
	page, _ := b.visit(t, "https://apps.example.com/app/sales/?tab=one&"+apporigin.LaunchStartParam+"=1")
	if page.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", page.Code)
	}
	if want := url.QueryEscape("/app/sales/?tab=one") + `"`; !strings.Contains(page.Body.String(), "next="+want) {
		t.Errorf("sign-in does not continue to %s: %s", want, page.Body)
	}
}

// The app origin sends a launch to the configured dashboard and nowhere else.
func TestAppLaunchReturnsToTheDashboardOnly(t *testing.T) {
	h := newLaunchHub(t, newLaunchStore(t))
	b := h.signedIn(t, "alice")
	for _, target := range []string{
		"https://apps.example.com/app/sales/?" + apporigin.LaunchStartParam + "=https://elsewhere.example",
		"https://apps.example.com/app/sales//elsewhere.example/?" + apporigin.LaunchStartParam + "=1",
		"https://apps.example.com/app//elsewhere.example?" + apporigin.LaunchStartParam + "=1",
		"https://apps.example.com//elsewhere.example/app/sales/?" + apporigin.LaunchStartParam + "=1",
	} {
		w := b.get(target)
		location, err := url.Parse(next(t, target, w))
		if err != nil {
			t.Fatal(err)
		}
		if w.Code != http.StatusNotFound && (w.Code != http.StatusSeeOther || location.Scheme != "https" || location.Host != "hub.example.com") {
			t.Errorf("%s: %d to %s", target, w.Code, location)
		}
	}
}

// Behind a load balancer every step of a launch may reach another instance.
func TestAppLaunchAcrossInstances(t *testing.T) {
	store := newLaunchStore(t)
	first, second := newLaunchHub(t, store), newLaunchHub(t, store)
	b := first.signedIn(t, "alice")
	step := 0
	b.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step++
		if step%2 == 0 {
			second.handler.ServeHTTP(w, r)
			return
		}
		first.handler.ServeHTTP(w, r)
	})
	if page, addresses := b.visit(t, "https://hub.example.com/app/sales/"); page.Code != http.StatusOK || first.appUser(t, b) != "alice" {
		t.Errorf("ended with %d on %v", page.Code, addresses)
	}
}
