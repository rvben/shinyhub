package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
	"time"
)

// A launch hands a dashboard session over to the app origin through a code in
// the URL. LaunchBinding ties that code to the browser that asked for it: the
// app origin keeps a random nonce in a cookie and the dashboard stores its hash
// with the code, so the code is worthless in any other browser. Without it, a
// link carrying somebody else's code would sign its visitor in as them.
//
// Every launch has a cookie of its own, named after its hash, so that apps
// opened side by side do not take each other's nonce.
const (
	launchBindingCookiePrefix       = "shiny_launch_"
	secureLaunchBindingCookiePrefix = "__Host-shiny_launch_"

	// launchBindingTTL leaves time to sign in on the dashboard halfway.
	launchBindingTTL = 10 * time.Minute

	// maxLaunchBindings bounds the cookies that abandoned launches leave behind.
	maxLaunchBindings = 20
)

// IsLaunchBindingCookie reports whether name is the cookie of a launch binding.
func IsLaunchBindingCookie(name string) bool {
	return strings.HasPrefix(name, launchBindingCookiePrefix) || strings.HasPrefix(name, secureLaunchBindingCookiePrefix)
}

// ValidLaunchBinding reports whether s has the form of a binding.
func ValidLaunchBinding(s string) bool {
	raw, err := hex.DecodeString(s)
	return err == nil && len(raw) == sha256.Size && s == strings.ToLower(s)
}

func launchBindingCookieName(r *http.Request, trusted []*net.IPNet, binding string) string {
	return browserCookieName(r, trusted, launchBindingCookiePrefix, secureLaunchBindingCookiePrefix) + binding[:16]
}

// BeginLaunchBinding gives this browser the nonce of a new launch and returns
// the binding to create the launch code with.
func BeginLaunchBinding(w http.ResponseWriter, r *http.Request, trusted []*net.IPNet) (string, error) {
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	var pending []string
	for _, c := range r.Cookies() {
		if IsLaunchBindingCookie(c.Name) {
			pending = append(pending, c.Name)
		}
	}
	if len(pending) >= maxLaunchBindings {
		clearForwardCookies(w, r, trusted, pending...)
	}
	value := hex.EncodeToString(nonce[:])
	binding := hashLaunchNonce(value)
	http.SetCookie(w, &http.Cookie{
		Name: launchBindingCookieName(r, trusted, binding), Value: value, Path: "/",
		HttpOnly: true, Secure: cookieSecure(r, trusted), SameSite: http.SameSiteLaxMode,
		MaxAge: int(launchBindingTTL.Seconds()), Expires: time.Now().Add(launchBindingTTL),
	})
	return binding, nil
}

// TakeLaunchBinding reports whether this browser holds the nonce of binding,
// and takes it from the browser if so.
func TakeLaunchBinding(w http.ResponseWriter, r *http.Request, binding string, trusted []*net.IPNet) bool {
	if !ValidLaunchBinding(binding) {
		return false
	}
	name := launchBindingCookieName(r, trusted, binding)
	c, err := r.Cookie(name)
	if err != nil || subtle.ConstantTimeCompare([]byte(hashLaunchNonce(c.Value)), []byte(binding)) != 1 {
		return false
	}
	clearForwardCookies(w, r, trusted, name)
	return true
}

func hashLaunchNonce(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
