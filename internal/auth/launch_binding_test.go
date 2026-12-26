package auth

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLaunchBinding(t *testing.T) {
	for _, secure := range []bool{false, true} {
		request := func(cookies ...*http.Cookie) *http.Request {
			r := httptest.NewRequest(http.MethodGet, "http://apps.example.com/app/demo/", nil)
			if secure {
				r.TLS = &tls.ConnectionState{}
			}
			for _, c := range cookies {
				r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
			}
			return r
		}
		begin := func() (string, *http.Cookie) {
			w := httptest.NewRecorder()
			binding, err := BeginLaunchBinding(w, request(), nil)
			if err != nil {
				t.Fatal(err)
			}
			cookies := w.Result().Cookies()
			if len(cookies) != 1 {
				t.Fatalf("cookies = %v", cookies)
			}
			return binding, cookies[0]
		}
		binding, cookie := begin()
		other, otherCookie := begin()
		if !ValidLaunchBinding(binding) || cookie.Value == binding || cookie.Name == otherCookie.Name {
			t.Errorf("binding %q, cookies %v and %v", binding, cookie, otherCookie)
		}
		if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" || cookie.MaxAge <= 0 ||
			cookie.Secure != secure || strings.HasPrefix(cookie.Name, "__Host-") != secure || !IsLaunchBindingCookie(cookie.Name) {
			t.Errorf("secure=%v: cookie %+v", secure, cookie)
		}

		planted := *otherCookie
		planted.Name = cookie.Name
		for name, r := range map[string]*http.Request{
			"no cookie":           request(),
			"cookie of another":   request(otherCookie),
			"another one's nonce": request(&planted),
		} {
			w := httptest.NewRecorder()
			if TakeLaunchBinding(w, r, binding, nil) || len(w.Result().Cookies()) != 0 {
				t.Errorf("secure=%v: %s was accepted", secure, name)
			}
		}
		if TakeLaunchBinding(httptest.NewRecorder(), request(cookie), "", nil) {
			t.Error("a code without a binding was accepted")
		}
		w := httptest.NewRecorder()
		if !TakeLaunchBinding(w, request(cookie, otherCookie), binding, nil) {
			t.Fatal("the browser that began the launch was refused")
		}
		if cleared := w.Result().Cookies(); len(cleared) != 1 || cleared[0].Name != cookie.Name || cleared[0].MaxAge >= 0 {
			t.Errorf("cleared %v, want only %s", cleared, cookie.Name)
		}
		if !TakeLaunchBinding(httptest.NewRecorder(), request(otherCookie), other, nil) {
			t.Error("the other launch was refused")
		}
	}
}

// Launches that were never finished do not pile up cookies until requests to the
// app origin are refused for the size of their headers.
func TestAbandonedLaunchBindingsAreBounded(t *testing.T) {
	jar := map[string]*http.Cookie{"theirs": {Name: "theirs", Value: "1"}}
	most := 0
	for range 5 * maxLaunchBindings {
		r := httptest.NewRequest(http.MethodGet, "http://apps.example.com/app/demo/", nil)
		for _, c := range jar {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		if _, err := BeginLaunchBinding(w, r, nil); err != nil {
			t.Fatal(err)
		}
		for _, c := range w.Result().Cookies() {
			if c.MaxAge < 0 {
				delete(jar, c.Name)
				continue
			}
			jar[c.Name] = c
		}
		most = max(most, len(jar)-1)
	}
	if most > maxLaunchBindings || jar["theirs"] == nil {
		t.Errorf("up to %d launch cookies, want at most %d", most, maxLaunchBindings)
	}
}

func TestValidLaunchBinding(t *testing.T) {
	good := hashLaunchNonce("x")
	for value, want := range map[string]bool{
		good: true, strings.ToUpper(good): false, good[:62]: false, good + "00": false, "": false, "1": false, strings.Repeat("z", 64): false,
	} {
		if ValidLaunchBinding(value) != want {
			t.Errorf("ValidLaunchBinding(%q) = %v", value, !want)
		}
	}
}
