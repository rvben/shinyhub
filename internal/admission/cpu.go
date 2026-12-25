package admission

import (
	"context"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	gopscpu "github.com/shirou/gopsutil/v4/cpu"
)

const (
	cpuSampleWindow      = 200 * time.Millisecond
	cpuShortSampleWindow = 50 * time.Millisecond
	cpuRecentWindow      = 500 * time.Millisecond
	// cpuReadingInterval lets one of the last two readings always be old enough
	// to measure from and recent enough to count.
	cpuReadingInterval = cpuRecentWindow - cpuSampleWindow
)

// AvailableCPUCores measures current headroom over a bounded interval. The
// effective node budget is reduced by host pressure; a binding cgroup quota
// additionally budgets the actual CPU time consumed within that cgroup.
// Measurements that cannot prove headroom return an error, never idle capacity.
//
// The full interval is only waited out when it matters. At least ample cores,
// which the caller sets well above what it needs, also count when a less precise
// measurement shows them: one since a reading that KeepCPUReadings took a moment
// ago, or else a short sample. With a quota neither may be shorter than the full
// interval: a cgroup can use up its quota at the start of each period of 100 ms
// and then stands still, which looks idle for as long as the period lasts.
func AvailableCPUCores(ctx context.Context, cores, ample float64) (float64, error) {
	if cores <= 0 || math.IsNaN(cores) || math.IsInf(cores, 0) {
		return 0, fmt.Errorf("invalid CPU capacity")
	}
	start, err := readCPU(ctx)
	if err != nil {
		return 0, err
	}
	if ample <= cores {
		shortest := cpuShortSampleWindow
		if len(start.constraints) > 0 {
			shortest = cpuSampleWindow
		}
		if before, ok := recentCPUReading(start.at, shortest); ok {
			if available, err := cpuCoresBetween(before, start, cores); err == nil && available >= ample {
				return available, nil
			}
		}
		if shortest < cpuSampleWindow {
			if available, err := sampleCPUCores(ctx, start, shortest, cores); err == nil && available >= ample {
				return available, nil
			}
		}
	}
	return sampleCPUCores(ctx, start, cpuSampleWindow, cores)
}

// sampleCPUCores waits until window has passed since start and returns how many
// of cores were free in that time.
func sampleCPUCores(ctx context.Context, start cpuReading, window time.Duration, cores float64) (float64, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-time.After(time.Until(start.at.Add(window))):
	}
	end, err := readCPU(ctx)
	if err != nil {
		return 0, err
	}
	return cpuCoresBetween(start, end, cores)
}

// cpuCoresBetween returns how many of cores were free on average between two
// readings.
func cpuCoresBetween(before, after cpuReading, cores float64) (float64, error) {
	elapsed := after.at.Sub(before.at).Seconds()
	if len(after.constraints) != len(before.constraints) || elapsed <= 0 {
		return 0, fmt.Errorf("cgroup CPU constraints changed")
	}
	for _, c := range before.constraints {
		cores = math.Min(cores, c.cores)
	}
	busy := busyShare(before.host, after.host)
	if math.IsNaN(busy) {
		return 0, fmt.Errorf("host CPU reading is unavailable or invalid")
	}
	available := cores * (1 - busy)
	for path, first := range before.constraints {
		last, ok := after.constraints[path]
		if !ok || last.cores != first.cores || last.usage < first.usage {
			return 0, fmt.Errorf("cgroup CPU constraints changed or counter reset")
		}
		available = math.Min(available, math.Max(0, first.cores-(last.usage-first.usage)/elapsed))
	}
	return available, nil
}

// busyShare returns the part of the host's CPU time between two readings that
// was spent working, from 0 to 1, as gopsutil's cpu.Percent defines it.
func busyShare(before, after gopscpu.TimesStat) float64 {
	// Linux counts the time of guests in user and nice as well.
	busy := func(t gopscpu.TimesStat) float64 {
		return t.User + t.System + t.Nice + t.Irq + t.Softirq + t.Steal
	}
	worked := busy(after) - busy(before)
	total := worked + after.Idle + after.Iowait - before.Idle - before.Iowait
	if worked <= 0 {
		return 0
	}
	if total <= 0 {
		return 1
	}
	return math.Min(1, worked/total)
}

// cpuReading has the CPU time that the host and the cgroups with a quota had
// used at one moment.
type cpuReading struct {
	at          time.Time
	host        gopscpu.TimesStat
	constraints map[string]cpuConstraint
}

// cpuReadings has the last two readings of KeepCPUReadings, newest first.
var cpuReadings atomic.Pointer[[2]cpuReading]

// KeepCPUReadings reads the CPU counters at a steady interval until ctx is
// done, so that AvailableCPUCores can answer at once on a node with ample
// headroom. A reading that fails leaves the ones before it to become too old.
func KeepCPUReadings(ctx context.Context) {
	ticker := time.NewTicker(cpuReadingInterval)
	defer ticker.Stop()
	for {
		if reading, err := readCPU(ctx); err == nil {
			kept := [2]cpuReading{reading}
			if last := cpuReadings.Load(); last != nil {
				kept[1] = last[0]
			}
			cpuReadings.Store(&kept)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// recentCPUReading returns the newest kept reading from at least shortest
// before now, unless that is too long ago to say anything about now.
func recentCPUReading(now time.Time, shortest time.Duration) (cpuReading, bool) {
	if kept := cpuReadings.Load(); kept != nil {
		for _, r := range kept {
			if age := now.Sub(r.at); age >= shortest && age <= cpuRecentWindow {
				return r, true
			}
		}
	}
	return cpuReading{}, false
}

// readCPU is a seam for tests.
var readCPU = readSystemCPU

func readSystemCPU(ctx context.Context) (cpuReading, error) {
	constraints, err := readCPUConstraints()
	if err != nil {
		return cpuReading{}, err
	}
	host, err := gopscpu.TimesWithContext(ctx, false)
	if err != nil {
		return cpuReading{}, err
	}
	if len(host) != 1 {
		return cpuReading{}, fmt.Errorf("host CPU reading is unavailable or invalid")
	}
	return cpuReading{at: time.Now(), host: host[0], constraints: constraints}, nil
}

type cpuConstraint struct{ cores, usage float64 }

// EffectiveCPUCores clamps an accounting override to actual kernel quotas.
// An override can reduce an allocation; it cannot enlarge a service's quota.
func EffectiveCPUCores(cores float64) (float64, error) {
	constraints, err := readCPUConstraints()
	if err != nil {
		return 0, err
	}
	for _, c := range constraints {
		cores = math.Min(cores, c.cores)
	}
	return cores, nil
}
