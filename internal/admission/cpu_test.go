package admission

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	gopscpu "github.com/shirou/gopsutil/v4/cpu"
)

func TestAvailableCPURejectsInvalidCapacity(t *testing.T) {
	for _, cores := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		if _, err := AvailableCPUCores(context.Background(), cores, cores/2); err == nil {
			t.Fatalf("invalid capacity %v admitted", cores)
		}
	}
}

func TestAvailableCPUHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := AvailableCPUCores(ctx, 4, 2); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled sample: %v", err)
	}
}

// A less precise measurement may only admit when it shows ample headroom.
// Everything else is decided by the full sample.
func TestAvailableCPUMeasuresOnlyAsLongAsNeeded(t *testing.T) {
	const cores = 4.0
	const short, full = cpuShortSampleWindow, cpuSampleWindow
	noReading := errors.New("no reading")
	type load struct {
		cores float64
		until time.Duration // since the start of the test
	}
	for _, tc := range []struct {
		name   string
		ample  float64
		before time.Duration // age of the kept reading, 0 for none
		loads  []load        // the last one stays
		fails  int           // the reading that fails, 1 for the first
		want   float64
		err    error
		took   time.Duration
	}{
		{name: "ample", ample: 2, loads: []load{{2, 0}}, want: 2, took: short},
		{name: "not ample", ample: 2, loads: []load{{2.5, short}, {3.5, 0}}, want: 0.75, took: full},
		{name: "ample only at first", ample: 2, loads: []load{{1, short}, {4, 0}}, want: 3, took: short},
		{name: "first reading fails", ample: 2, loads: []load{{1, 0}}, fails: 1, err: noReading},
		{name: "short sample fails", ample: 2, loads: []load{{1, 0}}, fails: 2, want: 3, took: full},
		{name: "full sample fails", ample: 2, loads: []load{{3, 0}}, fails: 3, err: noReading, took: full},
		{name: "more than the node has", ample: 5, loads: []load{{0, 0}}, want: 4, took: full},
		{name: "not a number", ample: math.NaN(), loads: []load{{0, 0}}, want: 4, took: full},

		{name: "ample since the kept reading", ample: 2, before: short, loads: []load{{1, 0}}, want: 3},
		{name: "ample since the oldest usable reading", ample: 2, before: cpuRecentWindow, loads: []load{{1, 0}}, want: 3},
		{name: "not ample since the kept reading", ample: 2, before: 100 * time.Millisecond, loads: []load{{4, 100 * time.Millisecond}, {1, 0}}, want: 3, took: short},
		{name: "never ample", ample: 2, before: short, loads: []load{{3, 0}}, want: 1, took: full},
		{name: "kept reading too recent", ample: 2, before: short - 1, loads: []load{{0, short - 1}, {2, 0}}, want: 2, took: short},
		{name: "kept reading too old", ample: 2, before: cpuRecentWindow + 1, loads: []load{{0, cpuRecentWindow + 1}, {2, 0}}, want: 2, took: short},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start, readings := time.Now(), 0
				readCPU = func(context.Context) (cpuReading, error) {
					if readings++; readings > 0 && readings == tc.fails {
						return cpuReading{}, noReading
					}
					var used, from float64
					now := time.Since(start).Seconds()
					for i, l := range tc.loads {
						until := min(now, l.until.Seconds())
						if i == len(tc.loads)-1 {
							until = now
						}
						used += l.cores * max(0, until-from)
						from = max(from, until)
					}
					return cpuReading{at: time.Now(), host: gopscpu.TimesStat{User: used, Idle: cores*now - used}}, nil
				}
				cpuReadings.Store(nil)
				t.Cleanup(func() { readCPU = readSystemCPU; cpuReadings.Store(nil) })
				if tc.before > 0 {
					readings = -1
					last, _ := readCPU(t.Context())
					cpuReadings.Store(&[2]cpuReading{last})
					time.Sleep(tc.before)
				}

				called := time.Now()
				got, err := AvailableCPUCores(t.Context(), cores, tc.ample)
				if math.Abs(got-tc.want) > 1e-6 || !errors.Is(err, tc.err) {
					t.Errorf("got %v, %v; want %v, %v", got, err, tc.want, tc.err)
				}
				if took := time.Since(called); took != tc.took {
					t.Errorf("measured for %v, want %v", took, tc.took)
				}
			})
		})
	}
}

// With readings kept, whether there is ample headroom is known at once at any
// moment after the first ones, also where a quota needs the full interval.
func TestAvailableCPUWithKeptReadings(t *testing.T) {
	for _, tc := range []struct {
		name        string
		quota       bool
		ample, want float64
		took        time.Duration
	}{
		{name: "ample", ample: 2, want: 6},
		{name: "not ample", ample: 7, want: 6, took: cpuSampleWindow},
		{name: "ample within the quota", quota: true, ample: 0.2, want: 0.25},
		{name: "not ample within the quota", quota: true, ample: 0.5, want: 0.25, took: cpuSampleWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				readCPU = func(context.Context) (cpuReading, error) {
					now := time.Since(start).Seconds()
					r := cpuReading{at: time.Now(), host: gopscpu.TimesStat{User: 2 * now, Idle: 6 * now}}
					if tc.quota {
						r.constraints = map[string]cpuConstraint{"service": {cores: 2, usage: 1.75 * now}}
					}
					return r, nil
				}
				cpuReadings.Store(nil)
				t.Cleanup(func() { readCPU = readSystemCPU; cpuReadings.Store(nil) })
				ctx, stop := context.WithCancel(t.Context())
				go KeepCPUReadings(ctx)
				time.Sleep(cpuSampleWindow)
				for at := time.Duration(0); at < 2*cpuReadingInterval; at += 7 * time.Millisecond {
					called := time.Now()
					if got, err := AvailableCPUCores(t.Context(), 8, tc.ample); err != nil || math.Abs(got-tc.want) > 1e-6 {
						t.Errorf("%v: got %v, %v; want %v", at, got, err, tc.want)
					}
					if took := time.Since(called); took != tc.took {
						t.Errorf("%v: measured for %v, want %v", at, took, tc.took)
					}
					time.Sleep(7 * time.Millisecond)
				}
				stop()
				synctest.Wait()
			})
		})
	}
}

// A reader that stopped, or cannot read any more, must not vouch for a host
// that has become busy since.
func TestAvailableCPUIgnoresKeptReadingsThatStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var broken atomic.Bool
		readCPU = func(context.Context) (cpuReading, error) {
			if broken.Load() {
				return cpuReading{}, errors.New("no reading")
			}
			now := time.Since(start).Seconds()
			busy := max(0, now-10)
			return cpuReading{at: time.Now(), host: gopscpu.TimesStat{User: 4 * busy, Idle: 4 * (now - busy)}}, nil
		}
		cpuReadings.Store(nil)
		t.Cleanup(func() { readCPU = readSystemCPU; cpuReadings.Store(nil) })
		ctx, stop := context.WithCancel(t.Context())
		go KeepCPUReadings(ctx)
		time.Sleep(9 * time.Second)
		synctest.Wait()
		broken.Store(true)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		broken.Store(false)
		stop()
		synctest.Wait()
		if got, err := AvailableCPUCores(t.Context(), 4, 2); err != nil || got > 1e-6 {
			t.Errorf("got %v, %v; want 0 on a busy host", got, err)
		}
	})
}

// Eight busy threads use up a quota of two cores in the first quarter of each
// period and are held back for the rest of it. No moment to measure may make
// that look like headroom.
func TestAvailableCPUSeesThrottledQuota(t *testing.T) {
	const period = 100 * time.Millisecond
	for at := time.Duration(0); at < period; at += 5 * time.Millisecond {
		for _, before := range []time.Duration{0, 60 * time.Millisecond, 290 * time.Millisecond} {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				readCPU = func(context.Context) (cpuReading, error) {
					now := time.Since(start)
					used := 0.2*float64(now/period) + min(0.2, 8*(now%period).Seconds())
					return cpuReading{at: time.Now(), host: gopscpu.TimesStat{User: used, Idle: 8*now.Seconds() - used},
						constraints: map[string]cpuConstraint{"service": {cores: 2, usage: used}}}, nil
				}
				cpuReadings.Store(nil)
				t.Cleanup(func() { readCPU = readSystemCPU; cpuReadings.Store(nil) })
				time.Sleep(at)
				if before > 0 {
					last, _ := readCPU(t.Context())
					cpuReadings.Store(&[2]cpuReading{last})
					time.Sleep(before)
				}
				if got, err := AvailableCPUCores(t.Context(), 8, 1); err != nil || math.Abs(got) > 1e-6 {
					t.Errorf("%v into a period, kept reading of %v ago: got %v, %v; want 0", at, before, got, err)
				}
			})
		}
	}
}

func TestBusyShare(t *testing.T) {
	// Counters that go back or stand still are what container runtimes report
	// at times.
	before := gopscpu.TimesStat{User: 10, System: 5, Nice: 1, Irq: 1, Softirq: 1, Steal: 1, Idle: 100, Iowait: 3}
	for _, tc := range []struct {
		name  string
		after gopscpu.TimesStat
		want  float64
	}{
		{"quarter", gopscpu.TimesStat{User: 11, System: 6, Nice: 2, Irq: 2, Softirq: 2, Steal: 2, Idle: 117, Iowait: 4}, 0.25},
		{"idle", gopscpu.TimesStat{User: 10, System: 5, Nice: 1, Irq: 1, Softirq: 1, Steal: 1, Idle: 101, Iowait: 3}, 0},
		{"standing still", before, 0},
		{"work goes back", gopscpu.TimesStat{User: 9, System: 5, Nice: 1, Irq: 1, Softirq: 1, Steal: 1, Idle: 101, Iowait: 3}, 0},
		{"idle goes back", gopscpu.TimesStat{User: 11, System: 5, Nice: 1, Irq: 1, Softirq: 1, Steal: 1, Idle: 98, Iowait: 3}, 1},
	} {
		if got := busyShare(before, tc.after); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
