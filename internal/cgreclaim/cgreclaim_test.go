package cgreclaim

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestEnoughFreed(t *testing.T) {
	cases := []struct {
		name string
		pre  uint64
		post uint64
		frac float64
		want bool
	}{
		{"full reclaim", 1000, 50, 0.8, true},
		{"exactly at threshold", 1000, 200, 0.8, true},  // freed = 0.80
		{"just below threshold", 1000, 201, 0.8, false}, // freed = 0.799
		{"partial 75pct below 80", 4_000_000_000, 1_000_000_000, 0.8, false},
		{"zero pre-RSS", 0, 0, 0.8, false},
		{"grew during freeze", 1000, 1200, 0.8, false},
		{"no change", 1000, 1000, 0.8, false},
		{"lenient threshold", 1000, 400, 0.5, true}, // freed = 0.60
	}
	for _, c := range cases {
		if got := enoughFreed(c.pre, c.post, c.frac); got != c.want {
			t.Errorf("%s: enoughFreed(%d,%d,%.2f) = %v, want %v", c.name, c.pre, c.post, c.frac, got, c.want)
		}
	}
}

// fakeCgroup answers untilFreed the way a kernel does: every request puts
// pages on their way to swap, and they stay charged to RAM until a later pass.
type fakeCgroup struct {
	readings []Memory // one per read; the last one repeats
	reads    int
	requests []uint64
}

func (c *fakeCgroup) read() (Memory, error) {
	m := c.readings[min(c.reads, len(c.readings)-1)]
	c.reads++
	return m, nil
}

func (c *fakeCgroup) reclaim(n uint64) error {
	c.requests = append(c.requests, n)
	return nil
}

func TestUntilFreed(t *testing.T) {
	const mb = 1 << 20
	cases := []struct {
		name     string
		readings []Memory
		want     bool
		requests int
	}{
		// Measured on a 129 MB Shiny app: a third of the memory was still being
		// written to swap when the first request returned.
		{"memory still on its way to swap", []Memory{{129 * mb, 0}, {44 * mb, 85 * mb}, {47 * mb, 82 * mb}, {12 * mb, 99 * mb}}, true, 3},
		{"freed at once", []Memory{{129 * mb, 0}, {12 * mb, 99 * mb}}, true, 1},
		// Woken and barely used: 80% of 15 MB cannot be reclaimed, but 87% of the
		// app was out of RAM before the freeze began.
		{"most of it in swap already", []Memory{{15 * mb, 99 * mb}, {14 * mb, 99 * mb}}, true, 1},
		{"no more in RAM than a freeze leaves there", []Memory{{9 * mb, 99 * mb}}, true, 0},
		{"just below the bar", []Memory{{100 * mb, 0}, {21 * mb, 79 * mb}}, false, 21},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cg := &fakeCgroup{readings: c.readings}
				before, after, freed, err := untilFreed(0.8, cg.read, cg.reclaim)
				if err != nil || freed != c.want {
					t.Fatalf("freed = %v, %v, want %v", freed, err, c.want)
				}
				if before != c.readings[0] || after != c.readings[len(c.readings)-1] {
					t.Errorf("before, after = %v, %v, want the first and last reading", before, after)
				}
				if len(cg.requests) != c.requests {
					t.Errorf("reclaim requests = %d, want %d", len(cg.requests), c.requests)
				}
			})
		})
	}
}

// Every pass asks for what is above half of the share that may stay in RAM. Asking
// for more evicts the pages the app's next request needs.
func TestUntilFreed_LeavesRecentPagesInRAM(t *testing.T) {
	for _, c := range []struct {
		minFraction float64
		want        []uint64
	}{{0.8, []uint64{900, 300}}, {0.5, []uint64{750}}, {1, []uint64{1000, 400}}} {
		cg := &fakeCgroup{readings: []Memory{{RAM: 1000}, {RAM: 400, Swap: 600}, {RAM: 0, Swap: 1000}}}
		if _, _, freed, err := untilFreed(c.minFraction, cg.read, cg.reclaim); !freed || err != nil {
			t.Fatalf("min fraction %v: freed = %v, %v", c.minFraction, freed, err)
		}
		// The share is a floating point product, so allow a byte of rounding.
		if !slices.EqualFunc(cg.requests, c.want, func(got, want uint64) bool { return got-want+1 <= 2 }) {
			t.Errorf("min fraction %v: requests = %v, want %v", c.minFraction, cg.requests, c.want)
		}
	}
}

// A host without free swap must not hold a frozen app for long before it is
// stopped, and memory that keeps shrinking slowly must not hold it forever.
func TestUntilFreed_GivesUp(t *testing.T) {
	const mb = 1 << 20
	shrinking := make([]Memory, 1000)
	for i := range shrinking {
		shrinking[i].RAM = uint64(2000-i) * mb
	}
	for _, c := range []struct {
		name     string
		readings []Memory
		limit    time.Duration
	}{
		{"no swap", []Memory{{129 * mb, 0}, {105 * mb, 0}}, stallLimit},
		{"slow swap", shrinking, timeLimit},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cg := &fakeCgroup{readings: c.readings}
				start := time.Now()
				_, _, freed, err := untilFreed(0.8, cg.read, cg.reclaim)
				if freed || err != nil {
					t.Fatalf("freed = %v, %v, want not freed", freed, err)
				}
				if took := time.Since(start); took < c.limit || took > c.limit+2*retryDelay {
					t.Errorf("gave up after %v, want %v", took, c.limit)
				}
			})
		})
	}
}

func TestUntilFreed_Errors(t *testing.T) {
	boom := errors.New("boom")
	ok := func() (Memory, error) { return Memory{RAM: 100}, nil }
	if _, _, freed, err := untilFreed(0.8, func() (Memory, error) { return Memory{}, boom }, func(uint64) error { return nil }); freed || !errors.Is(err, boom) {
		t.Errorf("unreadable memory: freed = %v, err = %v", freed, err)
	}
	if _, _, freed, err := untilFreed(0.8, ok, func(uint64) error { return boom }); freed || !errors.Is(err, boom) {
		t.Errorf("refused reclaim: freed = %v, err = %v", freed, err)
	}
}

func TestRead(t *testing.T) {
	const stat = "anon 2297856\nswapcached_total 7\nswapcached 100\npgmajfault 3\n"
	cases := []struct {
		name  string
		files map[string]string
		want  Memory
		err   bool
	}{
		// 100 of the 900 bytes in swap are in RAM as well.
		{"RAM and swap", map[string]string{"memory.current": "500\n", "memory.swap.current": "900\n", "memory.stat": stat}, Memory{RAM: 500, Swap: 800}, false},
		{"swap not accounted", map[string]string{"memory.current": "500\n"}, Memory{RAM: 500}, false},
		{"no swapcached figure", map[string]string{"memory.current": "500\n", "memory.swap.current": "900\n", "memory.stat": "anon 1\n"}, Memory{}, true},
		{"cgroup is gone", nil, Memory{}, true},
		{"unreadable figure", map[string]string{"memory.current": "max\n"}, Memory{}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range c.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			got, err := Read(dir)
			if got != c.want || (err != nil) != c.err {
				t.Errorf("Read = %+v, %v, want %+v, error %v", got, err, c.want, c.err)
			}
		})
	}
}

// A kernel older than 5.19 has no memory.reclaim. That is an error, not a cgroup
// whose memory would not shrink.
func TestUntilFreed_NoReclaimFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "memory.current"), []byte("500\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, freed, err := UntilFreed(dir, 0.8); freed || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("UntilFreed = %v, %v, want not freed and ErrNotExist", freed, err)
	}
}
