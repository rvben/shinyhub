package jobs

import (
	"context"
	"time"
)

// RunSpanCount reports how many schedule.run spans are still open, reading the
// manager's real per-run map so leak checks observe production state.
func RunSpanCount(m *Manager) int {
	n := 0
	m.runSpans.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

// SetProducerCheckBudget replaces the environment check's build budget for
// the duration of a test.
func SetProducerCheckBudget(t interface{ Cleanup(func()) }, d time.Duration) {
	producerCheckBudget = func(time.Duration) time.Duration { return d }
	t.Cleanup(func() { producerCheckBudget = nil })
}

// SetManualAdmissionBudget replaces how long a manual run waits for a busy
// schedule for the duration of a test.
func SetManualAdmissionBudget(t interface{ Cleanup(func()) }, d time.Duration) {
	previous := manualAdmissionBudget
	manualAdmissionBudget = d
	t.Cleanup(func() { manualAdmissionBudget = previous })
}

// SetSeedUVCache replaces how the packages the app's builds fetched reach a
// bundle's uv cache for the duration of a test.
func SetSeedUVCache(t interface{ Cleanup(func()) }, seed func(ctx context.Context, bundleDir string) bool) {
	previous := seedUVCache
	seedUVCache = seed
	t.Cleanup(func() { seedUVCache = previous })
}
