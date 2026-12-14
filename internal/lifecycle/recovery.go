package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	gops "github.com/shirou/gopsutil/v4/process"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/fargate"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
)

// ReconcileInflightDeployments fails any deployment still in 'pending' at
// startup. A pending row normally falls back to the last good deployment. If
// its producer barrier was entered, however, shared data may already belong to
// the candidate; the app is durably failed before the row is failed so prior
// consumers can never be recovered against possibly incompatible data.
//
// Any persistence error is returned and startup must retry this function before
// process recovery or background reconcilers are started.
func ReconcileInflightDeployments(store *db.Store) error {
	inflight, err := store.ListInflightDeployments()
	if err != nil {
		return fmt.Errorf("deploy reconcile: list inflight deployments: %w", err)
	}
	for _, d := range inflight {
		serving, err := store.IsServingActivationDeployment(d.ID)
		if err != nil {
			return err
		}
		if serving {
			if err := store.FailDeploymentWithReason(d.ID, "server interrupted serving activation"); err != nil {
				return err
			}
			continue
		}
		if _, err := store.RestoreDeploymentPriorScheduleSnapshot(d.ID, d.AppID); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				reason := "server interrupted a deployment created before prior schedule snapshots were supported; app left stopped because its declaration provenance is unknown"
				if qerr := store.QuarantineAndFailDeployment(d.ID, reason); qerr != nil {
					return fmt.Errorf("deploy reconcile: quarantine legacy deployment %d: %w", d.ID, qerr)
				}
				slog.Warn("deploy reconcile: quarantined interrupted legacy deployment with unknown declarations",
					"id", d.ID, "app_id", d.AppID, "version", d.Version)
				continue
			}
			return fmt.Errorf("deploy reconcile: restore prior declarations for deployment %d: %w", d.ID, err)
		}
		if d.ProducerBarrierEntered {
			if err := store.QuarantineAndFailDeployment(d.ID, "server interrupted after candidate compatibility barrier; app left stopped because shared data may be incompatible with the previous deployment"); err != nil {
				return fmt.Errorf("deploy reconcile: fail producer-published deployment %d: %w", d.ID, err)
			}
			slog.Warn("deploy reconcile: quarantined interrupted producer deployment",
				"id", d.ID, "app_id", d.AppID, "version", d.Version)
			continue
		}
		if err := store.FailInterruptedDeployment(d.ID); err != nil {
			return fmt.Errorf("deploy reconcile: fail interrupted deployment %d: %w", d.ID, err)
		}
		slog.Warn("deploy reconcile: failed interrupted deployment", "id", d.ID, "app_id", d.AppID, "version", d.Version)
	}
	if err := store.EnforceCompatibilityQuarantines(); err != nil {
		return fmt.Errorf("deploy reconcile: %w", err)
	}
	return nil
}

// validateNativeProcess confirms a recorded PID is still this app's replica
// and is serving on the recorded port before the proxy is wired to it.
//
// A bare "is the PID alive" check is not enough: after a host reboot or a
// crash the PID may have been reused by an unrelated process, and the
// recorded port row may be stale. Either case would make the proxy forward
// /app/<slug>/ to whatever now answers there.
//
// On Linux (the production target) the process working directory is read
// from /proc/<pid>/cwd and must equal the app's active bundle dir — an
// unrelated reused PID will not be running there. If the working directory
// cannot be read, validation fails closed: a live port is not enough evidence
// to signal or route a PID that may have been reused by another process.
func validateNativeProcess(pid, port int, bundleDir string) error {
	if err := validateNativeProcessIdentity(pid, bundleDir); err != nil {
		return err
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, 750*time.Millisecond)
	if err != nil {
		return fmt.Errorf("port %d not accepting connections: %w", port, err)
	}
	_ = conn.Close()
	return nil
}

// validateNativeProcessIdentity proves that pid belongs to the active bundle
// without requiring its HTTP port to be ready. Activation recovery uses this
// for a process persisted during the pre-health window. Ordinary legacy
// recovery permits a PID-only fallback when no deployment bundle is available;
// destructive activation cleanup checks for a concrete bundle before calling
// this helper and otherwise quarantines a live PID.
func validateNativeProcessIdentity(pid int, bundleDir string) error {
	p, err := gops.NewProcess(int32(pid))
	if err != nil {
		return fmt.Errorf("pid %d not found: %w", pid, err)
	}
	if bundleDir != "" {
		return validateNativeProcessCWD(pid, bundleDir, p.Cwd)
	}
	return nil
}

func validateNativeProcessCWD(pid int, bundleDir string, readCWD func() (string, error)) error {
	cwd, err := readCWD()
	if err != nil {
		return fmt.Errorf("read pid %d cwd: %w", pid, err)
	}
	// Normalize both sides with EvalSymlinks before comparing. On macOS /tmp is
	// a symlink to /private/tmp; fall back to absolute paths when a target was
	// deleted during recovery.
	want, _ := filepath.Abs(bundleDir)
	got, _ := filepath.Abs(cwd)
	if rw, err := filepath.EvalSymlinks(want); err == nil {
		want = rw
	}
	if rg, err := filepath.EvalSymlinks(got); err == nil {
		got = rg
	}
	if want != got {
		return fmt.Errorf("pid %d cwd %q does not match bundle %q (pid reuse?)", pid, got, want)
	}
	return nil
}

// activeBundleDir returns the bundle directory of the app's most recent
// deployment, or "" with a nil error if the app genuinely has no deployment
// yet. A lookup error is returned rather than swallowed: a caller that turned
// it into "" would make validateNativeProcessIdentity skip its cwd check and
// adopt a reused PID on port evidence alone, and would make
// reAdoptFrozenWarmReplica fail closed and rewrite a still-SIGSTOPped
// frozen-warm row to stopped. See PrepareRecovery, which resolves this for
// every app before recovery is allowed to mutate anything.
func activeBundleDir(store *db.Store, appID int64) (string, error) {
	dep, err := store.GetServingDeployment(appID)
	if errors.Is(err, db.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return dep.BundleDir, nil
}

// RecoveryInputs is the read-only snapshot RecoverProcesses needs, resolved
// as a single all-or-nothing owner step (PrepareRecovery) before recovery
// mutates anything.
type RecoveryInputs struct {
	// Apps are the running/degraded apps recovery will process, exactly as
	// ListRunningApps returned them.
	Apps []*db.App
	// BundleDir maps app ID to the bundle directory of its most recent
	// deployment ("" for an app with none). Every app in Apps has an entry.
	BundleDir map[int64]string
	// ElasticOrphans are apps that still have deployment_replicas rows (a
	// durable native elastic worker identity) but are not in Apps: they fell
	// out of the running/degraded set - hibernated, crashed, or otherwise -
	// before this restart while a worker was still recorded live for them.
	// RecoverProcesses reconciles each one's leftover identities without
	// touching its app status.
	ElasticOrphans []*db.App
}

// PrepareRecovery resolves every app RecoverProcesses will process and the
// active bundle directory each one needs for identity verification. It is
// read-only: no row, process, or proxy state is touched. Any lookup error
// fails the whole step so the caller can retry rather than let RecoverProcesses
// run with an incomplete or stale bundle directory for some app.
func PrepareRecovery(store *db.Store) (*RecoveryInputs, error) {
	apps, err := store.ListRunningApps()
	if err != nil {
		return nil, fmt.Errorf("prepare recovery: list running apps: %w", err)
	}
	quarantinedApps, err := store.ListProducerQuarantinedApps()
	if err != nil {
		return nil, fmt.Errorf("prepare recovery: list producer quarantines: %w", err)
	}
	apps = append(apps, quarantinedApps...)
	bundleDirs := make(map[int64]string, len(apps))
	running := make(map[int64]bool, len(apps))
	for _, app := range apps {
		running[app.ID] = true
		dir, err := activeBundleDir(store, app.ID)
		if err != nil {
			return nil, fmt.Errorf("prepare recovery: active bundle dir for app %q: %w", app.Slug, err)
		}
		bundleDirs[app.ID] = dir
	}
	orphanIDs, err := store.ListAppIDsWithDeploymentReplicas()
	if err != nil {
		return nil, fmt.Errorf("prepare recovery: list apps with deployment replicas: %w", err)
	}
	var orphans []*db.App
	for _, id := range orphanIDs {
		if running[id] {
			continue
		}
		app, err := store.GetAppByID(id)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				// The app row was deleted mid-restart while a worker identity
				// row survived it; nothing left to reconcile the identity
				// against.
				continue
			}
			return nil, fmt.Errorf("prepare recovery: load elastic orphan app %d: %w", id, err)
		}
		orphans = append(orphans, app)
	}
	return &RecoveryInputs{Apps: apps, BundleDir: bundleDirs, ElasticOrphans: orphans}, nil
}

// ContainerLister is implemented by DockerRuntime to support recovery.
// NativeRuntime does not implement it; pass nil for native mode.
type ContainerLister interface {
	ListByLabel(labelFilter string) ([]process.ContainerInfo, error)
	InspectPID(containerID string) (int, error)
	// RemoveContainer force-removes a container by ID (force handles a paused
	// container). Recovery uses it to reap an orphaned frozen warm container that
	// survived a restart and cannot be re-adopted.
	RemoveContainer(containerID string) error
}

// RecoverProcesses re-adopts running app processes after a server restart.
// Each replica is routed to its tier's runtime (via mgr.RuntimeForTier): a
// container-backed runtime (one that implements ContainerLister) is recovered
// by matching live containers to the replica's labels, every other runtime by
// validating the recorded PID. A single app's replicas may therefore span a
// native default tier and a container-backed burst tier. defaultMaxSessions is
// the runtime-wide session-cap fallback applied when an app has
// max_sessions_per_replica == 0. identityGlobal is the global
// auth.identity_headers enabled flag used to resolve each app's effective
// identity-forwarding setting. inputs is the read-only snapshot from
// PrepareRecovery: the apps to process and each one's active bundle directory
// are taken from it rather than looked up here, so a caller that only got this
// far after PrepareRecovery succeeded never adopts on an unresolved bundle
// directory.
// inventoryRecoveryTimeout bounds how long recovery waits for an off-host
// tier's worker inventory. Inventory fans out to the tier's workers
// concurrently, so this caps the whole per-tier fetch. Well under the worker
// dialer's ~120s header timeout: a hung worker must not stall fleet recovery.
const inventoryRecoveryTimeout = 15 * time.Second

func RecoverProcesses(store *db.Store, mgr *process.Manager, prx *proxy.Proxy, defaultMaxSessions int, identityGlobal bool, defaultWorkerIsolation string, queue pendingStopQueue, inputs *RecoveryInputs) {
	// Deferred, and on every exit path including the early returns: until this
	// pass ends, an app whose process survived the restart has no Manager entry
	// and readers must not conclude it is down. Once the pass is over the Manager
	// is as complete as it is going to get - even if a step failed - and the
	// watchdog owns reconciliation from there.
	if mgr != nil {
		defer mgr.ClearRecoveryPending()
	}
	if inputs == nil {
		slog.Error("process recovery: no recovery inputs")
		return
	}
	apps := inputs.Apps

	// Query each container-backed runtime at most once, even when several tiers
	// or apps share the same daemon, by caching its container list keyed on the
	// lister itself (DockerRuntime is a pointer, so the interface is comparable).
	containerCache := map[ContainerLister][]process.ContainerInfo{}
	listContainers := func(l ContainerLister) []process.ContainerInfo {
		if cs, ok := containerCache[l]; ok {
			return cs
		}
		cs, err := l.ListByLabel(`{"label":["` + process.LabelSlug + `"]}`)
		if err != nil {
			slog.Error("recovery: list docker containers", "err", err)
			cs = nil
		}
		containerCache[l] = cs
		return cs
	}

	// Share a tier inventory across apps. An interrupted drain checks
	// the owner directly before releasing a slot. A partial outage
	// leaves the affected workers indeterminate.
	type tierInventory struct {
		items       []process.InventoryItem
		unreachable map[string]bool // workers whose inventory failed (partial outage)
		allDown     bool            // whole-tier inventory failure: every replica indeterminate
	}
	remoteInventory := map[string]tierInventory{}
	getInventory := func(tier string, inv process.ReplicaInventory) tierInventory {
		if ti, ok := remoteInventory[tier]; ok {
			return ti
		}
		// Bound the fan-out: one hung off-host worker must not stall fleet
		// recovery for the multi-minute HTTP header timeout. Inventory queries
		// the tier's workers concurrently, so this caps the whole tier fetch.
		ctx, cancel := context.WithTimeout(context.Background(), inventoryRecoveryTimeout)
		items, err := inv.Inventory(ctx)
		cancel()
		var ti tierInventory
		var partial *process.PartialInventoryError
		switch {
		case errors.As(err, &partial):
			ti.unreachable = make(map[string]bool, len(partial.Workers))
			for _, nodeID := range partial.Workers {
				ti.unreachable[nodeID] = true
			}
			ti.items = items
			slog.Warn("recovery: partial remote inventory", "tier", tier, "unreachable", partial.Workers)
		case err != nil:
			// Whole-tier failure (every up worker unreachable, or none up): the
			// tier's state is unknown, so no replica on it may be reconciled as
			// dead or drive its app to stopped.
			ti.allDown = true
			slog.Error("recovery: remote inventory", "tier", tier, "err", err)
		default:
			ti.items = items
		}
		remoteInventory[tier] = ti
		return ti
	}

	for _, app := range apps {
		quarantined, qerr := store.AppCompatibilityQuarantined(app.ID)
		if qerr != nil {
			slog.Error("process recovery: compatibility quarantine unavailable; skipping app", "slug", app.Slug, "err", qerr)
			continue
		}
		if quarantined {
			if err := store.EnforceCompatibilityQuarantines(); err != nil {
				slog.Error("process recovery: persist compatibility quarantine", "slug", app.Slug, "err", err)
			}
			reps, err := store.ListReplicas(app.ID)
			if err != nil {
				slog.Error("process recovery: load quarantined replicas", "slug", app.Slug, "err", err)
			}
			for _, r := range reps {
				stopQuarantinedReplica(store, mgr, app, r)
			}
			if isolation, err := store.ServingWorkerIsolation(app, defaultWorkerIsolation); err == nil && isElasticIsolation(isolation) {
				cleanupElasticDeploymentGenerations(store, mgr, prx, app, queue)
			}
			prx.Deregister(app.Slug)
			slog.Warn("process recovery: skipped compatibility-quarantined app", "slug", app.Slug)
			continue
		}
		resolvedIso, isoErr := store.ServingWorkerIsolation(app, defaultWorkerIsolation)
		if isoErr != nil {
			slog.Error("process recovery: resolve serving policy", "slug", app.Slug, "err", isoErr)
			continue
		}
		// Bind legacy authority before publishing recovered routes. Once a
		// living worker is adopted, cold-start policy initialization correctly
		// refuses to reinterpret it. Record is same-or-unknown, so desired
		// setting drift cannot overwrite an established generation policy.
		serving, servingErr := store.GetServingDeployment(app.ID)
		if servingErr != nil && !errors.Is(servingErr, db.ErrNotFound) {
			slog.Error("process recovery: resolve serving deployment policy", "slug", app.Slug, "err", servingErr)
			continue
		}
		if servingErr == nil && serving.Status == db.DeploymentSucceeded {
			if err := store.RecordDeploymentWorkerIsolation(app.ID, serving.ID, resolvedIso); err != nil {
				slog.Error("process recovery: bind serving deployment policy", "slug", app.Slug, "err", err)
				continue
			}
		}
		generationOK := true
		if isElasticIsolation(resolvedIso) {
			// Client bindings are process-local. After a hub restart, elastic
			// generations must be stopped, never adopted as fixed replicas.
			generationOK = cleanupElasticDeploymentGenerations(store, mgr, prx, app, queue)
		} else {
			generationOK = reconcileDeploymentGenerationProjection(store, app)
		}
		if !generationOK {
			if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: app.Slug, Status: "failed"}); err != nil {
				slog.Error("generation recovery: persist failed state", "slug", app.Slug, "err", err)
			}
			continue
		}
		// Generation tokens live only in proxy memory. Restore the active token
		// before any recovered backend can serve injected navigation, otherwise a
		// tab opened before the next deploy cannot recognize that it is stale.
		if active, err := store.GetActiveDeploymentGeneration(app.ID); err == nil {
			prx.SetGenerationActivationToken(app.Slug, active.DeploymentID, active.ActivationToken)
		} else if !errors.Is(err, db.ErrNotFound) {
			slog.Warn("process recovery: load active generation token", "slug", app.Slug, "err", err)
		}
		// Elastic-mode apps (grouped or per_session) are demand-driven: workers
		// have durable native identities but no recoverable client bindings. Set up
		// the elastic proxy pool and keep the app status as "running" so the
		// first incoming request can trigger a fresh spawn. Skip the normal
		// replica-adoption loop entirely.
		// Resolve once so the guard and SetPoolMode use the same effective mode
		// (fleet default applies when the per-app field is empty).
		if isElasticIsolation(resolvedIso) {
			prx.SetPoolAppID(app.Slug, app.ID)
			prx.SetPoolMode(app.Slug,
				config.WorkerIsolationMode(resolvedIso),
				app.WorkerGroupedSize,
				app.WorkerMaxWorkers)
			prx.SetPoolWarmSpares(app.Slug, app.WorkerWarmSpares)
			prx.SetPoolIdentityHeaders(app.Slug, deploy.ResolveIdentityHeaders(app.IdentityHeaders, identityGlobal))
			prx.ReconcileElasticWarmSpares(app.Slug)
			// Mark the app running: the empty elastic pool is live and will
			// spawn workers on demand. A crashed/failed app that was in elastic
			// mode is re-exposed as "running" here; the next spawn attempt will
			// surface any boot failure as a "crashed" transition.
			if err := store.UpdateAppStatus(db.UpdateAppStatusParams{
				Slug: app.Slug, Status: "running",
			}); err != nil {
				slog.Error("process recovery: mark elastic app running", "slug", app.Slug, "err", err)
			}
			continue
		}

		reps, err := store.ListReplicas(app.ID)
		if err != nil {
			slog.Error("process recovery: list replicas; preserving app state", "slug", app.Slug, "err", err)
			continue
		}
		if len(reps) == 0 {
			CleanupObsoleteDeploymentGenerations(store, mgr, prx, app)
			if servingErr == nil && serving.Status == db.DeploymentSucceeded {
				// Missing rows do not revoke a previously serving app's intent.
				// Restore its warm floor, or leave it available for a cold wake.
				markRecoveryDown(store, app.Slug)
			} else {
				markRecoveryStopped(store, app.Slug)
			}
			continue
		}
		unfinishedRuns, err := store.ListUnfinishedAppLogRuns(app.ID)
		if err != nil {
			slog.Error("process recovery: list unfinished log runs", "slug", app.Slug, "err", err)
		}
		// A preserved pool and its replacement can both own replica zero.
		type logSlot struct {
			index      int
			deployment int64
		}
		slot := func(index int, id *int64) logSlot {
			key := logSlot{index: index}
			if id != nil {
				key.deployment = *id
			}
			return key
		}
		logRunByReplica := make(map[logSlot]string, len(unfinishedRuns))
		for _, run := range unfinishedRuns {
			key := slot(run.ReplicaIndex, run.DeploymentID)
			if _, exists := logRunByReplica[key]; !exists {
				logRunByReplica[key] = run.RunID
			}
		}
		poolSize := app.Replicas
		recoverableExtras := make(map[int]bool)
		for _, r := range reps {
			if r.Index >= app.Replicas && r.ActivationID != nil {
				a, aerr := store.GetScheduleActivation(*r.ActivationID)
				if aerr != nil {
					// Unknown is not terminal. Preserve both the runtime and its
					// durable handle so the activation coordinator can retry once the
					// store is readable again.
					slog.Warn("recovery: activation state unknown; preserving surge",
						"slug", app.Slug, "idx", r.Index, "activation_id", *r.ActivationID, "err", aerr)
					recoverableExtras[r.Index] = true
				} else if isNonterminalActivationStatus(a.Status) {
					recoverableExtras[r.Index] = true
				}
			}
			// A saved shrink can precede its first drain. Other routers
			// can still have sessions on these workers. Restore them until
			// the queued resize or an explicit retry drains them normally.
			if r.Index >= app.Replicas && r.ActivationID == nil && r.Status == db.ReplicaStatusRunning &&
				r.DesiredState == "running" && servingErr == nil && derefInt64(r.DeploymentID) == serving.ID &&
				unfinishedLiveResize(app) {
				recoverableExtras[r.Index] = true
			}
			if r.Index >= poolSize && recoverableExtras[r.Index] {
				poolSize = r.Index + 1
			}
		}
		prx.SetPoolAppID(app.Slug, app.ID)
		prx.SetPoolSize(app.Slug, poolSize)
		prx.SetPoolCap(app.Slug, deploy.ResolveMaxSessionsPerReplica(app.MaxSessionsPerReplica, defaultMaxSessions))
		prx.SetPoolIdentityHeaders(app.Slug, deploy.ResolveIdentityHeaders(app.IdentityHeaders, identityGlobal))
		bundleDir := inputs.BundleDir[app.ID]

		anyAlive := false
		indeterminate := false
		healable := false
		for _, r := range reps {
			logRunID := logRunByReplica[slot(r.Index, r.DeploymentID)]
			// A stop-first launch records its worker before promotion. Matching
			// container labels prove identity, but the hub may have crashed
			// before that deployment committed. Keep confirmed older releases
			// eligible for drain recovery and preserve unverified identities.
			if r.DeploymentID != nil && (servingErr != nil || *r.DeploymentID != serving.ID) {
				dep, err := store.GetDeploymentByID(*r.DeploymentID)
				if err != nil || dep.AppID != app.ID {
					discardRecoveredRoute(prx, app, r)
					indeterminate = true
					slog.Warn("recovery: cannot verify replica deployment", "slug", app.Slug, "idx", r.Index, "deployment_id", *r.DeploymentID, "err", err)
					continue
				}
				if dep.Status != db.DeploymentSucceeded {
					discardRecoveredRoute(prx, app, r)
					if !stopQuarantinedReplica(store, mgr, app, r) {
						indeterminate = true
					}
					continue
				}
			}
			// A persisted drain outside the target can finish at startup.
			// An autoscale drain inside the saved pool still needs its worker.
			retired := r.Index >= app.Replicas && r.DesiredState == "draining" && !recoverableExtras[r.Index]
			if retired || (r.DesiredState == db.ReplicaDesiredGrowing && r.ActivationID == nil) {
				discardRecoveredRoute(prx, app, r)
				if err := DiscardInterruptedResize(store, mgr, app, r); err != nil {
					indeterminate = true
					slog.Warn("recovery: finish interrupted resize", "slug", app.Slug, "idx", r.Index, "err", err)
				}
				continue
			}
			if r.Index >= app.Replicas && r.ActivationID != nil && !recoverableExtras[r.Index] {
				// A terminal action never owns a serving surge after restart. Leave
				// containers unadopted for the orphan sweep; stop recorded native
				// processes directly, then remove the stale row.
				canDelete := true
				if _, containerBacked := mgr.RuntimeForTier(r.Tier).(ContainerLister); !containerBacked {
					canDelete = stopNativeActivationReplica(mgr, app, r, bundleDir, logRunID)
				}
				if !canDelete {
					indeterminate = true
					continue
				}
				if err := store.DeleteReplica(app.ID, r.Index); err != nil && !errors.Is(err, db.ErrNotFound) {
					slog.Warn("recovery: delete terminal activation surge", "slug", app.Slug, "idx", r.Index, "err", err)
				}
				continue
			}
			if r.Status == "starting" && r.ActivationID != nil {
				// The server died after runtime start but before health completed.
				// Never adopt an unproven endpoint into routing. Docker is left
				// unowned for the post-recovery container sweep; native is adopted
				// only long enough to perform a confirmed stop.
				rt := mgr.RuntimeForTier(r.Tier)
				if _, containerBacked := rt.(ContainerLister); !containerBacked {
					if stopNativeActivationReplica(mgr, app, r, bundleDir, logRunID) {
						markReplicaCrashed(store, app, r.Index, "activation start interrupted before health check", logRunID)
					} else {
						// Retain the PID and starting row. Losing either would let the
						// watcher launch a duplicate while this process may still exist.
						indeterminate = true
					}
				} else {
					markReplicaCrashed(store, app, r.Index, "activation start interrupted before health check", logRunID)
				}
				continue
			}
			if r.Status == "stopped" && r.DesiredState == "running" {
				// Never adopt a quarantine victim with stale startup data. Keep
				// the app healable until confirmed cleanup and replacement.
				healable = true
				if !stopQuarantinedReplica(store, mgr, app, r) {
					indeterminate = true
				}
				continue
			}
			if r.Status == db.ReplicaStatusLost {
				// A lost replica is never re-adopted; the next deploy re-places it.
				continue
			}
			rt := mgr.RuntimeForTier(r.Tier)
			// Unowned containers outside the pool belong to the orphan sweep.
			// Warm containers still need parked-state cleanup.
			if r.Index >= app.Replicas && !recoverableExtras[r.Index] && r.DesiredState != db.ReplicaDesiredWarm {
				_, remote := rt.(process.ReplicaInventory)
				_, local := rt.(ContainerLister)
				if remote || local {
					discardRecoveredRoute(prx, app, r)
					continue
				}
			}
			restoreDrain := servingErr == nil && derefInt64(r.DeploymentID) == serving.ID &&
				interruptedPoolDrain(store, app, r)
			publishDrain := func(endpoint string) {
				if err := store.RecoverReplicaDrain(r, app.Replicas, false, endpoint); err != nil {
					indeterminate = true
					slog.Warn("recovery: reconcile interrupted drain", "slug", app.Slug, "idx", r.Index, "err", err)
				}
			}
			adopted := func() {
				anyAlive = true
				if endpoint := prx.ReplicaTargetURL(app.Slug, r.Index); restoreDrain && endpoint != "" {
					publishDrain(endpoint)
				}
			}
			if inv, ok := rt.(process.ReplicaInventory); ok {
				if owner, scoped := inv.(workerInventory); restoreDrain && scoped && r.WorkerID != "" {
					ctx, cancel := context.WithTimeout(context.Background(), inventoryRecoveryTimeout)
					alive, stopped, err := recoverWorkerDrain(ctx, store, mgr, prx, owner, app, r, logRunID)
					cancel()
					switch {
					case alive:
						anyAlive = true
					case stopped:
						healable = true
					case err != nil && workerDeclaredGone(store, r.WorkerID) && markReplicaLostPreservingIdentity(store, app, r):
						healable = true
					default:
						indeterminate = true
					}
					continue
				}
				ti := getInventory(r.Tier, inv)
				if ti.allDown || ti.unreachable[r.WorkerID] {
					// The worker owning this replica could not be queried (its
					// worker failed, or the whole tier is unreachable); its
					// container may still be running, so this slot must not drive
					// the app to stopped. Keep the app out of stopped
					// (indeterminate) so it stays reconcilable.
					indeterminate = true
					// Only enter the slot into the lost-replica healing path once
					// its owning worker is actually declared down/revoked (or its
					// row is gone). A worker still up is merely unreachable for this
					// one-shot startup scan (a transient blip); marking it lost
					// would let the watcher's tier-gated healing re-place the slot
					// onto a sibling worker while the original container keeps
					// running, orphaning it. The WorkerDownMonitor owns the
					// up->down transition and will lose a still-up worker's replicas
					// only if its heartbeat genuinely goes stale. An already-down
					// worker is handled here because ListWorkersStale skips down
					// rows, so the monitor never re-loses it.
					if workerDeclaredGone(store, r.WorkerID) && markReplicaLostPreservingIdentity(store, app, r) {
						healable = true
					}
					continue
				}
				var alive, uncertain bool
				if restoreDrain {
					var endpoint string
					alive, uncertain, endpoint = adoptRemoteReplica(store, mgr, prx, app, r, ti.items, logRunID)
					if endpoint != "" {
						publishDrain(endpoint)
					}
				} else {
					alive, uncertain = recoverRemoteReplica(store, mgr, prx, app, r, ti.items, logRunID)
				}
				if alive {
					anyAlive = true
					continue
				} else if uncertain {
					indeterminate = true
					continue
				}
				// A tier scan can omit a worker already declared down.
				// The monitor only sees future transitions to down.
				if workerDeclaredGone(store, r.WorkerID) && markReplicaLostPreservingIdentity(store, app, r) {
					healable = true
				}
				continue
			}
			if lister, ok := rt.(ContainerLister); ok {
				containers := listContainers(lister)
				if restoreDrain && r.Provider == "docker" {
					alive, stopped := recoverDockerDrain(store, mgr, prx, app, r, lister, containers, logRunID)
					anyAlive = anyAlive || alive
					healable = healable || stopped
					indeterminate = indeterminate || (!alive && !stopped)
				} else if recoverContainerReplica(store, mgr, prx, app, r, lister, containers, logRunID) {
					adopted()
				}
				continue
			}
			if replicaAlive, replicaIndeterminate := recoverNativeReplica(store, mgr, prx, app, r, bundleDir, logRunID, queue); replicaAlive {
				adopted()
			} else if replicaIndeterminate {
				indeterminate = true
			}
		}
		// Keep the app reconcilable when a slot was queued for lost-replica
		// healing: the healer only scans running/degraded apps, so driving the app
		// down here would strand the slot it just queued until a manual restart.
		// Only an app with no live, no indeterminate, and no healable replica is
		// genuinely down: its processes did not survive the restart. Mark it
		// "hibernated" (not "stopped") so the warm-restore pass re-boots and
		// re-freezes it - or, with warm-wake off, so the next request cold-wakes it
		// - instead of silently dropping a running app to a dead "stopped". A
		// genuinely-broken app fails its re-boot and is surfaced as "crashed" by the
		// restore/wake paths.
		if !anyAlive && !indeterminate && !healable {
			markRecoveryDown(store, app.Slug)
		}
		CleanupObsoleteDeploymentGenerations(store, mgr, prx, app)
	}

	parkStrandedReplicas(store)

	// Ledger orphans: apps outside the running/degraded set that still carry
	// a durable worker identity from before this restart. They are
	// reconciled the same way a running elastic app's leftover generations
	// are, but their app status is never touched here - a hibernated app
	// stays hibernated and wakeable, a crashed app stays crashed for its own
	// recovery path, and this pass only clears (or re-queues) the identity
	// row.
	for _, app := range inputs.ElasticOrphans {
		// Non-serving apps have no traffic to restore. All ledger identities
		// are leftovers regardless of today's desired isolation.
		cleanupElasticDeploymentGenerations(store, mgr, prx, app, queue)
	}
}

// parkStrandedReplicas repairs replica rows that contradict an app the loop
// above never visits. Recovery iterates running and degraded apps, so a crashed
// replica row left under an already-parked app is structurally out of its
// reach: an older control plane could park the app and fail to park the row,
// and a restored backup can carry the same pair. The app stays wakeable and
// real traffic still wakes it, but the API projects the replica onto the app
// and reports it crashed, which every readiness gate reads as terminal.
//
// Runs after the per-app loop so the sweep only ever sees apps this recovery
// pass has finished deciding about.
func parkStrandedReplicas(store *db.Store) {
	repaired, err := store.ParkStrandedReplicas()
	if err != nil {
		slog.Error("process recovery: park stranded replicas", "err", err)
		return
	}
	for _, r := range repaired {
		slog.Info("process recovery: parked a stranded replica row under a non-serving app",
			"slug", r.Slug, "idx", r.Index)
	}
}

// reconcileDeploymentGenerationProjection closes the crash window where the
// durable active pointer names a healthy candidate while the legacy replicas
// projection still names the previous pool. It performs only the authoritative
// projection here; obsolete process cleanup runs after adoption/routing so a
// stale or unkillable old identity can never veto restoration of healthy
// service.
func reconcileDeploymentGenerationProjection(store *db.Store, app *db.App) bool {
	generationRows, err := store.ListDeploymentReplicas(app.ID)
	if err != nil {
		slog.Error("generation recovery: list replicas", "slug", app.Slug, "err", err)
		return false
	}
	if len(generationRows) == 0 {
		return true
	}
	active, activeErr := store.GetActiveDeploymentGeneration(app.ID)
	activeID := int64(0)
	if activeErr == nil {
		activeID = active.DeploymentID
	} else if !errors.Is(activeErr, db.ErrNotFound) {
		slog.Error("generation recovery: load active generation", "slug", app.Slug, "err", activeErr)
		return false
	}
	activeRows := make([]*db.DeploymentReplica, 0, len(generationRows))
	for _, replica := range generationRows {
		if replica.DeploymentID == activeID {
			activeRows = append(activeRows, replica)
		}
	}
	// With no active-generation row, the legacy projection already names the
	// authority. The remaining rows are cleanup-only (an abandoned pre-commit
	// candidate or a post-cutover old generation) and must not replace it.
	if len(activeRows) == 0 {
		return true
	}
	activeDeployment, err := store.GetDeploymentByID(activeID)
	if err != nil {
		slog.Error("generation recovery: load active deployment", "slug", app.Slug, "deployment_id", activeID, "err", err)
		return false
	}
	projected, err := store.ListReplicas(app.ID)
	if err != nil {
		slog.Error("generation recovery: load projected provenance", "slug", app.Slug, "err", err)
		return false
	}
	byIndex := make(map[int]*db.Replica, len(projected))
	for _, r := range projected {
		byIndex[r.Index] = r
	}
	publication, err := store.GetAppDataPublication(app.ID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		slog.Error("generation recovery: load data publication", "slug", app.Slug, "err", err)
		return false
	}

	for _, replica := range activeRows {
		pid, port, deploymentID := replica.PID, replica.Port, replica.DeploymentID
		generation := replica.DataGeneration
		existing := byIndex[replica.Index]
		matchingPublication := publication != nil && publication.Generation == generation
		// A generation-only legacy row can be repaired from the exact
		// publication. Keep activation ownership intact when it is recorded.
		repairAttribution := matchingPublication && existing != nil && existing.ActivationID == nil &&
			(derefInt64(existing.DataProducerDeploymentID) != derefInt64(publication.ProducerDeploymentID) ||
				existing.DataProducerAppVersion != publication.ProducerAppVersion ||
				existing.DataProducerContentDigest != publication.ProducerContentDigest ||
				existing.DataProducerFingerprint != publication.ProducerFingerprint)
		// Adoption does not reload data. The ledger records the generation
		// loaded at boot; retain existing source/activation attribution when
		// it already describes that generation.
		if existing != nil && generation > 0 && existing.DataGeneration == generation && !repairAttribution &&
			(existing.ActivationID == nil || sameRecoveredConsumer(existing, replica)) {
			generation = 0 // A status-only upsert preserves the existing provenance.
		}
		params := db.UpsertReplicaParams{
			AppID: app.ID, Index: replica.Index, PID: pid, Port: port,
			Status: db.ReplicaStatusRunning, Provider: replica.Provider, Tier: replica.Tier,
			EndpointURL: replica.EndpointURL, WorkerID: replica.WorkerID,
			AppVersion: activeDeployment.Version, DesiredState: "running",
			DeploymentID: &deploymentID, DataGeneration: generation,
			ReplaceDataProvenance: replica.DataGeneration == 0 && !sameRecoveredConsumer(existing, replica),
			ReplaceStartupPeakRSS: !sameRecoveredConsumer(existing, replica),
			StartupPeakRSSBytes:   replica.StartupPeakRSSBytes,
		}
		// Producer attribution belongs to the data generation; activation
		// ownership belongs to the consumer incarnation. Carry historical
		// source details across a cutover without transferring that ownership.
		if generation > 0 && existing != nil && existing.DataGeneration == generation {
			params.DataProducerDeploymentID = existing.DataProducerDeploymentID
			params.DataProducerAppVersion = existing.DataProducerAppVersion
			params.DataProducerContentDigest = existing.DataProducerContentDigest
			params.DataProducerFingerprint = existing.DataProducerFingerprint
			if existing.ActivationID != nil {
				activation, err := store.GetScheduleActivation(*existing.ActivationID)
				if err != nil && !errors.Is(err, db.ErrNotFound) {
					slog.Error("generation recovery: load historical data attribution", "slug", app.Slug, "err", err)
					return false
				}
				if activation != nil && activation.AppID != nil && *activation.AppID == app.ID && activation.TargetGeneration == generation {
					params.DataProducerDeploymentID = activation.SourceDeploymentID
					params.DataProducerAppVersion = activation.SourceAppVersion
					params.DataProducerContentDigest = activation.SourceContentDigest
					params.DataProducerFingerprint = activation.SourceProducerFingerprint
				}
			}
		}
		// The current publication supplies source attribution only when its
		// token matches the consumer's boot snapshot. A newer publication is
		// never evidence that an adopted process loaded the newer data.
		if generation > 0 && publication != nil && publication.Generation == generation {
			params.DataProducerDeploymentID = publication.ProducerDeploymentID
			params.DataProducerAppVersion = publication.ProducerAppVersion
			params.DataProducerContentDigest = publication.ProducerContentDigest
			params.DataProducerFingerprint = publication.ProducerFingerprint
		}
		if err := store.UpsertReplica(params); err != nil {
			slog.Error("generation recovery: publish active replica projection", "slug", app.Slug, "index", replica.Index, "err", err)
			return false
		}
	}
	if err := store.DeleteDeploymentReplicas(activeID); err != nil {
		slog.Error("generation recovery: clear projected active identities", "slug", app.Slug, "deployment_id", activeID, "err", err)
		return false
	}
	return true
}

// Only an exact durable runtime identity can carry canonical attribution that
// predates the generation ledger. Matching a reusable slot is insufficient.
func sameRecoveredConsumer(existing *db.Replica, recovered *db.DeploymentReplica) bool {
	if existing == nil || existing.DeploymentID == nil || *existing.DeploymentID != recovered.DeploymentID || existing.Provider != recovered.Provider || existing.Tier != recovered.Tier {
		return false
	}
	if existing.Port != nil || recovered.Port != nil {
		if existing.Port == nil || recovered.Port == nil || *existing.Port != *recovered.Port {
			return false
		}
	}
	if existing.PID != nil && recovered.PID != nil && *existing.PID > 0 && *recovered.PID > 0 {
		return *existing.PID == *recovered.PID && existing.WorkerID == recovered.WorkerID && existing.EndpointURL == recovered.EndpointURL
	}
	// Local Docker's worker ID is an immutable container ID. Other runtimes
	// may use a shared node/tier alias or reusable native unit name, which is
	// not enough evidence of process continuity without a matching live PID.
	return recovered.Provider == "docker" && existing.WorkerID != "" && existing.WorkerID == recovered.WorkerID && existing.EndpointURL == recovered.EndpointURL
}

// CleanupObsoleteDeploymentGenerations runs after authoritative projection
// reconciliation, even if no active process could be adopted. Each ledger is
// deleted as a unit only when every recorded native identity is confirmed gone;
// failures remain durable and block another handoff until a later recovery.
func CleanupObsoleteDeploymentGenerations(store *db.Store, mgr *process.Manager, prx *proxy.Proxy, app *db.App) {
	cleanupObsoleteDeploymentGenerations(store, mgr, prx, app, false)
}

// CleanupObsoleteDeploymentGenerationsAfterParent runs after the inherited
// control-plane retirement signal, retaining exact backend leases from relays.
func CleanupObsoleteDeploymentGenerationsAfterParent(store *db.Store, mgr *process.Manager, prx *proxy.Proxy, app *db.App) {
	cleanupObsoleteDeploymentGenerations(store, mgr, prx, app, true)
}

func cleanupObsoleteDeploymentGenerations(store *db.Store, mgr *process.Manager, prx *proxy.Proxy, app *db.App, parentConfirmed bool) {
	if !parentConfirmed && prx != nil && prx.RetiringParentAlive() {
		return
	}
	rows, err := store.ListDeploymentReplicas(app.ID)
	if err != nil {
		slog.Error("generation recovery: list cleanup identities", "slug", app.Slug, "err", err)
		return
	}
	activeID := int64(0)
	if active, err := store.GetActiveDeploymentGeneration(app.ID); err == nil {
		activeID = active.DeploymentID
	} else if !errors.Is(err, db.ErrNotFound) {
		slog.Error("generation recovery: load authority before cleanup", "slug", app.Slug, "err", err)
		return
	}
	byDeployment := make(map[int64][]*db.DeploymentReplica)
	for _, row := range rows {
		if row.DeploymentID != activeID {
			byDeployment[row.DeploymentID] = append(byDeployment[row.DeploymentID], row)
		}
	}
	for deploymentID, replicas := range byDeployment {
		if prx != nil && prx.HasRelaySessions(app.Slug, deploymentID) {
			continue
		}
		if len(StopGenerationWorkers(store, mgr, app, replicas)) > 0 {
			slog.Warn("generation recovery: obsolete generation cleanup deferred",
				"slug", app.Slug, "deployment_id", deploymentID)
			continue
		}
		if err := store.DeleteDeploymentReplicas(deploymentID); err != nil {
			slog.Error("generation recovery: clear obsolete identities", "slug", app.Slug, "deployment_id", deploymentID, "err", err)
		}
	}
}

// StopGenerationWorkers stops the workers that generation-ledger rows record,
// with confirmed semantics, and returns the rows whose stop it could not
// confirm. It is the step every caller must take before it deletes ledger
// rows: a row is the only durable record of a worker the manager may not own,
// so deleting it while the worker runs leaves that process unreachable to
// recovery and the watcher.
//
// A worker the server forked itself is a recorded native process group,
// whatever runtime its tier maps to now: it is signalled only after its start
// identity or bundle working directory proves the PID is still the recorded
// worker. A row on a systemd tier is stopped through its unit, and a row of a
// remote provider is confirmed without a signal, since those runtimes recover
// their workers from their own inventory.
//
// Forked workers are stopped concurrently, so they cost at most one
// escalation (about two recordedNativeStopGrace) however many remain. Every
// other row is stopped in turn: the native broker serializes unit stops and
// starts each request's deadline before it queues, so concurrent unit stops
// would spend their budget waiting for one another.
func StopGenerationWorkers(store nativeReplicaStopper, mgr *process.Manager, app *db.App, rows []*db.DeploymentReplica) []*db.DeploymentReplica {
	stopped := make([]bool, len(rows))
	var wg sync.WaitGroup
	var others []int
	for i, row := range rows {
		if !forkedWorkerRow(row) {
			others = append(others, i)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			stopped[i] = stopGenerationWorker(store, mgr, app, row)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, i := range others {
			stopped[i] = stopGenerationWorker(store, mgr, app, rows[i])
		}
	}()
	wg.Wait()
	var unconfirmed []*db.DeploymentReplica
	for i, row := range rows {
		if !stopped[i] {
			unconfirmed = append(unconfirmed, row)
		}
	}
	return unconfirmed
}

func stopGenerationWorker(store nativeReplicaStopper, mgr *process.Manager, app *db.App, row *db.DeploymentReplica) bool {
	id := row.DeploymentID
	if forkedWorkerRow(row) {
		return forkedWorkerGone(*row.PID) || stopRecordedNativeReplica(store, app, row.PID, row.Provider, &id, row.ProcessStartIdentity)
	}
	if isolated, ok := mgr.RuntimeForTier(row.Tier).(*process.SystemdRuntime); ok {
		return row.WorkerID != "" && row.Provider == "native" && isolated.RemoveContainer(row.WorkerID) == nil
	}
	return stopRecordedNativeReplica(store, app, row.PID, row.Provider, &id, row.ProcessStartIdentity)
}

// forkedWorkerRow reports whether row records a worker the server forked
// itself. NativeRuntime records such a worker's PID as its WorkerID (rows
// from older servers carry none), while a systemd unit worker records its
// unit name, so the WorkerID tells the two apart even after the row's tier
// has been remapped to another runtime.
func forkedWorkerRow(row *db.DeploymentReplica) bool {
	return row.PID != nil && *row.PID > 1 && (row.Provider == "" || row.Provider == "native") &&
		(row.WorkerID == "" || row.WorkerID == strconv.Itoa(*row.PID))
}

// nativeReplicaStopper is the minimal read stopRecordedNativeReplica needs:
// the deployment's bundle directory, to prove a live PID is actually the
// recorded process rather than a reused PID number. *db.Store satisfies it
// trivially; the watcher's pendingStops retry loop holds only its narrower
// appStore interface, which also declares this method so it can call
// stepRecordedNativeStop too.
type nativeReplicaStopper interface {
	GetDeploymentByID(id int64) (*db.Deployment, error)
}

// recordedNativeStopGrace is how long a recorded native process group gets
// after each signal before the stop escalates (SIGTERM to SIGKILL) or, after
// SIGKILL, is reported as having survived.
const recordedNativeStopGrace = 10 * time.Second

// recordedNativeStopProbeFloor is the shortest exit-proof wait one step
// makes, so a tiny budget still observes a process that exits promptly on
// the signal that step just sent.
const recordedNativeStopProbeFloor = 250 * time.Millisecond

// nativeStopProgress records which signals a bounded stop of a recorded
// native process has already sent, and when, so the next step continues the
// escalation instead of starting over.
type nativeStopProgress struct {
	termSentAt time.Time
	killSentAt time.Time
}

// nativeStopResult is the outcome of one stepRecordedNativeStop call.
type nativeStopResult int

const (
	// nativeStopConfirmed: the process and its group are gone.
	nativeStopConfirmed nativeStopResult = iota
	// nativeStopPending: the due signal was sent (or none was due yet) but
	// no exit was observed within the step's budget.
	nativeStopPending
	// nativeStopRefused: signalling was refused (identity unproven or
	// changed) or failed. Progress is unchanged, so a later step retries the
	// same signal.
	nativeStopRefused
)

func recordedNativeGroupGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) && errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH)
}

// forkedWorkerGone reports whether a PID recorded for a worker the server
// forked itself (see forkedWorkerRow) no longer names that worker or
// its group. Such a worker runs as the server's own user, so EPERM from
// kill(…, 0) proves the number now belongs to someone else, as ESRCH proves
// it belongs to nobody. A worker that a systemd unit runs under its own uid
// also answers EPERM, which is why the rule is limited to forkedWorkerRow
// rows. It assumes the server keeps its uid across restarts: a server
// restarted under another user reads its predecessor's surviving workers as
// gone.
func forkedWorkerGone(pid int) bool {
	gone := func(err error) bool { return errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) }
	return gone(syscall.Kill(pid, 0)) && gone(syscall.Kill(-pid, 0))
}

// stepRecordedNativeStop advances a confirmed stop of a recorded native
// process group by at most one signal and one bounded wait. It sends SIGTERM
// if none was sent yet, SIGKILL once the TERM grace has elapsed, and nothing
// otherwise; every signal is preceded by a fresh bundle-identity check, so a
// recycled PID is never signalled. It then waits up to budget (never less
// than recordedNativeStopProbeFloor) for the process and its group to exit.
func stepRecordedNativeStop(store nativeReplicaStopper, app *db.App, pid *int, provider string, deploymentID *int64, progress *nativeStopProgress, budget time.Duration, expectedStart ...int64) nativeStopResult {
	if pid == nil || *pid <= 0 || (provider != "" && provider != "native") {
		return nativeStopConfirmed
	}
	// A worker is never init, and kill(-1, sig) would signal every process
	// this user may signal, so a recorded PID of 1 is never signalled. It
	// cannot name a worker's process group, which proves no such group is left.
	if *pid == 1 {
		return nativeStopConfirmed
	}
	if recordedNativeGroupGone(*pid) {
		return nativeStopConfirmed
	}
	if len(expectedStart) > 0 && expectedStart[0] > 0 {
		started, err := process.NativeProcessStartIdentity(*pid)
		if err != nil {
			return nativeStopRefused
		}
		if started != expectedStart[0] {
			return nativeStopConfirmed
		}
	}

	var sig syscall.Signal
	switch {
	case progress.termSentAt.IsZero():
		sig = syscall.SIGTERM
	case progress.killSentAt.IsZero() && time.Since(progress.termSentAt) >= recordedNativeStopGrace:
		sig = syscall.SIGKILL
	}
	if sig != 0 {
		if deploymentID == nil {
			slog.Error("generation recovery: refusing to signal native process without deployment identity", "slug", app.Slug, "pid", *pid)
			return nativeStopRefused
		}
		deployment, err := store.GetDeploymentByID(*deploymentID)
		if err != nil || deployment.BundleDir == "" {
			slog.Error("generation recovery: refusing to signal native process whose bundle identity cannot be proven", "slug", app.Slug, "pid", *pid, "deployment_id", *deploymentID, "err", err)
			return nativeStopRefused
		}
		// The numeric PID/PGID may have been recycled since the process was
		// recorded or since the previous signal, so the leader must still
		// exist and carry the recorded bundle identity right before each one.
		if ierr := validateNativeProcessIdentity(*pid, deployment.BundleDir); ierr != nil {
			slog.Error("generation recovery: refusing to signal native process whose bundle identity cannot be proven", "slug", app.Slug, "pid", *pid, "deployment_id", *deploymentID, "signal", sig, "err", ierr)
			return nativeStopRefused
		}
		if err := syscall.Kill(-*pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			slog.Error("generation recovery: signal old native generation", "slug", app.Slug, "pid", *pid, "signal", sig, "err", err)
			return nativeStopRefused
		}
		if sig == syscall.SIGTERM {
			progress.termSentAt = time.Now()
		} else {
			progress.killSentAt = time.Now()
		}
	}

	deadline := time.Now().Add(max(budget, recordedNativeStopProbeFloor))
	for {
		if recordedNativeGroupGone(*pid) {
			return nativeStopConfirmed
		}
		if !time.Now().Before(deadline) {
			return nativeStopPending
		}
		time.Sleep(min(100*time.Millisecond, time.Until(deadline)))
	}
}

// stopRecordedNativeReplica stops a recorded native process group with
// confirmed semantics, blocking through the whole escalation: SIGTERM, up to
// recordedNativeStopGrace for an exit, an identity-revalidated SIGKILL, and
// up to the same grace again. It reports whether the exit was confirmed.
func stopRecordedNativeReplica(store nativeReplicaStopper, app *db.App, pid *int, provider string, deploymentID *int64, expectedStart ...int64) bool {
	var progress nativeStopProgress
	for {
		switch stepRecordedNativeStop(store, app, pid, provider, deploymentID, &progress, time.Second, expectedStart...) {
		case nativeStopConfirmed:
			return true
		case nativeStopRefused:
			return false
		}
		if !progress.killSentAt.IsZero() && time.Since(progress.killSentAt) >= recordedNativeStopGrace {
			slog.Error("generation recovery: native process group survived SIGKILL", "slug", app.Slug, "pid", *pid)
			return false
		}
	}
}

func stopNativeActivationReplica(mgr *process.Manager, app *db.App, r *db.Replica, bundleDir, logRunID string) bool {
	if r.PID == nil {
		return true
	}
	if err := syscall.Kill(*r.PID, 0); err != nil {
		return errors.Is(err, syscall.ESRCH)
	}
	if bundleDir == "" || validateNativeProcessIdentity(*r.PID, bundleDir) != nil {
		slog.Warn("recovery: activation replica PID failed cwd identity check; preserving row",
			"slug", app.Slug, "idx", r.Index, "pid", *r.PID)
		return false
	}
	port := 0
	if r.Port != nil {
		port = *r.Port
	}
	mgr.Adopt(app.Slug, process.ProcessInfo{
		Slug: app.Slug, AppID: app.ID, Index: r.Index, PID: *r.PID, Port: port,
		Status: process.StatusRunning, Tier: r.Tier, Provider: r.Provider,
		EndpointURL: r.EndpointURL, WorkerID: r.WorkerID, LogRunID: logRunID,
	}, process.RunHandle{PID: *r.PID})
	if err := mgr.StopReplicaConfirmed(app.Slug, r.Index); err != nil {
		slog.Warn("recovery: stop interrupted activation replica", "slug", app.Slug, "idx", r.Index, "err", err)
		return false
	}
	return true
}

func isNonterminalActivationStatus(status string) bool {
	switch status {
	case "pending", "deferred_interval", "deferred_capacity", "repairing", "running":
		return true
	default:
		return false
	}
}

// markReplicaLostPreservingIdentity enters a replica into the lost-replica
// healing path while carrying its full identity forward. UpsertReplica replaces
// every column, and the watcher's lost-replica healing is gated on the tier and
// would never re-place a slot whose tier/worker was wiped, so the
// placement-relevant fields must be preserved. It is a no-op for a slot already
// lost. A persistence failure is logged rather than dropped: a silent miss would
// leave the slot stranded-running and unhealed. It returns true when the slot is
// now in the lost-healing path (freshly marked or already lost), so the caller
// can keep the app reconcilable: the lost-replica healer only scans
// running/degraded apps, and an app driven to stopped would strand the slot it
// just queued for healing.
func markReplicaLostPreservingIdentity(store *db.Store, app *db.App, r *db.Replica) bool {
	if r.Status == db.ReplicaStatusLost {
		return true
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID: app.ID, Index: r.Index, Status: db.ReplicaStatusLost,
		PID: r.PID, Port: r.Port, Provider: r.Provider, Tier: r.Tier,
		EndpointURL: r.EndpointURL, WorkerID: r.WorkerID,
		AppVersion: r.AppVersion, DesiredState: r.DesiredState,
		DeploymentID: r.DeploymentID,
	}); err != nil {
		slog.Warn("recovery: persist lost replica failed",
			"slug", app.Slug, "idx", r.Index, "err", err)
		return false
	}
	return true
}

// workerDeclaredGone reports whether the replica's owning worker has been
// declared down or revoked, or its row reaped, i.e. it is genuinely gone rather
// than transiently unreachable for a single inventory scan. Only then may
// recovery enter the replica into the lost-replica healing path; a still-up
// worker is left for the WorkerDownMonitor to lose if its heartbeat truly goes
// stale. A revoked worker carries status "down" (RevokeWorker), so the single
// status check covers both down and revoked. An empty worker id has no owner to
// wait on and is treated as gone.
//
// Only an affirmatively "down" worker is gone. A "joining" worker (registered
// but not yet promoted by its first heartbeat) is coming up, not gone, so its
// slots are left for the WorkerDownMonitor rather than stranded here; in
// practice a joining worker owns no replicas yet, but the conservative check
// keeps recovery correct should that ever change.
func workerDeclaredGone(store *db.Store, workerID string) bool {
	if workerID == "" {
		return true
	}
	// ECS-managed replicas (Fargate and EC2 launch types) use a synthetic
	// constant worker identity that never corresponds to a DB worker row.
	// Treat them as never-gone so ECS inventory blips do not permanently
	// strand replicas.
	if fargate.IsECSManagedWorkerID(workerID) {
		return false
	}
	w, err := store.GetWorker(workerID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return true
		}
		// A failed registry read says nothing about physical liveness. Keep
		// the identity until a later scan can establish that the owner is gone.
		slog.Warn("recovery: worker registry state unknown", "worker_id", workerID, "err", err)
		return false
	}
	return w.Status == "down"
}

// pendingStopQueue lets recovery hand a replica whose stop could not be
// confirmed off to the watcher's background confirmed-stop retry loop,
// instead of guessing at the outcome by crash-marking a process that may
// still be running. *Watcher satisfies this narrow interface.
type pendingStopQueue interface {
	QueuePendingStop(entry PendingStopEntry)
}

// recoverNativeReplica re-adopts a single PID-backed replica. It returns
// alive=true when the replica was adopted and serving, and
// indeterminate=true when the slot's fate is not yet known (the caller must
// not drive the app to stopped). It marks crashed (so the watcher restarts
// it) when the PID is missing, dead, or fails the stale-process identity
// check.
func recoverNativeReplica(store *db.Store, mgr *process.Manager, prx *proxy.Proxy, app *db.App, r *db.Replica, bundleDir, logRunID string, queue pendingStopQueue) (alive, indeterminate bool) {
	defer func() {
		if !alive {
			discardRecoveredRoute(prx, app, r)
		}
	}()
	if r.DesiredState == db.ReplicaDesiredWarm {
		// Warm-parked by the idle shrink: expansion boots it, not recovery. A
		// 'suspended' warm row is a frozen (SIGSTOP'd) process that survived this
		// restart. Re-adopt it warm so its next wake SIGCONT-resumes it instead of
		// cold-booting; only when it cannot be re-adopted (gone, or fails the cwd
		// identity check) is it reaped and the row downgraded so expansion
		// cold-boots. Re-adopting returns true so the app is not driven to stopped:
		// it stays hibernated and wakeable, and the watcher's wake already falls
		// back to cold-boot if the resume ever fails.
		if r.Status == "suspended" {
			if reAdoptFrozenWarmReplica(mgr, app, r, bundleDir, logRunID) {
				return true, false
			}
			cleanupFrozenWarmReplica(store, app, r, bundleDir)
		}
		return false, false
	}
	if r.PID == nil {
		// No PID recorded → treat as crashed so the watcher can restart it.
		markReplicaCrashed(store, app, r.Index, "no PID recorded", logRunID)
		return false, false
	}
	if r.Port == nil {
		// PID but no port → corrupted row. Log and skip without status change.
		slog.Warn("recovery: replica has PID but no port", "slug", app.Slug, "idx", r.Index)
		return false, false
	}
	if err := syscall.Kill(*r.PID, 0); err != nil {
		// Nothing in this server ever called wait(2) on this PID, so its exit
		// code, signal and OOM status are unknowable, unlike the live
		// crash-monitor path (replicaExitVerdict in internal/process/manager.go),
		// which observed the exit itself. The reason says so rather than reading
		// like a diagnosis.
		markReplicaCrashed(store, app, r.Index, "replica exited before this server restarted; exact cause unknown", logRunID)
		return false, false
	}
	if err := validateNativeProcessIdentity(*r.PID, bundleDir); err != nil {
		slog.Warn("recovery: rejected stale/mismatched process identity; retaining durable identity",
			"slug", app.Slug, "idx", r.Index, "pid", *r.PID, "err", err)
		markReplicaCrashed(store, app, r.Index, "stale/mismatched process identity", logRunID)
		return false, false
	}
	if err := validateNativeProcess(*r.PID, *r.Port, bundleDir); err != nil {
		// The PID was proved to belong to this bundle, but it has not reached
		// readiness. Adopt it solely so confirmed stop can terminate its complete
		// process group before making the slot restartable; otherwise a guarded
		// pre-health survivor could be laundered by overwriting this row.
		mgr.Adopt(app.Slug, process.ProcessInfo{
			Slug: app.Slug, AppID: app.ID, Index: r.Index, PID: *r.PID, Port: *r.Port,
			Status: process.StatusStarting, Tier: r.Tier, Provider: r.Provider,
			EndpointURL: r.EndpointURL, WorkerID: r.WorkerID, AppVersion: r.AppVersion,
			DeploymentID: derefInt64(r.DeploymentID), LogRunID: logRunID,
		}, process.RunHandle{PID: *r.PID})
		stopErr := mgr.StopReplicaConfirmed(app.Slug, r.Index)
		if stopErr != nil {
			// The stop could not be proven (a failed SIGTERM delivery, or a
			// Wait that never confirmed the exit within grace): the process
			// this row names may still be running. Crash-marking here would
			// be a guess, so the row and the adopted manager entry (already
			// fenced stopPending by StopReplicaConfirmed) are both left in
			// place, and a background retry is queued to keep confirming
			// until the exit is proven or the incarnation is proven gone.
			slog.Warn("recovery: could not confirm the unready process stopped; queued for retry",
				"slug", app.Slug, "idx", r.Index, "pid", *r.PID, "port", *r.Port, "err", stopErr)
			if queue != nil {
				if gen, _, ok := mgr.ReplicaIncarnation(app.Slug, r.Index); ok && mgr.ClaimStopPending(app.Slug, r.Index, gen) {
					queue.QueuePendingStop(PendingStopEntry{
						Kind: pendingStopRecoveryUnready, Slug: app.Slug, Index: r.Index,
						AppID: app.ID, PID: *r.PID, Port: derefInt(r.Port),
						EndpointURL: r.EndpointURL, WorkerID: r.WorkerID,
						DeploymentID: derefInt64(r.DeploymentID), Incarnation: gen,
						Reason: "process did not recover ready", LogRunID: logRunID,
					})
				}
			}
			return false, true
		}
		if clearErr := store.ClearReplicaRuntimeIdentity(app.ID, r.Index); clearErr != nil && !errors.Is(clearErr, db.ErrNotFound) {
			slog.Error("recovery: clear stopped pre-health replica identity", "slug", app.Slug, "idx", r.Index, "err", clearErr)
		}
		slog.Warn("recovery: stopped unready process before allowing restart",
			"slug", app.Slug, "idx", r.Index, "pid", *r.PID, "port", *r.Port, "err", err)
		markReplicaCrashed(store, app, r.Index, "process did not recover ready", logRunID)
		return false, false
	}
	targetURL := r.EndpointURL
	if targetURL == "" {
		targetURL = fmt.Sprintf("http://127.0.0.1:%d", *r.Port)
	}
	mgr.Adopt(app.Slug, process.ProcessInfo{
		Slug:         app.Slug,
		AppID:        app.ID,
		Index:        r.Index,
		PID:          *r.PID,
		Port:         *r.Port,
		Status:       process.StatusRunning,
		Tier:         r.Tier,
		Provider:     r.Provider,
		EndpointURL:  targetURL,
		WorkerID:     r.WorkerID,
		AppVersion:   r.AppVersion,
		DeploymentID: derefInt64(r.DeploymentID),
		LogRunID:     logRunID,
	}, process.RunHandle{PID: *r.PID})
	if err := prx.RegisterReplica(app.Slug, r.Index, targetURL, recoveredRouteTransport(prx, store, r, nil, targetURL), derefInt64(r.DeploymentID), app.ID); err != nil {
		slog.Error("process recovery: register proxy", "slug", app.Slug, "idx", r.Index, "err", err)
		return false, false
	}
	slog.Info("process recovery: re-adopted process", "slug", app.Slug, "idx", r.Index, "pid", *r.PID, "log_run_id", logRunID)
	return true, false
}

// reAdoptFrozenWarmReplica re-adopts a SIGSTOP-frozen warm replica that survived
// a restart, so its next wake SIGCONT-resumes it warm instead of cold-booting. It
// registers the replica in the Manager as suspended (which re-registers its
// per-app cgroup via WarmReadopter) and leaves the DB row suspended/warm so the
// wake path picks the resume branch. The proxy route is intentionally not
// registered: a frozen process accepts no connections, and the wake registers the
// route once it resumes.
//
// Identity is verified by cwd (a frozen process cannot be port-probed), so a
// reused/unrelated PID is never adopted. Returns false - leaving the caller to
// reap and downgrade - when there is no live, verified process to re-adopt
// (manager absent, PID/port missing, process gone, or identity mismatch).
func reAdoptFrozenWarmReplica(mgr *process.Manager, app *db.App, r *db.Replica, bundleDir, logRunID string) bool {
	if mgr == nil || r.PID == nil || r.Port == nil || bundleDir == "" {
		return false
	}
	if syscall.Kill(*r.PID, 0) != nil {
		return false // process is gone
	}
	if !frozenReplicaIdentityOK(*r.PID, bundleDir) {
		return false // unverified PID; caller downgrades without killing
	}
	mgr.Adopt(app.Slug, process.ProcessInfo{
		Slug:         app.Slug,
		AppID:        app.ID,
		Index:        r.Index,
		PID:          *r.PID,
		Port:         *r.Port,
		Status:       process.StatusSuspended,
		Tier:         r.Tier,
		Provider:     r.Provider,
		EndpointURL:  r.EndpointURL,
		WorkerID:     r.WorkerID,
		AppVersion:   r.AppVersion,
		DeploymentID: derefInt64(r.DeploymentID),
		LogRunID:     logRunID,
	}, process.RunHandle{PID: *r.PID})
	slog.Info("recovery: re-adopted frozen warm replica (warm-resumable on next wake)",
		"slug", app.Slug, "idx", r.Index, "pid", *r.PID)
	return true
}

// cleanupFrozenWarmReplica tears down a native warm replica left SIGSTOP-frozen by
// a prior control plane and downgrades its row to stopped/warm so a later
// expansion cold-boots the slot. It is the fallback for a frozen replica that
// reAdoptFrozenWarmReplica could not re-adopt warm (the process is gone or fails
// the identity check); leaving such a process would leak a frozen process holding
// swap. Identity is checked by cwd only (NOT the port
// probe validateNativeProcess uses: a frozen process accepts no connections), so
// a reused PID is never killed; the row is downgraded regardless of kill outcome.
// With no resolvable bundle dir to match against, the process is left alone (the
// row still downgrades) rather than risk killing an unverified PID.
func cleanupFrozenWarmReplica(store *db.Store, app *db.App, r *db.Replica, bundleDir string) {
	if r.PID != nil && bundleDir != "" {
		if alive := syscall.Kill(*r.PID, 0); alive == nil {
			if frozenReplicaIdentityOK(*r.PID, bundleDir) {
				// Confirmed our frozen replica: SIGKILL the whole group (a stopped
				// process is reaped immediately even without a prior SIGCONT). ESRCH
				// means it raced away already.
				if kerr := syscall.Kill(-*r.PID, syscall.SIGKILL); kerr != nil && kerr != syscall.ESRCH {
					slog.Warn("recovery: kill frozen warm replica", "slug", app.Slug, "idx", r.Index, "pid", *r.PID, "err", kerr)
				} else {
					slog.Info("recovery: reaped frozen warm replica", "slug", app.Slug, "idx", r.Index, "pid", *r.PID)
				}
			} else {
				slog.Warn("recovery: frozen warm replica PID failed cwd identity check; not killing",
					"slug", app.Slug, "idx", r.Index, "pid", *r.PID)
			}
		}
	}
	if err := store.UpsertReplica(db.UpsertReplicaParams{
		AppID:        app.ID,
		Index:        r.Index,
		Status:       "stopped",
		Provider:     r.Provider,
		Tier:         r.Tier,
		AppVersion:   r.AppVersion,
		DesiredState: db.ReplicaDesiredWarm,
		DeploymentID: r.DeploymentID,
	}); err != nil {
		slog.Warn("recovery: downgrade frozen warm replica row", "slug", app.Slug, "idx", r.Index, "err", err)
	}
}

// frozenReplicaIdentityOK reports whether the process at pid is our frozen
// replica, by comparing its working directory to bundleDir. It deliberately omits
// the TCP port probe validateNativeProcess performs: a SIGSTOP-frozen process
// accepts no connections, so a port probe would always reject it. cwd comes from
// /proc and is readable while the process is stopped. Symlinks are resolved on
// both sides (e.g. macOS /tmp -> /private/tmp) before comparing.
func frozenReplicaIdentityOK(pid int, bundleDir string) bool {
	p, err := gops.NewProcess(int32(pid))
	if err != nil {
		return false
	}
	cwd, err := p.Cwd()
	if err != nil {
		return false
	}
	want, _ := filepath.Abs(bundleDir)
	got, _ := filepath.Abs(cwd)
	if rw, err := filepath.EvalSymlinks(want); err == nil {
		want = rw
	}
	if rg, err := filepath.EvalSymlinks(got); err == nil {
		got = rg
	}
	return want == got
}

// markReplicaCrashed persists a replica's "crashed" status so the watcher
// restarts it on the next tick. The write is best-effort during recovery, but a
// failure is logged rather than dropped: a silent miss would leave the replica
// un-restarted and the app permanently under-replicated. reason names why the
// replica is being marked, for operator triage.
func markReplicaCrashed(store *db.Store, app *db.App, index int, reason, logRunID string) {
	// RecordReplicaCrash updates status and diagnostics in place. In particular,
	// it preserves a pre-health activation's tier, PID/container ID, endpoint,
	// generation, and activation owner until exact runtime absence is proved.
	// A sparse UpsertReplica here would erase that recovery identity and could
	// allow a replacement to launch alongside the surviving process.
	observedAt := time.Now().UTC()
	if err := store.RecordReplicaCrash(db.UpsertReplicaParams{
		AppID: app.ID, Index: index, Status: "crashed", Reason: reason,
		ExitObservedAt: observedAt, ExitRunID: logRunID,
	}); err != nil {
		slog.Warn("recovery: persist crashed replica failed",
			"slug", app.Slug, "idx", index, "reason", reason, "err", err)
	}
	if logRunID != "" {
		if err := store.FinishAppLogRunWithExit(logRunID, "crashed", observedAt, false, nil, "", reason); err != nil && !errors.Is(err, db.ErrNotFound) {
			slog.Warn("recovery: close crashed log run failed",
				"slug", app.Slug, "idx", index, "run_id", logRunID, "err", err)
		}
	}
}

// derefInt64 dereferences a nullable int64 pointer, returning 0 for nil.
func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// recoverContainerReplica re-adopts a single container-backed replica by
// matching a live container's shinyhub.slug/replica_index labels to the replica
// row. containers is the lister's full container list (already fetched once).
// It returns true when the replica was adopted; a missing container, an
// out-of-pool index, or a missing port row leaves the replica unadopted so the
// watcher relaunches it.
func recoverContainerReplica(store *db.Store, mgr *process.Manager, prx *proxy.Proxy, app *db.App, r *db.Replica, lister ContainerLister, containers []process.ContainerInfo, logRunID string) (adopted bool) {
	defer func() {
		if !adopted {
			discardRecoveredRoute(prx, app, r)
		}
	}()
	if r.DesiredState == db.ReplicaDesiredWarm {
		// Warm-parked by the idle shrink: expansion boots it, not recovery. A
		// 'suspended' warm row is a paused container that survived the restart and
		// cannot be re-adopted warm. Reap it (force-remove handles the paused state)
		// so it does not leak, then downgrade the row to stopped/warm so a later
		// expansion cold-boots a fresh container.
		if r.Status == "suspended" {
			for _, c := range containers {
				if c.Labels[process.LabelSlug] == app.Slug && c.Labels[process.LabelReplicaIndex] == strconv.Itoa(r.Index) {
					if rerr := lister.RemoveContainer(c.ID); rerr != nil {
						slog.Warn("recovery: reap frozen warm container", "slug", app.Slug, "idx", r.Index, "container", c.ID, "err", rerr)
					} else {
						slog.Info("recovery: reaped frozen warm container", "slug", app.Slug, "idx", r.Index, "container", c.ID)
					}
					break
				}
			}
			if err := store.UpsertReplica(db.UpsertReplicaParams{
				AppID:        app.ID,
				Index:        r.Index,
				Status:       "stopped",
				Provider:     r.Provider,
				Tier:         r.Tier,
				AppVersion:   r.AppVersion,
				DesiredState: db.ReplicaDesiredWarm,
				DeploymentID: r.DeploymentID,
			}); err != nil {
				slog.Warn("recovery: downgrade suspended warm container row", "slug", app.Slug, "idx", r.Index, "err", err)
			}
		}
		return false
	}
	var matches []process.ContainerInfo
	wantDeployment := ""
	if r.DeploymentID != nil {
		wantDeployment = strconv.FormatInt(*r.DeploymentID, 10)
	}
	for _, c := range containers {
		if c.State != "" && c.State != "running" {
			// All-state inventory is intentional so the later orphan sweep can
			// remove exited containers. Only a running container is adoptable.
			continue
		}
		labels := c.Labels
		if labels[process.LabelSlug] != app.Slug || labels[process.LabelReplicaIndex] != strconv.Itoa(r.Index) {
			continue
		}
		if r.WorkerID != "" && c.ID != r.WorkerID {
			continue
		}
		if wantDeployment != "" && labels[process.LabelDeploymentID] != wantDeployment {
			continue
		}
		if r.AppVersion != "" && labels[process.LabelAppVersion] != "" && labels[process.LabelAppVersion] != r.AppVersion {
			continue
		}
		if r.Tier != "" && labels[process.LabelTier] != "" && labels[process.LabelTier] != r.Tier {
			continue
		}
		matches = append(matches, c)
	}
	if len(matches) == 0 {
		return false // no live container for this replica
	}
	if len(matches) != 1 {
		slog.Warn("recovery: ambiguous docker identity; refusing adoption",
			"slug", app.Slug, "idx", r.Index, "matches", len(matches))
		return false
	}
	cID := matches[0].ID
	pid, err := lister.InspectPID(cID)
	if err != nil {
		slog.Error("recovery: inspect docker container", "slug", app.Slug, "idx", r.Index, "err", err)
		return false
	}
	if pid <= 0 {
		slog.Warn("recovery: docker container is not running; refusing adoption", "slug", app.Slug, "idx", r.Index, "container", cID, "pid", pid)
		return false
	}
	if r.Port == nil || *r.Port == 0 {
		slog.Warn("recovery: no port row for adopted container", "slug", app.Slug, "idx", r.Index)
		return false
	}
	port := *r.Port
	targetURL := r.EndpointURL
	if targetURL == "" {
		targetURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	}
	handle := process.RunHandle{ContainerID: cID}
	if _, isolated := mgr.RuntimeForTier(r.Tier).(*process.SystemdRuntime); isolated {
		handle.PID = pid
	}
	mgr.Adopt(app.Slug, process.ProcessInfo{
		Slug:         app.Slug,
		AppID:        app.ID,
		Index:        r.Index,
		PID:          pid,
		Port:         port,
		Status:       process.StatusRunning,
		Tier:         r.Tier,
		Provider:     r.Provider,
		EndpointURL:  targetURL,
		WorkerID:     cID,
		AppVersion:   r.AppVersion,
		DeploymentID: derefInt64(r.DeploymentID),
		LogRunID:     logRunID,
	}, handle)
	if err := prx.RegisterReplica(app.Slug, r.Index, targetURL, recoveredRouteTransport(prx, store, r, nil, targetURL), derefInt64(r.DeploymentID), app.ID); err != nil {
		slog.Error("recovery: register docker proxy", "slug", app.Slug, "idx", r.Index, "err", err)
		return false
	}
	slog.Info("recovery: adopted docker container", "slug", app.Slug, "idx", r.Index, "pid", pid)
	return true
}

// FargateTaskSweeper is implemented by fargate.Runtime to support the orphan
// sweep. It lists all ShinyHub-managed tasks on the cluster (StartedBy="shinyhub"),
// stops individual tasks by ARN, and reports the runtime's own worker identity
// so the sweep builds the correct handle prefix for live-set lookup.
// fargate.Runtime satisfies this interface.
type FargateTaskSweeper interface {
	ListManagedTasks(ctx context.Context) ([]process.TaskRef, error)
	StopTask(ctx context.Context, arn string) error
	WorkerID() string
}

type fargateTaskTerminationObserver interface {
	TaskStopped(ctx context.Context, arn string) (bool, error)
}

type taskInventoryStabilizer interface {
	TaskInventoryStabilizationWindow() time.Duration
}

type taskInventoryPoller interface {
	TaskInventoryPollInterval() time.Duration
}

type taskSweepScoper interface {
	TaskSweepScope() string
}

// FenceOrphanScheduleTasksForTiers stops and then observes the disappearance
// of every ECS one-shot producer left by an earlier owner. A successful StopTask
// response is not enough: ECS may keep the task alive during its stop grace, so
// this loops until inventory proves no producer remains or ctx expires.
func FenceOrphanScheduleTasksForTiers(ctx context.Context, mgr *process.Manager, tierNames []string) error {
	if len(tierNames) == 0 {
		tierNames = []string{""}
	}
	seenScopes := make(map[string]struct{})
	for _, tierName := range tierNames {
		sweeper, ok := mgr.RuntimeForTier(tierName).(FargateTaskSweeper)
		if !ok {
			continue
		}
		observer, ok := sweeper.(fargateTaskTerminationObserver)
		if !ok {
			return fmt.Errorf("schedule task runtime for tier %q cannot observe physical task termination", tierName)
		}
		if scoped, ok := sweeper.(taskSweepScoper); ok {
			if scope := scoped.TaskSweepScope(); scope != "" {
				if _, seen := seenScopes[scope]; seen {
					continue
				}
				seenScopes[scope] = struct{}{}
			}
		}
		stableFor := 2 * time.Second
		if configured, ok := sweeper.(taskInventoryStabilizer); ok {
			stableFor = configured.TaskInventoryStabilizationWindow()
		}
		pollEvery := 500 * time.Millisecond
		if configured, ok := sweeper.(taskInventoryPoller); ok {
			pollEvery = configured.TaskInventoryPollInterval()
		}
		pendingStops := make(map[string]struct{})
		var emptySince time.Time
		for {
			tasks, err := sweeper.ListManagedTasks(ctx)
			if err != nil {
				return fmt.Errorf("list orphan schedule tasks for tier %q: %w", tierName, err)
			}
			producers := make([]process.TaskRef, 0)
			for _, task := range tasks {
				if task.Labels[process.LabelKind] == process.KindScheduleRun {
					producers = append(producers, task)
				}
			}
			for _, task := range producers {
				if _, alreadyStopped := pendingStops[task.ARN]; !alreadyStopped {
					if err := sweeper.StopTask(ctx, task.ARN); err != nil {
						return fmt.Errorf("stop orphan schedule task %s for tier %q: %w", task.ARN, tierName, err)
					}
					pendingStops[task.ARN] = struct{}{}
					slog.Info("task publication fence: stopping orphan producer", "arn", task.ARN, "tier", tierName)
				}
			}
			for arn := range pendingStops {
				stopped, err := observer.TaskStopped(ctx, arn)
				if err != nil {
					return fmt.Errorf("observe orphan schedule task %s for tier %q: %w", arn, tierName, err)
				}
				if stopped {
					delete(pendingStops, arn)
				}
			}
			if len(producers) == 0 && len(pendingStops) == 0 {
				if emptySince.IsZero() {
					emptySince = time.Now()
				}
				if time.Since(emptySince) >= stableFor {
					break
				}
			} else {
				emptySince = time.Time{}
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("wait for orphan schedule tasks on tier %q: %w", tierName, ctx.Err())
			case <-time.After(pollEvery):
			}
		}
	}
	return nil
}

// SweepOrphanFargateTasks stops ECS tasks not currently owned by any live
// replica in the Manager. It must run AFTER RecoverProcesses so tasks the
// Manager re-adopted are protected. A nil sweeper is a no-op.
//
// Tasks are identified by a handle of the form "<workerID>/<task-arn>" in the
// Manager's running-container-ID set. The workerID is obtained from the sweeper
// so both Fargate ("fargate/<arn>") and EC2 ("ecs-ec2/<arn>") handles are
// correctly matched against live replicas.
func SweepOrphanFargateTasks(ctx context.Context, mgr *process.Manager, sweeper FargateTaskSweeper) {
	if sweeper == nil {
		return
	}
	tasks, err := sweeper.ListManagedTasks(ctx)
	if err != nil {
		slog.Error("fargate sweep: list managed tasks", "err", err)
		return
	}
	live := mgr.RunningContainerIDs()
	workerID := sweeper.WorkerID()
	removed := 0
	for _, t := range tasks {
		handle := workerID + "/" + t.ARN
		if live[handle] {
			continue
		}
		if err := sweeper.StopTask(ctx, t.ARN); err != nil {
			slog.Warn("fargate sweep: stop orphan task", "arn", t.ARN, "err", err)
			continue
		}
		removed++
		slog.Info("fargate sweep: stopped orphan task", "arn", t.ARN)
	}
	if removed > 0 {
		slog.Info("fargate sweep: complete", "removed", removed)
	}
}

// ContainerSweeper is implemented by DockerRuntime so the startup sweep can
// enumerate and delete ShinyHub-managed containers. Native runtime does not
// implement it; callers pass nil and the sweep is skipped.
type ContainerSweeper interface {
	ListByLabel(labelFilter string) ([]process.ContainerInfo, error)
	RemoveHandle(process.RunHandle) error
}

// containerSweepScoper lets runtimes that share one backing container daemon
// expose a stable deduplication key. DockerRuntime uses its daemon endpoint, so
// multiple configured tiers do not enumerate and sweep the same daemon twice.
type containerSweepScoper interface {
	ContainerSweepScope() string
}

// FenceOrphanScheduleContainersForTiers synchronously removes every local
// container producer left by a previous control-plane owner. Unlike the later
// best-effort replica sweep, this is a correctness barrier: callers must not
// admit consumers when enumeration or removal is uncertain.
func FenceOrphanScheduleContainersForTiers(mgr *process.Manager, tierNames []string) error {
	if len(tierNames) == 0 {
		tierNames = []string{""}
	}
	seenScopes := make(map[string]struct{})
	for _, tierName := range tierNames {
		sweeper, ok := mgr.RuntimeForTier(tierName).(ContainerSweeper)
		if !ok {
			continue
		}
		if scoped, ok := sweeper.(containerSweepScoper); ok {
			if scope := scoped.ContainerSweepScope(); scope != "" {
				if _, seen := seenScopes[scope]; seen {
					continue
				}
				seenScopes[scope] = struct{}{}
			}
		}
		containers, err := sweeper.ListByLabel(process.ManagedContainerFilterJSON)
		if err != nil {
			return fmt.Errorf("list orphan schedule containers for tier %q: %w", tierName, err)
		}
		for _, c := range containers {
			if c.Labels[process.LabelKind] != process.KindScheduleRun {
				continue
			}
			if err := sweeper.RemoveHandle(process.RunHandle{ContainerID: c.ID}); err != nil {
				return fmt.Errorf("remove orphan schedule container %s for tier %q: %w", c.ID, tierName, err)
			}
			slog.Info("container publication fence: removed orphan producer",
				"container", c.ID, "slug", c.Labels[process.LabelSlug], "tier", tierName)
		}
	}
	return nil
}

// SweepOrphanContainersForTiersWithGenerations protects durable generation
// identities as well as adopted workers. Ledger cleanup owns their retirement;
// the broad sweep must not destroy a parent-held generation or an unconfirmed
// cleanup identity. Failure to read that ledger prevents destructive sweeping.
func SweepOrphanContainersForTiersWithGenerations(store *db.Store, mgr *process.Manager, tierNames []string) error {
	protected := make(map[string]bool)
	apps, err := store.ListApps(0, 0)
	if err != nil {
		return fmt.Errorf("load generation container owners: %w", err)
	}
	for _, app := range apps {
		rows, err := store.ListDeploymentReplicas(app.ID)
		if err != nil {
			return fmt.Errorf("load generation identities for %s: %w", app.Slug, err)
		}
		for _, row := range rows {
			if row.WorkerID != "" {
				protected[row.WorkerID] = true
			}
		}
	}
	return sweepOrphanContainersForTiers(mgr, tierNames, protected)
}

// SweepOrphanContainersForTiers sweeps every registered container-backed tier.
// It complements durable per-replica recovery; it is not ownership proof. The
// error joins every tier's failure, so a caller can tell that an orphan may
// still be running.
func SweepOrphanContainersForTiers(mgr *process.Manager, tierNames []string) error {
	return sweepOrphanContainersForTiers(mgr, tierNames, nil)
}

func sweepOrphanContainersForTiers(mgr *process.Manager, tierNames []string, protected map[string]bool) error {
	if len(tierNames) == 0 {
		tierNames = []string{""}
	}
	seenScopes := make(map[string]struct{})
	var errs []error
	for _, tierName := range tierNames {
		sweeper, ok := mgr.RuntimeForTier(tierName).(ContainerSweeper)
		if !ok {
			continue
		}
		if scoped, ok := sweeper.(containerSweepScoper); ok {
			if scope := scoped.ContainerSweepScope(); scope != "" {
				if _, seen := seenScopes[scope]; seen {
					continue
				}
				seenScopes[scope] = struct{}{}
			}
		}
		if err := sweepOrphanContainers(mgr, sweeper, protected); err != nil {
			errs = append(errs, fmt.Errorf("tier %q: %w", tierName, err))
		}
	}
	return errors.Join(errs...)
}

// SweepOrphanContainers removes ShinyHub-managed containers that no live
// replica owns. It must run AFTER RecoverProcesses, so containers the Manager
// re-adopted are protected. One-shot schedule containers are deliberately
// never adopted: a successor force-removes them here before opening consumer
// admission, so an orphan producer cannot keep mutating startup data after
// failover. A nil sweeper (native runtime) is a no-op. The error reports a
// listing failure or any orphan that could not be removed, each of which
// leaves an unowned container possibly still running.
func SweepOrphanContainers(mgr *process.Manager, sweeper ContainerSweeper) error {
	return sweepOrphanContainers(mgr, sweeper, nil)
}

func sweepOrphanContainers(mgr *process.Manager, sweeper ContainerSweeper, protected map[string]bool) error {
	if sweeper == nil {
		return nil
	}
	containers, err := sweeper.ListByLabel(process.ManagedContainerFilterJSON)
	if err != nil {
		slog.Error("container sweep: list", "err", err)
		return fmt.Errorf("list managed containers: %w", err)
	}
	var errs []error
	live := mgr.RunningContainerIDs()
	removed := 0
	for _, c := range containers {
		if live[c.ID] || protected[c.ID] {
			continue
		}
		if err := sweeper.RemoveHandle(process.RunHandle{ContainerID: c.ID}); err != nil {
			slog.Warn("container sweep: remove orphan",
				"container", c.ID, "slug", c.Labels[process.LabelSlug], "err", err)
			errs = append(errs, fmt.Errorf("remove orphan container %s: %w", c.ID, err))
			continue
		}
		removed++
		slog.Info("container sweep: removed orphan",
			"container", c.ID, "slug", c.Labels[process.LabelSlug])
	}
	if removed > 0 {
		slog.Info("container sweep: complete", "removed", removed)
	}
	return errors.Join(errs...)
}

func markRecoveryStopped(store *db.Store, slug string) {
	if err := store.UpdateAppStatus(db.UpdateAppStatusParams{Slug: slug, Status: "stopped"}); err != nil {
		slog.Error("process recovery: mark stopped", "slug", slug, "err", err)
	}
}

// markRecoveryDown handles an app whose replicas were all confirmed dead after a
// restart (their processes did not survive). It marks the app "hibernated" so the
// warm-restore pass re-boots and re-freezes it - pre-warming it exactly like an
// app that was already hibernated - rather than stranding a previously-running
// app in a dead "stopped" that never comes back on its own. With warm-wake off
// (no restore pass) the "hibernated" status still lets the next request cold-wake
// it. A genuinely-broken app fails to boot and is surfaced as "crashed".
func markRecoveryDown(store *db.Store, slug string) {
	if err := store.MarkRecoveryHibernated(slug); err != nil {
		slog.Error("process recovery: mark hibernated", "slug", slug, "err", err)
	}
}

// cleanupElasticDeploymentGenerations stops every native worker identity
// recorded for app's elastic deployment generations and deletes each row as
// its own stop is confirmed, at per-worker rather than per-deployment
// granularity: one worker in a generation failing to stop no longer blocks
// deleting the others that did. Client bindings are process-local, so a
// recovered elastic worker is torn down here rather than adopted as a fixed
// replica. A row this pass cannot confirm stopped is queued onto the
// watcher's pendingStops retry loop when it names a local native process
// (kind pendingStopElasticRecovery); a remote or container-backed row is left
// alone instead, since its durability is the container/tier sweep, not this
// queue. Before touching anything, it raises the proxy's per-app slot
// sequence past every recorded index, so a demand spawn after recovery can
// never reuse a slot ID still named by a row this pass could not clear.
func cleanupElasticDeploymentGenerations(store *db.Store, mgr *process.Manager, prx *proxy.Proxy, app *db.App, queue pendingStopQueue) bool {
	rows, err := store.ListDeploymentReplicas(app.ID)
	if err != nil {
		return false
	}
	if prx != nil {
		maxIndex := -1
		for _, row := range rows {
			if row.Index > maxIndex {
				maxIndex = row.Index
			}
		}
		if maxIndex >= 0 {
			prx.SeedSlotSeq(app.Slug, maxIndex+1)
		}
	}
	ok := true
	// clearIdentity deletes a row whose worker is confirmed stopped.
	clearIdentity := func(row *db.DeploymentReplica) {
		if row.PID == nil {
			// No PID was ever recorded for this row, so there is no process to
			// stop; the row itself is all that is left to clear.
			if derr := store.DeletePIDlessDeploymentReplica(app.ID, row.DeploymentID, row.Index); derr != nil {
				slog.Error("elastic recovery: delete pid-less worker identity", "slug", app.Slug, "deployment_id", row.DeploymentID, "index", row.Index, "err", derr)
				ok = false
			}
			return
		}
		if derr := store.DeleteDeploymentReplicaIdentity(app.ID, row.DeploymentID, row.Index, *row.PID); derr != nil {
			slog.Error("elastic recovery: delete confirmed worker identity", "slug", app.Slug, "deployment_id", row.DeploymentID, "index", row.Index, "err", derr)
			ok = false
		}
	}
	for _, row := range rows {
		id := row.DeploymentID
		if isolated, isIsolated := mgr.RuntimeForTier(row.Tier).(*process.SystemdRuntime); isIsolated {
			if row.Provider != "native" || row.WorkerID == "" || isolated.RemoveContainer(row.WorkerID) != nil {
				slog.Error("elastic recovery: isolated native worker stop is unconfirmed", "slug", app.Slug, "worker_id", row.WorkerID)
				ok = false
				continue
			}
			clearIdentity(row)
			continue
		}
		_, nativeTier := mgr.RuntimeForTier(row.Tier).(*process.NativeRuntime)
		localWorkerID := row.WorkerID == "" || (row.PID != nil && row.WorkerID == strconv.Itoa(*row.PID))
		if !nativeTier || !localWorkerID || (row.Provider != "" && row.Provider != "native") {
			// Not this pass's to confirm: a remote or container-backed
			// identity is reconciled by the tier's own inventory or the
			// container sweep, neither of which this loop can perform.
			slog.Error("elastic recovery: cannot confirm remote worker termination", "slug", app.Slug, "worker_id", row.WorkerID, "provider", row.Provider)
			ok = false
			continue
		}
		if !stopRecordedNativeReplica(store, app, row.PID, row.Provider, &id, row.ProcessStartIdentity) {
			ok = false
			if row.PID != nil && queue != nil {
				queue.QueuePendingStop(PendingStopEntry{
					Kind: pendingStopElasticRecovery, Slug: app.Slug, Index: row.Index,
					AppID: app.ID, DeploymentID: row.DeploymentID, PID: *row.PID, ProcessStartIdentity: row.ProcessStartIdentity,
					Reason: "recorded native worker identity did not stop during recovery",
				})
			}
			continue
		}
		clearIdentity(row)
	}
	return ok
}

// stopQuarantinedReplica retains identity until exit is confirmed. Recorded
// native identities are checked against their deployment before signalling.
func stopQuarantinedReplica(store *db.Store, mgr *process.Manager, app *db.App, r *db.Replica) bool {
	if !stopRecordedReplica(store, mgr, app, r) {
		return false
	}
	if _, err := store.ClearReplicaRuntimeIdentityIfCurrent(app.ID, r.Index, db.ReplicaRuntimeIdentity{
		PID: derefInt(r.PID), Port: derefInt(r.Port), EndpointURL: r.EndpointURL,
		WorkerID: r.WorkerID, DeploymentID: derefInt64(r.DeploymentID),
	}); err != nil {
		slog.Warn("producer quarantine: clear stopped consumer identity", "slug", app.Slug, "index", r.Index, "err", err)
		return false
	}
	return true
}

// A full replacement owns its own cleanup. Failed live updates only count
// once the resize was claimed, since applying resource limits can fail first.
func unfinishedLiveResize(app *db.App) bool {
	seq, last := app.RedeploySeqLaunched, app.LastRedeploy
	if last == nil {
		return seq > 0 && app.RedeployFullSeq == 0
	}
	if app.RedeployFullSeq > last.Seq {
		return false
	}
	return last.Seq < seq || (last.Seq == seq && last.Outcome == db.RedeployFailed && app.RedeployClaimSeq == seq)
}

// DiscardInterruptedResize runs at startup or under the app operation lock.
// A completed roll can leave its activation ID on a canonical worker.
// Callers fence live activations before retiring a draining worker.
func DiscardInterruptedResize(store *db.Store, mgr *process.Manager, app *db.App, r *db.Replica) error {
	growing := r.DesiredState == db.ReplicaDesiredGrowing && r.ActivationID == nil
	if r.AppID != app.ID || (!growing && r.DesiredState != "draining") {
		return errors.New("not an interrupted resize")
	}
	if err := ConfirmResizeStop(store, mgr, app, r); err != nil {
		return err
	}
	if r.DesiredState == "draining" {
		return store.DiscardDrain(r, app.Replicas)
	}
	return store.DiscardScaleUp(r)
}

// ConfirmResizeStop verifies an interrupted or unadopted worker against
// its recorded identity. The caller holds the app lock or owns startup.
func ConfirmResizeStop(store *db.Store, mgr *process.Manager, app *db.App, r *db.Replica) error {
	if live, ok := mgr.GetReplica(app.Slug, r.Index); ok &&
		(live.PID != derefInt(r.PID) || live.WorkerID != r.WorkerID || live.EndpointURL != r.EndpointURL ||
			live.DeploymentID != derefInt64(r.DeploymentID)) {
		return fmt.Errorf("resize worker %d changed", r.Index)
	}
	if !r.PendingRemoval() && !stopRecordedReplica(store, mgr, app, r) {
		return fmt.Errorf("cannot confirm stop of resize worker %d", r.Index)
	}
	return nil
}

// A completed roll can leave its activation ID on a regular pool member.
// While the roll still owns the slot, its coordinator decides when to drain.
func interruptedPoolDrain(store *db.Store, app *db.App, r *db.Replica) bool {
	if r.Index >= app.Replicas || r.Status != db.ReplicaStatusRunning || r.DesiredState != "draining" {
		return false
	}
	if r.ActivationID == nil {
		return true
	}
	a, err := store.GetScheduleActivation(*r.ActivationID)
	return err == nil && !isNonterminalActivationStatus(a.Status)
}

// A live container without complete labels cannot prove a slot vacant.
// One-shot jobs share the app slug but never own a replica index.
func mayOwnSlot(labels map[string]string, slug string, index int) bool {
	if labels[process.LabelKind] == process.KindScheduleRun {
		return false
	}
	name, slot := labels[process.LabelSlug], labels[process.LabelReplicaIndex]
	return name == "" || (name == slug && (slot == "" || slot == strconv.Itoa(index)))
}

func recoverDockerDrain(store *db.Store, mgr *process.Manager, prx *proxy.Proxy, app *db.App,
	r *db.Replica, lister ContainerLister, containers []process.ContainerInfo, logRunID string,
) (alive, stopped bool) {
	alive = recoverContainerReplica(store, mgr, prx, app, r, lister, containers, logRunID)
	if !alive && !dockerConfirmsExit(containers, app.Slug, r) {
		return false, false
	}
	if err := store.RecoverReplicaDrain(r, app.Replicas, !alive, prx.ReplicaTargetURL(app.Slug, r.Index)); err != nil {
		slog.Warn("recovery: reconcile docker drain", "slug", app.Slug, "idx", r.Index, "err", err)
		return alive, false
	}
	return alive, !alive
}

func dockerConfirmsExit(containers []process.ContainerInfo, slug string, r *db.Replica) bool {
	if containers == nil || r.WorkerID == "" {
		return false
	}
	for _, c := range containers {
		if c.State == "exited" || c.State == "dead" {
			continue
		}
		if c.ID == r.WorkerID || mayOwnSlot(c.Labels, slug, r.Index) {
			return false
		}
	}
	return true
}

type workerInventory interface {
	InventoryForWorker(context.Context, string) ([]process.InventoryItem, error)
}

// A worker tier can report a successful inventory while the owner is down.
// Managed services without per-worker inventories enumerate the whole tier.
func recordedInventory(ctx context.Context, inv process.ReplicaInventory, workerID string) ([]process.InventoryItem, error) {
	if scoped, ok := inv.(workerInventory); ok {
		return scoped.InventoryForWorker(ctx, workerID)
	}
	return inv.Inventory(ctx)
}

func stopRecordedReplica(store *db.Store, mgr *process.Manager, app *db.App, r *db.Replica) bool {
	if _, ok := mgr.GetReplica(app.Slug, r.Index); !ok {
		// A confirmed stop clears the identity. There is no owner to
		// query when the watcher boots the replacement.
		if r.Status == "stopped" && r.WorkerID == "" && r.EndpointURL == "" && r.PID == nil && r.Port == nil {
			return true
		}
		rt := mgr.RuntimeForTier(r.Tier)
		handle := process.RunHandle{}
		found := false
		if inv, ok := rt.(process.ReplicaInventory); ok {
			ctx, cancel := context.WithTimeout(context.Background(), inventoryRecoveryTimeout)
			items, err := recordedInventory(ctx, inv, r.WorkerID)
			cancel()
			var partial *process.PartialInventoryError
			if errors.As(err, &partial) {
				for _, workerID := range partial.Workers {
					if workerID == r.WorkerID {
						return false
					}
				}
			} else if err != nil {
				return false
			}
			depID := ""
			if r.DeploymentID != nil {
				depID = strconv.FormatInt(*r.DeploymentID, 10)
			}
			item, ambiguous := matchInventoryItem(items, app.Slug, r.Index, depID, r.WorkerID)
			if ambiguous {
				slog.Warn("recovery: ambiguous replica; retaining runtime identity", "slug", app.Slug, "idx", r.Index, "worker_id", r.WorkerID)
				return false
			}
			if item != nil {
				handle.ContainerID = item.WorkerID + "/" + item.ContainerID
				found = true
			}
		} else if lister, ok := rt.(ContainerLister); ok {
			containers, err := lister.ListByLabel(`{"label":["` + process.LabelSlug + `=` + app.Slug + `"]}`)
			if err != nil {
				return false
			}
			for _, container := range containers {
				// Labels identify a slot, but a restart may reuse them for another
				// incarnation. Stop only the durable container identity when known.
				if r.WorkerID != "" && container.ID != r.WorkerID {
					continue
				}
				if container.Labels[process.LabelSlug] != app.Slug {
					continue
				}
				if container.Labels[process.LabelReplicaIndex] != strconv.Itoa(r.Index) {
					continue
				}
				if r.DeploymentID != nil && container.Labels[process.LabelDeploymentID] != strconv.FormatInt(*r.DeploymentID, 10) {
					continue
				}
				if found {
					return false
				} // ambiguous runtime identity
				handle.ContainerID = container.ID
				found = true
				if _, isolated := rt.(*process.SystemdRuntime); isolated {
					handle.PID, err = lister.InspectPID(container.ID)
					if err != nil {
						return false
					}
				}
			}
		} else {
			if r.Provider != "native" && r.Provider != "" && (r.EndpointURL != "" || r.WorkerID != "") {
				return false
			}
			if !stopRecordedNativeReplica(store, app, r.PID, r.Provider, r.DeploymentID) {
				return false
			}
		}
		if found {
			mgr.Adopt(app.Slug, process.ProcessInfo{Slug: app.Slug, AppID: app.ID, Index: r.Index,
				PID: handle.PID, Status: process.StatusRunning, Tier: r.Tier, Provider: r.Provider,
				EndpointURL: r.EndpointURL, WorkerID: r.WorkerID, DeploymentID: derefInt64(r.DeploymentID)}, handle)
		}
	}
	if _, ok := mgr.GetReplica(app.Slug, r.Index); ok {
		if err := mgr.StopReplicaConfirmed(app.Slug, r.Index); err != nil && !errors.Is(err, process.ErrReplicaNotFound) {
			slog.Warn("recovery: stop consumer unconfirmed", "slug", app.Slug, "index", r.Index, "err", err)
			return false
		}
	}
	return true
}
