package proxytrust_test

import (
	"crypto/tls"
	"net"
	"net/http/httptest"
	"testing"

	"github.com/rvben/shinyhub/internal/proxytrust"
)

func mustCIDRs(t *testing.T, cidrs ...string) []*net.IPNet {
	t.Helper()
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			t.Fatalf("parse %q: %v", c, err)
		}
		out = append(out, n)
	}
	return out
}

func TestPeerIsTrusted(t *testing.T) {
	nets := mustCIDRs(t, "127.0.0.0/8", "10.0.0.0/8")

	cases := []struct {
		name       string
		remoteAddr string
		nets       []*net.IPNet
		want       bool
	}{
		{"loopback inside trusted CIDR", "127.0.0.1:5000", nets, true},
		{"private inside trusted CIDR", "10.1.2.3:5000", nets, true},
		{"public outside any CIDR", "203.0.113.7:44444", nets, false},
		{"empty CIDR list rejects everything", "127.0.0.1:5000", nil, false},
		{"malformed RemoteAddr falls back without panicking", "garbage", nets, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr = tc.remoteAddr
			got := proxytrust.PeerIsTrusted(req, tc.nets)
			if got != tc.want {
				t.Errorf("PeerIsTrusted(%q)=%v, want %v", tc.remoteAddr, got, tc.want)
			}
		})
	}
}

func TestHost(t *testing.T) {
	nets := mustCIDRs(t, "127.0.0.0/8")

	t.Run("trusted peer XFH wins over r.Host", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:5000"
		req.Host = "127.0.0.1:8080"
		req.Header.Set("X-Forwarded-Host", "hub.example.com")
		if got := proxytrust.Host(req, nets); got != "hub.example.com" {
			t.Errorf("trusted XFH: got %q, want hub.example.com", got)
		}
	})

	t.Run("untrusted peer XFH is ignored", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "203.0.113.7:5000"
		req.Host = "hub.example.com"
		req.Header.Set("X-Forwarded-Host", "evil.example.com")
		if got := proxytrust.Host(req, nets); got != "hub.example.com" {
			t.Errorf("untrusted XFH must be ignored: got %q, want hub.example.com", got)
		}
	})

	t.Run("trusted peer with empty XFH falls back to r.Host", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:5000"
		req.Host = "fallback.example.com"
		if got := proxytrust.Host(req, nets); got != "fallback.example.com" {
			t.Errorf("missing XFH: got %q, want fallback.example.com", got)
		}
	})

	t.Run("trusted peer with multiple XFH values takes the last (trusted-proxy) value", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:5000"
		// Proxies append, so a client-prepended forged host sits to the LEFT of the
		// value the trusted proxy appended; the rightmost value is authoritative.
		req.Header.Set("X-Forwarded-Host", "evil.example.com, hub.example.com")
		if got := proxytrust.Host(req, nets); got != "hub.example.com" {
			t.Errorf("multi-XFH: got %q, want hub.example.com", got)
		}
	})
}

func TestScheme(t *testing.T) {
	nets := mustCIDRs(t, "127.0.0.0/8")

	t.Run("direct TLS is authoritative", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.TLS = &tls.ConnectionState{}
		req.Header.Set("X-Forwarded-Proto", "http")
		if got := proxytrust.Scheme(req, nets); got != "https" {
			t.Errorf("direct TLS: got %q, want https", got)
		}
	})

	t.Run("trusted peer XFP wins", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:5000"
		req.Header.Set("X-Forwarded-Proto", "https")
		if got := proxytrust.Scheme(req, nets); got != "https" {
			t.Errorf("trusted XFP: got %q, want https", got)
		}
	})

	t.Run("untrusted peer XFP is ignored", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "203.0.113.7:5000"
		req.Header.Set("X-Forwarded-Proto", "https")
		if got := proxytrust.Scheme(req, nets); got != "http" {
			t.Errorf("untrusted XFP must be ignored: got %q, want http", got)
		}
	})
}

func TestClientIP(t *testing.T) {
	nets := mustCIDRs(t, "127.0.0.0/8")

	t.Run("trusted peer: rightmost untrusted XFF entry is the client", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:5000"
		// Both entries are outside the trusted net; proxies append, so the rightmost
		// is the value the trusted proxy actually observed. A forged leftmost entry
		// must be ignored.
		req.Header.Set("X-Forwarded-For", "9.9.9.9, 198.51.100.1")
		if got := proxytrust.ClientIP(req, nets); got != "198.51.100.1" {
			t.Errorf("trusted XFF: got %q, want 198.51.100.1", got)
		}
	})

	t.Run("trusted peer: forged leftmost XFF ignored (prepend attack)", func(t *testing.T) {
		// Single trusted proxy on loopback (the prod Caddy-in-front deploy): Caddy
		// appends the real client after any client-supplied value.
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:5000"
		req.Header.Set("X-Forwarded-For", "203.0.113.9, 198.51.100.7")
		if got := proxytrust.ClientIP(req, mustCIDRs(t, "127.0.0.0/8")); got != "198.51.100.7" {
			t.Errorf("prepend attack: got %q, want 198.51.100.7", got)
		}
	})

	t.Run("trusted peer: walks past trusted proxy hops to the client", func(t *testing.T) {
		chain := mustCIDRs(t, "127.0.0.0/8", "10.0.0.0/8")
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:5000"
		// XFF = client, inner-trusted-proxy. Walking from the right skips the
		// trusted 10.0.0.5 hop and returns the client.
		req.Header.Set("X-Forwarded-For", "198.51.100.7, 10.0.0.5")
		if got := proxytrust.ClientIP(req, chain); got != "198.51.100.7" {
			t.Errorf("chain: got %q, want 198.51.100.7", got)
		}
	})

	t.Run("untrusted peer XFF is ignored", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "203.0.113.7:5000"
		req.Header.Set("X-Forwarded-For", "198.51.100.1")
		if got := proxytrust.ClientIP(req, nets); got != "203.0.113.7" {
			t.Errorf("untrusted XFF: got %q, want 203.0.113.7", got)
		}
	})

	t.Run("trusted peer without XFF returns peer host", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:5000"
		if got := proxytrust.ClientIP(req, nets); got != "127.0.0.1" {
			t.Errorf("no XFF: got %q, want 127.0.0.1", got)
		}
	})
}

func TestReachesHost(t *testing.T) {
	nets := mustCIDRs(t, "127.0.0.0/8")
	for _, tc := range []struct {
		name, peer, host, forwarded, want string
		reaches                           bool
	}{
		{"own host", "127.0.0.1:1", "apps.example.com", "", "apps.example.com", true},
		{"client header cannot move it off its own host", "127.0.0.1:1", "apps.example.com", "hub.example.com", "apps.example.com", true},
		{"forwarded by a trusted proxy", "127.0.0.1:1", "127.0.0.1:8080", "apps.example.com", "apps.example.com", true},
		{"forwarded by anyone else", "203.0.113.7:1", "hub.example.com", "apps.example.com", "apps.example.com", false},
		{"another host", "127.0.0.1:1", "hub.example.com", "", "apps.example.com", false},
		{"browser canonicalization", "127.0.0.1:1", "b\u00fccher.example", "", "xn--bcher-kva.example:443", true},
		{"numeric shorthand is not a host", "127.0.0.1:1", "127.1", "", "127.0.0.1", false},
		{"no authority", "127.0.0.1:1", "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr, req.Host = tc.peer, tc.host
			if tc.forwarded != "" {
				req.Header.Set("X-Forwarded-Host", tc.forwarded)
			}
			if got := proxytrust.ReachesHost(req, nets, tc.want); got != tc.reaches {
				t.Errorf("ReachesHost(%q, forwarded %q, %q) = %v, want %v", tc.host, tc.forwarded, tc.want, got, tc.reaches)
			}
		})
	}
}

// A proxy may add its own header line after the client's instead of appending
// to it, and it may write the client's port next to the address.
func TestForwardedHeadersAcrossLinesAndPorts(t *testing.T) {
	nets := mustCIDRs(t, "127.0.0.0/8", "198.51.100.0/24")
	for _, tc := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"proxy's own line wins over the client's", []string{"192.0.2.66", "203.0.113.9"}, "203.0.113.9"},
		{"trusted hop on its own line", []string{"192.0.2.66, 203.0.113.9", "198.51.100.5"}, "203.0.113.9"},
		{"address with port", []string{"192.0.2.66, 203.0.113.9:51234"}, "203.0.113.9"},
		{"IPv6 with port", []string{"192.0.2.66, [2001:db8::7]:51234"}, "2001:db8::7"},
		{"bracketed IPv6", []string{"[2001:db8::7]"}, "2001:db8::7"},
		{"nothing left of an unreadable entry is believed", []string{"192.0.2.66, unknown"}, "127.0.0.1"},
		{"only trusted hops", []string{"198.51.100.5"}, "127.0.0.1"},
		{"empty entries", []string{"203.0.113.9, ", ""}, "203.0.113.9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr = "127.0.0.1:5000"
			for _, line := range tc.lines {
				req.Header.Add("X-Forwarded-For", line)
			}
			if got := proxytrust.ClientIP(req, nets); got != tc.want {
				t.Errorf("ClientIP(%q) = %q, want %q", tc.lines, got, tc.want)
			}
		})
	}

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	for name, lines := range map[string][]string{"X-Forwarded-Host": {"evil.example.com", "hub.example.com"}, "X-Forwarded-Proto": {"http", "https"}} {
		for _, line := range lines {
			req.Header.Add(name, line)
		}
	}
	if got := proxytrust.Host(req, nets); got != "hub.example.com" {
		t.Errorf("Host = %q, want the proxy's own line", got)
	}
	if got := proxytrust.Scheme(req, nets); got != "https" {
		t.Errorf("Scheme = %q, want the proxy's own line", got)
	}
}
