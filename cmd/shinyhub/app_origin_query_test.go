package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/auth"
)

func TestAppOriginLaunchPreservesRawAppQuery(t *testing.T) {
	origin, _ := url.Parse("https://apps.example.com")
	base, _ := url.Parse("https://hub.example.com")
	for _, signedIn := range []bool{false, true} {
		for _, query := range []string{"", "?", "?_inputs_&q=a%20b&x=%2f&state=a;b&bad=%ZZ&x=2", "?_inputs_&__shinyhub_launch=old&x=%2f&__shinyhub%5flaunch=other"} {
			t.Run(query, func(t *testing.T) {
				user := &auth.ContextUser{ID: 42, Username: "user", Role: "viewer"}
				store := &fakeAppLaunchStore{user: user}
				handler := appOriginDispatch(origin, base, nil, store, "test-secret", appOriginRedirectHandler(store, origin, nil), http.NotFoundHandler())
				browser := newTestBrowser(handler, func(r *http.Request) *http.Request {
					if !signedIn || r.Host != base.Host {
						return r
					}
					return r.WithContext(auth.WithUser(r.Context(), user))
				})
				const start = "https://hub.example.com/app/demo/"
				target := next(t, start, browser.get(start+query))
				if signedIn {
					target = next(t, start, browser.get(browser.launchURL(t, start+query)))
				}
				loc, err := url.Parse(target)
				if err != nil {
					t.Fatal(err)
				}
				want := strings.TrimPrefix(query, "?")
				if strings.Contains(query, "__shinyhub_launch") {
					want = "_inputs_&x=%2f"
				}
				if loc.RawQuery != want || !signedIn && query == "?" && !loc.ForceQuery {
					t.Fatalf("raw query=%q force=%v, want %q", loc.RawQuery, loc.ForceQuery, want)
				}
			})
		}
	}
}
