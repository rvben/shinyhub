// Package autoscale provides a provider-agnostic replica autoscale controller.
// It evaluates each opted-in app's session saturation on a fixed interval and
// drives the incremental scale primitives to converge the replica count on a
// target average sessions-per-replica, within the app's configured bounds and
// the runtime ceiling. It never scales worker hosts and never touches apps that
// have not opted in.
package autoscale

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/proxy"
)

// Lister returns actionable autoscale apps and their replica lifecycle intent.
type Lister interface {
	ListAutoscaleApps() ([]*db.App, error)
	ListReplicas(appID int64) ([]*db.Replica, error)
}

// Signal is the proxy-level saturation signal: per-replica active session
// counts and the rolling pool-saturated rejection rollup.
type Signal interface {
	ReplicaSessionCounts(slug string) []int64
	RejectsByReason(slug string, d time.Duration) map[proxy.RejectReason]uint64
}

// Scaler rechecks the observed app's identity, policy and replica count
// under the deploy lock before each step.
type Scaler interface {
	// ScaleUp returns zero for no change or the resulting replica count.
	// Restoring parked slots preserves that count, even on partial success.
	ScaleUp(observed *db.App) (int, error)
	// Both downscale operations return true only after removing one slot.
	ScaleDown(observed *db.App, grace time.Duration) (bool, error)
	// RetireWarmReplica also rechecks the count and parked state of the
	// trailing slot so it cannot remove an expanded worker.
	RetireWarmReplica(observed *db.App) (bool, error)
}

// Config holds the controller's resolved runtime settings.
type Config struct {
	// ScanInterval is how often the controller evaluates opted-in apps.
	ScanInterval time.Duration
	// Cooldown is the minimum time between successive scale actions on one app.
	Cooldown time.Duration
	// DrainGrace bounds how long ScaleDown waits for sessions to finish.
	DrainGrace time.Duration
	// RejectWindow is the look-back window for the pool-saturated reject signal.
	RejectWindow time.Duration
	// DefaultTarget is the fallback target fraction when an app's own target is 0.
	DefaultTarget float64
	// DefaultCap is the fallback per-replica session cap when an app's own cap is 0.
	DefaultCap int
	// RuntimeMax is the runtime-wide replica ceiling.
	RuntimeMax int
}

// CooldownStore uses the same database clock for both the scan and the
// write after a successful step. A scan can span many boots and drains.
type CooldownStore interface {
	NowEpoch() (int64, error)
	MarkAppAutoscaled(appID int64) error
}

// Controller evaluates and converges replica counts. Its internal state is owned
// solely by the Run loop goroutine, so it needs no lock. The per-app cooldown is
// persisted (apps.last_autoscale_at, read via the app list each tick) so it
// survives process restart and failover, rather than living in process memory.
type Controller struct {
	cfg      Config
	lister   Lister
	signal   Signal
	scaler   Scaler
	recorder AuditRecorder // records scale events to the audit log
	cooldown CooldownStore // persists the per-app cooldown timestamp
	log      *slog.Logger
	metrics  AutoscaleMetrics // nil until SetMetrics is called
}

// New builds a controller. log may be nil, in which case the default logger is
// used.
func New(cfg Config, lister Lister, signal Signal, scaler Scaler, recorder AuditRecorder, cooldown CooldownStore, log *slog.Logger) *Controller {
	if log == nil {
		log = slog.Default()
	}
	return &Controller{
		cfg:      cfg,
		lister:   lister,
		signal:   signal,
		scaler:   scaler,
		recorder: recorder,
		cooldown: cooldown,
		log:      log,
	}
}

// Run evaluates opted-in apps every ScanInterval until ctx is cancelled. Each
// tick reads the current time from the DB clock so the cooldown is measured
// against the same clock that stamped the last action, regardless of which
// instance is active. A DB-clock read failure skips the tick (the DB is the same
// one ListAutoscaleApps needs, so it would fail too).
func (c *Controller) Run(ctx context.Context) {
	t := time.NewTicker(c.cfg.ScanInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			epoch, err := c.cooldown.NowEpoch()
			if err != nil {
				c.log.Error("autoscale: read db clock", "err", err)
				continue
			}
			c.reconcile(time.Unix(epoch, 0))
		}
	}
}

// reconcile evaluates every opted-in app once.
func (c *Controller) reconcile(now time.Time) {
	apps, err := c.lister.ListAutoscaleApps()
	if err != nil {
		c.log.Error("autoscale: list apps", "err", err)
		return
	}
	for _, a := range apps {
		c.reconcileApp(a, now)
	}
}

// cooldownSeconds rounds a cooldown duration UP to whole seconds - the resolution
// of the persisted epoch-second timestamp the cooldown is measured against. A
// positive cooldown therefore always yields at least 1s and is never silently
// disabled by truncation; a zero or negative cooldown yields 0 (no throttle).
func cooldownSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return 1 + int64((d-1)/time.Second)
}

// reconcileApp evaluates one app and takes at most one scaling decision.
func (c *Controller) reconcileApp(a *db.App, now time.Time) {
	// Defence in depth against a row that was flagged enabled without the bounds
	// the API enforces on enable: a zero max would clamp every decision to one
	// replica and scale a healthy pool down. Such a row is a misconfiguration,
	// so hold rather than act on it.
	if a.AutoscaleMinReplicas < 1 || a.AutoscaleMaxReplicas < a.AutoscaleMinReplicas {
		c.log.Warn("autoscale: app has invalid bounds, skipping",
			"slug", a.Slug, "min", a.AutoscaleMinReplicas, "max", a.AutoscaleMaxReplicas)
		return
	}

	counts := c.signal.ReplicaSessionCounts(a.Slug)
	if len(counts) == 0 {
		// The proxy has no pool registered for this app, or the pool is empty;
		// either way there is no usable saturation signal, so do not act.
		return
	}
	// A nil slot (-1) or fewer registered slots than the desired count means the
	// pool may be degraded, or intentionally warm-parked. Track this so we can
	// withhold scale-down: ScaleDown removes the highest index and could stop the
	// last healthy replica before the missing slot heals.
	poolDegraded := len(counts) < a.Replicas
	var total int64
	for _, n := range counts {
		if n < 0 {
			poolDegraded = true
			continue
		}
		total += n
	}

	sessionCap := a.MaxSessionsPerReplica
	if sessionCap <= 0 {
		sessionCap = c.cfg.DefaultCap
	}
	target := a.AutoscaleTarget
	if target <= 0 {
		target = c.cfg.DefaultTarget
	}
	saturated := c.signal.RejectsByReason(a.Slug, c.cfg.RejectWindow)[proxy.ReasonPoolSaturated] > 0

	desired, reason := desiredReplicas(scaleInput{
		activeSessions: total,
		current:        a.Replicas,
		cap:            sessionCap,
		target:         target,
		min:            a.AutoscaleMinReplicas,
		minWarm:        a.MinWarmReplicas,
		max:            a.AutoscaleMaxReplicas,
		runtimeMax:     c.cfg.RuntimeMax,
		saturated:      saturated,
	})
	if desired == a.Replicas {
		return
	}
	// Cooldown is the persisted apps.last_autoscale_at (DB-clock epoch seconds;
	// 0 = never), read from the per-tick app list, so it survives restart and
	// failover. Both now and the stored value come from the DB clock (see Run), so
	// the elapsed comparison is skew-free across instances. Resolution is whole
	// seconds (the stored value is epoch seconds); the configured cooldown is
	// rounded UP, so a positive cooldown is always at least 1s and never silently
	// disabled. Sub-second cooldowns are not meaningful here - the controller acts
	// at most once per ScanInterval, which is far coarser than a second.
	if a.LastAutoscaleAt != 0 && now.Unix()-a.LastAutoscaleAt < cooldownSeconds(c.cfg.Cooldown) {
		return
	}

	var replicasAfter int
	action, direction := ActionScaleUp, "up"
	if desired > a.Replicas {
		replicasAfter = c.scaleUp(a, desired)
		if replicasAfter == 0 {
			return
		}
	} else {
		// Never remove capacity from a degraded pool: defer to the self-healer,
		// which is restoring the missing slot, and let autoscale resume scaling
		// down only once the pool reports a full, healthy set. Warm-parked
		// slots are intentionally absent and can be retired without waking them.
		if poolDegraded && !c.missingSlotsAreWarm(a, counts) {
			return
		}
		// Scale down conservatively: one replica per tick, so a graceful drain
		// completes and the signal is re-measured before removing the next.
		var ok bool
		var err error
		if poolDegraded {
			ok, err = c.scaler.RetireWarmReplica(a)
		} else {
			ok, err = c.scaler.ScaleDown(a, c.cfg.DrainGrace)
		}
		if err != nil {
			c.log.Error("autoscale: scale down", "slug", a.Slug, "err", err)
			return
		}
		if !ok {
			return
		}
		replicasAfter = a.Replicas - 1
		action, direction = ActionScaleDown, "down"
		c.armCooldown(a)
		c.log.Info("autoscale: scaled down", "slug", a.Slug, "from", a.Replicas, "to", replicasAfter, "toward", desired)
	}
	// "to" is the scan's target. Record the last committed step separately
	// because another resize can win the lock before the audit write.
	c.recorder.LogAuditEvent(db.AuditEventParams{
		Action:       action,
		ResourceType: "app",
		ResourceID:   a.Slug,
		Detail: db.AuditDetail(map[string]any{
			"from":           a.Replicas,
			"to":             desired,
			"replicas_after": replicasAfter,
			"reason":         reason,
			"sessions":       total,
			"target":         target,
		}),
	})
	if c.metrics != nil {
		c.metrics.RecordAutoscaleScale(direction)
	}
}

// missingSlotsAreWarm distinguishes intentional parking from missing capacity.
// Only stopped/suspended rows with warm intent excuse an absent signal; warm
// intent alone cannot hide an in-progress or failed lifecycle transition.
func (c *Controller) missingSlotsAreWarm(a *db.App, counts []int64) bool {
	rows, err := c.lister.ListReplicas(a.ID)
	if err != nil {
		c.log.Warn("autoscale: read warm replica state", "slug", a.Slug, "err", err)
		return false
	}
	return PoolReadyForScaleDown(counts, a.Replicas, rows)
}

// PoolReadyForScaleDown requires a usable signal for every desired slot, except
// replicas confirmed stopped or suspended with warm intent. Callers must recheck
// under the scale lock before retiring a parked replica.
func PoolReadyForScaleDown(counts []int64, replicas int, rows []*db.Replica) bool {
	if len(counts) == 0 {
		return false
	}
	parked := make(map[int]bool, len(rows))
	for _, r := range rows {
		if r.DesiredState == db.ReplicaDesiredWarm && (r.Status == "stopped" || r.Status == "suspended") {
			parked[r.Index] = true
		}
	}
	for i := 0; i < max(replicas, len(counts)); i++ {
		if (i >= len(counts) || counts[i] < 0) && !parked[i] {
			return false
		}
	}
	return true
}

// Stamp each successful step immediately. This protects a partially
// completed scale-up on failover and gives the last boot a full cooldown.
// A refused step leaves the previous timestamp intact.
func (c *Controller) armCooldown(a *db.App) {
	if err := c.cooldown.MarkAppAutoscaled(a.ID); err != nil {
		c.log.Error("autoscale: persist cooldown", "slug", a.Slug, "err", err)
	}
}

// scaleUp returns the last committed replica count, or zero if no step succeeded.
func (c *Controller) scaleUp(a *db.App, desired int) int {
	slug := a.Slug
	// Keep the scan's original count for the audit event. Only our own
	// committed steps may advance the expected size between lock acquisitions.
	expected := *a
	// One step may restore all parked slots without growing the pool.
	// Bound the extra work even if another operation keeps parking them.
	maxSteps := desired - a.Replicas + 1
	steps := 0
	for steps < maxSteps && expected.Replicas < desired {
		size, err := c.scaler.ScaleUp(&expected)
		if size > 0 {
			expected.Replicas = size
			c.armCooldown(a)
			steps++
		}
		if err != nil {
			if errors.Is(err, proxy.ErrStartupMemory) {
				c.log.Info("autoscale: scale up deferred", "slug", slug, "reason", "memory-pressure")
			} else {
				c.log.Error("autoscale: scale up", "slug", slug, "err", err)
			}
			break
		}
		if size <= 0 {
			break
		}
	}
	if steps == 0 {
		return 0
	}
	c.log.Info("autoscale: scaled up", "slug", slug, "steps", steps, "from", a.Replicas, "to", expected.Replicas)
	return expected.Replicas
}
