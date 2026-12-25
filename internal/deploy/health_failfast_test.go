package deploy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A crashed process (dead endpoint) is detected via alive() and fails fast,
// rather than burning the full timeout polling a refused connection.
func TestWaitHealthyOrExit_FailsFastWhenProcessExited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // connection refused from here on - simulates a crashed app

	start := time.Now()
	err := waitHealthyOrExit(url, 30*time.Second, nil, func() bool { return false })
	elapsed := time.Since(start)

	if err == nil || !strings.Contains(err.Error(), "crashed on startup") {
		t.Fatalf("err = %v, want a crash error", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("took %v - should fail fast, not wait the 30s timeout", elapsed)
	}
}

func TestWaitHealthyOrExit_HealthyReturnsNil(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer srv.Close()
	if err := waitHealthyOrExit(srv.URL, 5*time.Second, nil, func() bool { return true }); err != nil {
		t.Fatalf("healthy endpoint: %v", err)
	}
}

// An alive-but-not-ready app (slow boot, 503) is NOT failed fast; it gets the
// full timeout, then times out with the timeout error (not the crash error).
func TestWaitHealthyOrExit_AliveButUnreadyTimesOut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer srv.Close()
	err := waitHealthyOrExit(srv.URL, 600*time.Millisecond, nil, func() bool { return true })
	if err == nil || !strings.Contains(err.Error(), "did not become healthy") {
		t.Fatalf("err = %v, want a timeout error", err)
	}
}

func TestWaitHealthyContract_RejectsFalsePositive404(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	err := waitHealthyContract(srv.URL, "/", 0, 350*time.Millisecond, nil, func() bool { return true })
	if err == nil || !strings.Contains(err.Error(), "last readiness status 404") {
		t.Fatalf("404 must not pass default readiness: %v", err)
	}
}

func TestWaitHealthyContract_CustomPathAndExactStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health/ready" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	if err := waitHealthyContract(srv.URL, "/health/ready", http.StatusNoContent, time.Second, nil, func() bool { return true }); err != nil {
		t.Fatalf("custom readiness failed: %v", err)
	}
}

// A booting app is noticed shortly after it becomes ready. The server answers
// 503 to the first four probes, then 200; a flat 200 ms pause between probes
// needs at least 800 ms, the paced schedule well under half of that.
func TestWaitHealthyContract_NoticesReadinessQuickly(t *testing.T) {
	var probes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if probes.Add(1) <= 4 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	start := time.Now()
	if err := waitHealthyContract(srv.URL, "/", 0, 10*time.Second, nil, func() bool { return true }); err != nil {
		t.Fatalf("healthy after four 503s: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 450*time.Millisecond {
		t.Fatalf("readiness noticed after %v; probes after the first failure must be spaced closely", elapsed)
	}
}

// Whenever an app becomes ready, the probe that finds it follows soon compared
// with the time the app itself took, and a slow boot is not hammered.
func TestHealthPollDelay_FollowsTheTimeWaited(t *testing.T) {
	var waited time.Duration
	probes := 0
	for waited < 10*time.Second {
		d := healthPollDelay(waited)
		if d < 20*time.Millisecond {
			t.Fatalf("pause of %v after %v, want at least 20ms", d, waited)
		}
		if limit := max(20*time.Millisecond, min(waited/8, 200*time.Millisecond)); d > limit {
			t.Fatalf("pause of %v after %v, want at most %v", d, waited, limit)
		}
		waited += d
		probes++
	}
	if probes > 100 {
		t.Errorf("%d probes in %v, want at most 100", probes, waited)
	}
	if d := healthPollDelay(time.Minute); d != 200*time.Millisecond {
		t.Errorf("pause after a minute = %v, want 200ms", d)
	}
}
