// Package proxytrust centralises the trust gate that controls whether
// X-Forwarded-* request headers are honoured.
//
// Every X-Forwarded-* header is attacker-controlled by default: any client
// that can open a TCP connection to us can put whatever they want in there.
// They become trustworthy only when the direct TCP peer (r.RemoteAddr) is
// known to be a reverse proxy that strips client-supplied copies before
// forwarding the request. We express that "known" set as a list of CIDRs
// (cfg.TrustedProxyNets) and gate every X-Forwarded-* lookup on it.
//
// All callers — the access middleware, the auth cookie helpers, the API
// server's ClientIP — go through this package so the trust policy is defined
// in exactly one place.
package proxytrust

import (
	"net"
	"net/http"
	"strings"

	"github.com/rvben/shinyhub/internal/originhost"
)

// PeerIsTrusted reports whether the request's direct TCP peer (RemoteAddr)
// is inside any of the supplied CIDRs. An empty or nil nets slice means no
// peer is trusted — the production-safe default.
func PeerIsTrusted(r *http.Request, nets []*net.IPNet) bool {
	if r == nil || len(nets) == 0 {
		return false
	}
	peerHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peerHost = r.RemoteAddr
	}
	peerIP := net.ParseIP(peerHost)
	if peerIP == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(peerIP) {
			return true
		}
	}
	return false
}

// Host returns the public host the user reached us on. Behind a reverse
// proxy r.Host is the upstream socket address (commonly 127.0.0.1:<port> or
// a Unix socket alias) — never the public hostname the browser used.
// X-Forwarded-Host is honoured only when the direct peer is in nets.
func Host(r *http.Request, nets []*net.IPNet) string {
	if r == nil {
		return ""
	}
	if PeerIsTrusted(r, nets) {
		if v := lastForwardedValue(r, "X-Forwarded-Host"); v != "" {
			return v
		}
	}
	return r.Host
}

// ReachesHost reports whether the request is addressed to authority, either by
// its own Host or by the public host a trusted proxy forwarded. Use it to decide
// that a request belongs to a less trusted virtual host: a proxy may pass a
// client's own X-Forwarded-Host through, and that header must not be able to
// move a request off the host the browser actually used. An unparseable
// authority matches nothing.
func ReachesHost(r *http.Request, nets []*net.IPNet, authority string) bool {
	if r == nil {
		return false
	}
	want, err := originhost.Authority(authority)
	if err != nil {
		return false
	}
	for _, host := range []string{r.Host, Host(r, nets)} {
		if got, err := originhost.Authority(host); err == nil && got == want {
			return true
		}
	}
	return false
}

// Scheme returns the public scheme ("http" or "https"). r.TLS is the
// authoritative signal for direct connections; X-Forwarded-Proto is honoured
// only when the direct peer is in nets, otherwise an attacker connecting
// directly over plain HTTP could spoof "https" and influence Secure-cookie
// decisions or rendered URLs.
func Scheme(r *http.Request, nets []*net.IPNet) string {
	if r == nil {
		return "http"
	}
	if r.TLS != nil {
		return "https"
	}
	if PeerIsTrusted(r, nets) {
		if v := lastForwardedValue(r, "X-Forwarded-Proto"); v != "" {
			return v
		}
	}
	return "http"
}

// ClientIP returns the best-effort client IP. X-Forwarded-For is honoured
// only when the direct peer is in nets, preventing clients from spoofing
// the header.
func ClientIP(r *http.Request, nets []*net.IPNet) string {
	if r == nil {
		return ""
	}
	peerHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peerHost = r.RemoteAddr
	}
	if !PeerIsTrusted(r, nets) {
		return peerHost
	}
	// Reverse proxies APPEND to X-Forwarded-For, so entries added by trusted
	// proxies are on the RIGHT and any client-supplied (spoofable) value is on the
	// LEFT. Walk right-to-left, skipping addresses that are themselves trusted
	// proxies; the first untrusted address is the real client as observed by the
	// innermost trusted proxy. Everything left of an entry that names no address
	// is unverified, so the walk ends there.
	parts := forwardedValues(r, "X-Forwarded-For")
	for i := len(parts) - 1; i >= 0; i-- {
		ip := forwardedIP(parts[i])
		if ip == nil {
			break
		}
		if ipInNets(ip, nets) {
			continue // a trusted proxy hop; keep walking left
		}
		return ip.String()
	}
	// No entry names an untrusted client: fall back to the peer.
	return peerHost
}

// forwardedValues returns the non-empty entries of a forwarded header in the
// order the hops added them. A proxy may append to the line it received or add
// a line of its own (HAProxy's option forwardfor does), and both mean the same.
func forwardedValues(r *http.Request, name string) []string {
	var values []string
	for _, line := range r.Header.Values(name) {
		for _, v := range strings.Split(line, ",") {
			if v = strings.TrimSpace(v); v != "" {
				values = append(values, v)
			}
		}
	}
	return values
}

// lastForwardedValue returns the last entry of a forwarded header, or "" when
// it has none. Proxies append, so the last value is the one set by the closest
// (most trusted) hop; a client-supplied value would come before it.
func lastForwardedValue(r *http.Request, name string) string {
	values := forwardedValues(r, name)
	if len(values) == 0 {
		return ""
	}
	return values[len(values)-1]
}

// forwardedIP parses an X-Forwarded-For entry. Some load balancers append the
// client's port to its address.
func forwardedIP(entry string) net.IP {
	if ip := net.ParseIP(strings.Trim(entry, "[]")); ip != nil {
		return ip
	}
	host, _, err := net.SplitHostPort(entry)
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}

// ipInNets reports whether ip is inside any of the supplied CIDRs.
func ipInNets(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
