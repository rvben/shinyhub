package worker

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// selfSignedCert builds a throwaway certificate with the given validity window.
// The rotating provider only inspects NotBefore/NotAfter, so a self-signed cert
// is sufficient to exercise its re-mint timing without a CA.
func selfSignedCert(t *testing.T, notBefore, notAfter time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "test"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func serialOf(t *testing.T, c *tls.Certificate) string {
	t.Helper()
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return leaf.SerialNumber.String()
}

// TestRotatingClientCert_ReMintsWhenPastHalfLife verifies the control plane's
// client cert provider mints once eagerly, reuses the cert while it is fresh,
// and re-mints a new one once the current cert passes its half-life - so the
// control plane never presents an expired cert when dialing workers.
func TestRotatingClientCert_ReMintsWhenPastHalfLife(t *testing.T) {
	checkRotation(t, func(p *rotatingCert) (*tls.Certificate, error) {
		return p.getClientCertificate(nil)
	})
}

// X.509 validity times have whole-second precision. A two-second certificate
// minted near a second boundary can reach half-life before the first read.
// Advance a virtual clock across the exact boundary for both TLS callbacks.
func checkRotation(t *testing.T, get func(*rotatingCert) (*tls.Certificate, error)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		// Mint 1 ms before the next whole second. The encoded validity
		// interval starts at the beginning of this second.
		time.Sleep(time.Second - time.Millisecond)
		calls := 0
		p, err := newRotatingCert(func() (tls.Certificate, error) {
			calls++
			now := time.Now()
			return selfSignedCert(t, now, now.Add(2*time.Second)), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Fatalf("expected 1 eager mint, got %d", calls)
		}

		time.Sleep(time.Millisecond - time.Nanosecond)
		first, err := get(p)
		if err != nil {
			t.Fatalf("before half-life: %v", err)
		}
		if calls != 1 {
			t.Fatalf("re-minted before half-life (calls=%d)", calls)
		}
		firstSerial := serialOf(t, first)

		time.Sleep(time.Nanosecond)
		second, err := get(p)
		if err != nil {
			t.Fatalf("at half-life: %v", err)
		}
		if calls != 2 {
			t.Fatalf("did not re-mint at half-life (calls=%d)", calls)
		}
		if serialOf(t, second) == firstSerial {
			t.Fatal("provider returned the stale cert after re-mint")
		}
	})
}

// TestRotatingCert_ConcurrentReadDuringRotation runs many concurrent handshakes
// (current() callers) against a provider whose cert is always past half-life, so
// every call re-mints. The certificate the TLS stack reads must be stable for
// the duration of the handshake: returning a pointer to the provider's own field
// lets a concurrent re-mint overwrite the struct mid-read. Run under -race, this
// fails when current() shares the live field and passes when it returns a copy.
func TestRotatingCert_ConcurrentReadDuringRotation(t *testing.T) {
	// Pre-build certs on the test goroutine (selfSignedCert calls t.Fatalf, which
	// is illegal off the test goroutine). Each is already past half-life, so every
	// current() call triggers a refresh that overwrites the held cert.
	pool := make([]tls.Certificate, 8)
	for i := range pool {
		now := time.Now()
		pool[i] = selfSignedCert(t, now.Add(-2*time.Hour), now.Add(time.Hour))
	}
	var idx int64
	mint := func() (tls.Certificate, error) {
		n := atomic.AddInt64(&idx, 1)
		return pool[n%int64(len(pool))], nil
	}

	p, err := newRotatingCert(mint)
	if err != nil {
		t.Fatalf("new rotating cert: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 400; j++ {
				c, err := p.current()
				if err != nil {
					t.Errorf("current: %v", err)
					return
				}
				// Read the fields the TLS stack reads during a handshake; these
				// must not be mutated by a concurrent re-mint.
				if len(c.Certificate) == 0 || c.PrivateKey == nil {
					t.Errorf("torn certificate: %d chains, key=%v", len(c.Certificate), c.PrivateKey)
				}
			}
		}()
	}
	wg.Wait()
}
