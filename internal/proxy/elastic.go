package proxy

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/proxytrust"
	"github.com/rvben/shinyhub/internal/safego"
)

// clientSlot tracks the live state of one client's binding to an elastic worker.
// It is stored in p.clients[slug][clientID].
//
// slotID is set once at creation (bind) and never mutated, so it is safe to read
// under p.mu.RLock. liveConns and releaseTimer are the per-connection accounting
// state, guarded by cs.mu so a client's open/close bookkeeping runs under a
// per-client lock rather than the global pool write lock - letting unrelated
// clients and unrelated slugs proceed in parallel on the routing hot path.
//
// LOCK ORDERING: acquire p.mu (read or write), or an accounting read stripe,
// before cs.mu. Never acquire p.mu while holding cs.mu or an accounting stripe.
// p.mu.Lock excludes both kinds of reader, so lifecycle writers can access
// liveConns/releaseTimer without taking cs.mu. Concurrent readers take cs.mu
// whenever they access those mutable fields.
type clientSlot struct {
	slotID       int
	mu           sync.Mutex
	liveConns    int
	releaseTimer *time.Timer
}

// open records a newly-opened connection for this client: it cancels any pending
// grace timer (a reconnecting client must not have its worker reclaimed) and
// increments liveConns. The caller must hold p.mu or an accounting stripe; open takes
// cs.mu internally so it is safe on the shared-lock hot path.
func (cs *clientSlot) open() {
	cs.mu.Lock()
	if cs.releaseTimer != nil {
		cs.releaseTimer.Stop()
		cs.releaseTimer = nil
	}
	cs.liveConns++
	cs.mu.Unlock()
}

// clientGraceTTL is the grace window between the last connection close and
// worker retirement. A var (not const) so tests can shorten it to milliseconds.
var clientGraceTTL = 15 * time.Second

// clientCookiePrefix is the name prefix for the per-slug client-id cookie.
// The full name is clientCookiePrefix + slug.
const clientCookiePrefix = "shinyhub_cid_"

// clientUserTag identifies the authenticated principal a client-id cookie is
// bound to. access.Middleware (which wraps the /app/ handler) puts the user in
// the request context, so an authenticated request tags the cid with its user
// ID; an anonymous request (public app) uses a shared "anon" tag. Binding the
// cid to the user is what stops a shared/kiosk browser from routing a
// subsequently logged-in user to the previous user's dedicated worker: a cid
// signed for one user fails verification for another, who then gets a fresh one.
func clientUserTag(r *http.Request) string {
	if u := auth.UserFromContext(r.Context()); u != nil && u.ID != 0 {
		return strconv.FormatInt(u.ID, 10)
	}
	return "anon"
}

// signClientValue returns the signed client-cookie value "<idhex>.<hmac16>".
// The HMAC-SHA256 binds slug, the user tag, and idhex so a value cannot be
// replayed across apps, across users, or with a modified id.
func signClientValue(key []byte, slug, userTag, idhex string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(slug))
	mac.Write([]byte{0x00})
	mac.Write([]byte(userTag))
	mac.Write([]byte{0x00})
	mac.Write([]byte(idhex))
	return idhex + "." + hex.EncodeToString(mac.Sum(nil))[:16]
}

// verifyClientValue parses and authenticates a signed client-cookie value
// against the given user tag. Returns (idhex, true) when the value has the
// expected format and the HMAC matches; otherwise returns ("", false).
func verifyClientValue(key []byte, slug, userTag, value string) (string, bool) {
	idhex, _, found := strings.Cut(value, ".")
	if !found {
		return "", false
	}
	// Recompute the expected signed form and compare with hmac.Equal to
	// prevent timing-based side-channel attacks.
	expected := signClientValue(key, slug, userTag, idhex)
	if !hmac.Equal([]byte(value), []byte(expected)) {
		return "", false
	}
	return idhex, true
}

// clientID returns the stable client identifier for this request and slug.
// When the request carries a valid signed (or, in unsigned mode, bare) cid
// cookie the stored id is returned with isNew=false. When absent or tampered,
// a fresh random 128-bit id (32 hex chars) is returned with isNew=true.
func (p *Proxy) clientID(r *http.Request, slug string) (id string, isNew bool) {
	// Stateless analytical calls have no browser cookies. Scope their worker
	// affinity to the authenticated principal and exact serving deployment.
	// This key is longer than any unsigned browser client ID.
	if pin, delegated := delegatedAnalytics(r, slug); delegated {
		if u := auth.UserFromContext(r.Context()); u != nil {
			supportID := ""
			if u.SupportSession != nil {
				supportID = u.SupportSession.ID
			}
			return fmt.Sprintf("analytics/%016x/%016x/%d/%q/%q", pin.appID, pin.deploymentID, u.ID, u.ServiceAccountKey, supportID), false
		}
	}
	cookieName := clientCookiePrefix + slug
	if c, err := r.Cookie(cookieName); err == nil && c.Value != "" {
		if key := p.stickySecretBytes(); len(key) > 0 {
			if idhex, ok := verifyClientValue(key, slug, clientUserTag(r), c.Value); ok {
				return idhex, false
			}
			// Tampered or invalid - fall through to generate a new id.
		} else {
			// Unsigned mode: accept a bare 32-hex-char id (no signature).
			if len(c.Value) == 32 {
				return c.Value, false
			}
		}
	}

	// Generate a fresh random 128-bit id.
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand failure is extremely rare; panic is appropriate here
		// because the system's entropy source is broken.
		panic("proxy: crypto/rand failure: " + err.Error())
	}
	return hex.EncodeToString(buf), true
}

// setClientCookie writes the client-id cookie onto w. The cookie value is
// signed when a sticky secret is configured; otherwise the bare id is stored.
// Cookie attributes (Path, HttpOnly, SameSite, Secure) mirror the sticky
// routing cookie exactly: Secure is set when the request was received over
// HTTPS (as determined by X-Forwarded-Proto, trusted only from configured
// proxy CIDRs).
func (p *Proxy) setClientCookie(w http.ResponseWriter, r *http.Request, slug, id string) {
	var value string
	if key := p.stickySecretBytes(); len(key) > 0 {
		value = signClientValue(key, slug, clientUserTag(r), id)
	} else {
		value = id
	}
	http.SetCookie(w, &http.Cookie{
		Name:     clientCookiePrefix + slug,
		Value:    value,
		Path:     "/app/" + slug + "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		// Mirror the sticky routing cookie's scheme-aware policy: Secure over
		// HTTPS so the cookie is never sent in cleartext. X-Forwarded-Proto is
		// trusted only from configured proxy CIDRs.
		Secure: proxytrust.Scheme(r, p.trustedProxyNets()) == "https",
	})
}

// poolIsElastic reports whether pool is in demand-driven (elastic) mode.
// A pool created by an existing SetPoolSize/SetPoolCap caller has a zero-value
// mode (""), which is intentionally treated as multiplex so the existing
// single-slot behaviour is byte-for-byte unchanged.
func poolIsElastic(pool *backendPool) bool {
	return pool.mode == config.IsolationGrouped || pool.mode == config.IsolationPerSession
}

// workerStates returns a snapshot of every worker in the elastic pool as a
// []workerState that the pure decide() function consumes. Callers must hold
// the pool lock (p.mu) for the duration of the call.
func (pool *backendPool) workerStates() []workerState {
	return pool.workerStatesForClient(-1)
}

func (pool *backendPool) workerStatesForClient(pinnedSlot int) []workerState {
	if len(pool.workers) == 0 {
		return nil
	}
	out := make([]workerState, 0, len(pool.workers))
	for _, w := range pool.workers {
		status := w.status
		if w.draining.Load() && w.slotID != pinnedSlot {
			status = workerDraining
		}
		out = append(out, workerState{
			slotID:          w.slotID,
			assignedClients: w.assignedClients,
			status:          status,
		})
	}
	return out
}

// allocateSlotID returns the next monotonically increasing slot ID for this
// pool. IDs are never reused within a pool's lifetime, so a routing pin
// referencing a removed slot is always stale. Callers must hold the pool lock.
func (pool *backendPool) allocateSlotID() int {
	id := pool.nextSlotID
	pool.nextSlotID++
	return id
}

// addElasticWorker inserts a replicaBackend into the elastic workers map.
// r.slotID must already be set (via allocateSlotID). Callers must hold the
// pool lock.
func addElasticWorker(pool *backendPool, r *replicaBackend) {
	if pool.workers == nil {
		pool.workers = make(map[int]*replicaBackend)
	}
	pool.workers[r.slotID] = r
}

// removeElasticWorker removes the worker identified by slotID from the elastic
// workers map. It is a no-op for unknown slot IDs. Callers must hold the pool
// lock.
func removeElasticWorker(pool *backendPool, slotID int) {
	if w := pool.workers[slotID]; w != nil {
		w.assignedClients = 0
	}
	delete(pool.workers, slotID)
}

// ReconcileElasticWarmSpares converges an elastic pool on its configured count
// of never-used warm workers. Missing spares are reserved and spawned; excess
// spares are retired. Workers that have ever been assigned are never counted or
// recycled, preventing state from crossing client identities.
func (p *Proxy) ReconcileElasticWarmSpares(slug string) {
	p.reconcileElasticWarmSpares(slug, nil)
}

// ReconcileElasticWarmSparesAtEpoch is the delayed-work variant. It no-ops if
// Deregister has invalidated the pool generation since the retry was scheduled.
func (p *Proxy) ReconcileElasticWarmSparesAtEpoch(slug string, epoch uint64) {
	p.reconcileElasticWarmSpares(slug, &epoch)
}

func (p *Proxy) reconcileElasticWarmSpares(slug string, expectedEpoch *uint64) {
	p.mu.Lock()
	if expectedEpoch != nil && p.poolEpoch[slug] != *expectedEpoch {
		p.mu.Unlock()
		return
	}
	pool := p.pools[slug]
	if pool == nil || pool.publicationPending || !poolIsElastic(pool) || pool.settingsDraining {
		p.mu.Unlock()
		return
	}
	var spareIDs, retireableSpareIDs []int
	active := 0
	for id, w := range pool.workers {
		if w.status != workerDraining && !w.draining.Load() {
			active++
		}
		if w.spare && !w.everAssigned && w.assignedClients == 0 && w.status != workerDraining && !w.draining.Load() {
			spareIDs = append(spareIDs, id)
			if w.status == workerRunning || w.status == workerSuspended {
				retireableSpareIDs = append(retireableSpareIDs, id)
			}
		}
	}
	sort.Ints(spareIDs)
	sort.Ints(retireableSpareIDs)

	var stopIDs []int
	surplus := len(spareIDs) - pool.warmSpareTarget
	for surplus > 0 && len(retireableSpareIDs) > 0 {
		id := retireableSpareIDs[len(retireableSpareIDs)-1]
		retireableSpareIDs = retireableSpareIDs[:len(retireableSpareIDs)-1]
		if w := pool.workers[id]; w != nil {
			w.status = workerDraining
			stopIDs = append(stopIDs, id)
			active--
			surplus--
		}
	}

	var starts []func()
	spawn := p.spawn
	if spawn != nil {
		missing := pool.warmSpareTarget - (len(spareIDs) - len(stopIDs))
		for missing > 0 && active < pool.maxWorkers {
			release, ok := p.ReserveStartupMemory(0)
			if !ok {
				break
			}
			id := pool.allocateSlotID()
			addElasticWorker(pool, &replicaBackend{
				slotID:       id,
				deploymentID: pool.activeDeploymentID,
				status:       workerBooting,
				spare:        true,
			})
			starts = append(starts, func() {
				defer release()
				spawn(slug, id)
			})
			missing--
			active++
		}
	}
	var terminate []func()
	for _, id := range stopIDs {
		if term := p.terminateWorkerLocked(slug, pool.workers[id]); term != nil {
			terminate = append(terminate, term)
		}
	}
	p.mu.Unlock()

	for _, term := range terminate {
		safego.Go("proxy elastic warm spare terminate", term)
	}
	for _, start := range starts {
		safego.Go("proxy elastic warm spare spawn", start)
	}
}

// BeginElasticSpareSuspend atomically claims a booted, still-unassigned warm
// reservation for freezing. While suspending it is not assignable, closing the
// race between admission and the runtime's freeze operation.
func (p *Proxy) BeginElasticSpareSuspend(slug string, slotID int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	pool := p.pools[slug]
	if pool == nil {
		return false
	}
	w := pool.workers[slotID]
	if w == nil || !w.spare || w.everAssigned || w.assignedClients != 0 || w.status != workerBooting {
		return false
	}
	w.status = workerSuspending
	return true
}

// IsUnassignedElasticWarmSpare reports whether a slot is still a pristine
// spare. Lifecycle uses it to avoid arming a client-lifetime timer before the
// worker has actually been consumed.
func (p *Proxy) IsUnassignedElasticWarmSpare(slug string, slotID int) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pool := p.pools[slug]
	if pool == nil {
		return false
	}
	w := pool.workers[slotID]
	return w != nil && w.spare && !w.everAssigned && w.assignedClients == 0
}

// MarkElasticWorkerResumed makes a successfully thawed spare routable.
func (p *Proxy) MarkElasticWorkerResumed(slug string, slotID int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	pool := p.pools[slug]
	if pool == nil {
		return false
	}
	w := pool.workers[slotID]
	if w == nil || w.status != workerResuming {
		return false
	}
	w.status = workerRunning
	return true
}

// reserveWorker atomically allocates a booting slot for a new elastic worker.
// It acquires the write lock, counts active (non-draining) workers, and
// returns -1 when the pool is not elastic or already at maxWorkers. Otherwise
// it inserts a placeholder workerBooting entry and returns its slotID.
//
// The caller MUST NOT hold p.mu when calling this function.
func (p *Proxy) reserveWorker(slug, _ string) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	pool, ok := p.pools[slug]
	if !ok || !poolIsElastic(pool) || pool.settingsDraining {
		return -1
	}

	// Count active (non-draining) workers: draining slots are leaving and do
	// not consume capacity for new reservations.
	active := 0
	for _, w := range pool.workers {
		if w.status != workerDraining && !w.draining.Load() {
			active++
		}
	}
	if active >= pool.maxWorkers {
		return -1
	}

	slotID := pool.allocateSlotID()
	addElasticWorker(pool, &replicaBackend{
		slotID:       slotID,
		deploymentID: pool.activeDeploymentID,
		status:       workerBooting,
	})
	return slotID
}

// bindClient records that clientID is assigned to slotID and increments the
// worker's assignedClients counter. Caller must NOT hold p.mu.
func (p *Proxy) bindClient(slug, clientID string, slotID int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bindClientLocked(slug, clientID, slotID)
}

// bindClientLocked records that clientID is assigned to slotID and increments
// the worker's assignedClients counter. A client that already holds a binding
// is migrated, not double-counted: the previous worker's count is decremented
// (it may be draining; a removed worker is simply gone) and any pending
// release timer is stopped so a stale grace expiry cannot fire against the
// new binding. When the migration empties the previous worker, terminate is
// dispatched here - the stopped timer was the only other path that would
// have reclaimed it. Caller MUST hold p.mu WRITE.
func (p *Proxy) bindClientLocked(slug, clientID string, slotID int) {
	pool := p.pools[slug]
	if old := p.lookupClientSlot(slug, clientID); old != nil {
		if old.slotID == slotID {
			return // already bound to this slot
		}
		if old.releaseTimer != nil {
			old.releaseTimer.Stop()
			old.releaseTimer = nil
		}
		if pool != nil {
			if w, ok := pool.workers[old.slotID]; ok {
				w.assignedClients--
				if w.assignedClients == 0 {
					// Dispatch via goroutine: the callback must never run
					// inline under the write lock (re-entry / deadlock).
					if term := p.retireWorkerLocked(slug, w); term != nil {
						safego.Go("proxy elastic client migrate terminate", term)
					}
				}
			}
		}
	}
	if p.clients[slug] == nil {
		p.clients[slug] = make(map[string]*clientSlot)
	}
	p.clients[slug][clientID] = &clientSlot{slotID: slotID}
	if pool != nil {
		if w, ok := pool.workers[slotID]; ok {
			if w.handoffReady && !w.everAssigned {
				w.handoffReady = false
				if p.warmSpareConsumed != nil {
					epoch := p.poolEpoch[slug]
					safego.Go("proxy elastic warm spare consumed", func() { p.warmSpareConsumed(slug, slotID, epoch) })
				}
			}
			w.assignedClients++
			w.everAssigned = true
			w.spare = false
		}
	}
}

// placement is the outcome of placeClient.
type placementKind int

const (
	placedBind           placementKind = iota // bound to slotID; serve the loading page
	placedSaturated                           // every worker at cap and max_workers reached: shed
	placedMemoryPressure                      // a new worker is needed but the memory floor is breached
	placedGone                                // pool vanished or turned non-elastic in the lock gap
)

type placement struct {
	kind         placementKind
	slotID       int    // valid when kind == placedBind
	deploymentID int64  // 0 while the bound worker is still booting
	releaseStart func() // held during the spawn callback for a new worker
	resume       bool   // a suspended spare was claimed; dispatch the resume callback
}

// placeClient atomically places a fresh elastic client. It re-runs decide()
// against the CURRENT pool state under the write lock - the caller's read-lock
// snapshot goes stale under a cold burst, where every concurrent client sees
// the same empty or under-capacity pool and would otherwise reserve its own
// worker. Serializing placement here is what packs a burst to grouped_size
// clients per booting worker and keeps the effective admission ceiling at
// max_workers x grouped_size instead of collapsing to max_workers.
//
// The outcome is one of: bind to an existing worker (ready or booting), or
// reserve a fresh booting slot and bind to it, or shed. Only a new start
// needs memory admission; binding to an existing worker proceeds under
// pressure. The caller dispatches any startup outside p.mu.
func (p *Proxy) placeClient(slug, clientID string) placement {
	p.mu.Lock()
	defer p.mu.Unlock()

	pool, ok := p.pools[slug]
	if !ok || !poolIsElastic(pool) {
		return placement{kind: placedGone}
	}

	// A concurrent request for the same client may have bound it in the gap
	// between the caller's RUnlock and this Lock; honor that binding.
	if cs := p.lookupClientSlot(slug, clientID); cs != nil {
		if w := pool.workers[cs.slotID]; w != nil && w.status != workerDraining {
			return placement{kind: placedBind, slotID: cs.slotID, deploymentID: w.deploymentID}
		}
	}

	if pool.settingsDraining {
		return placement{kind: placedGone}
	}

	d := decide(pool.workerStates(), pool.mode, pool.groupedSize, pool.maxWorkers, -1)
	switch d.kind {
	case decisionRoute, decisionBind:
		w := pool.workers[d.slotID]
		wasSuspended := w.status == workerSuspended
		p.bindClientLocked(slug, clientID, d.slotID)
		if wasSuspended {
			w.status = workerResuming
		}
		if w.status == workerRunning {
			// The worker became ready in the lock gap. The caller still serves
			// the loading page (it reloads and routes within seconds), so arm
			// the ghost-client grace timer now: RegisterElasticWorker's sweep
			// already ran and will never see this binding.
			p.armClientReleaseLocked(slug, clientID)
		}
		return placement{kind: placedBind, slotID: d.slotID, deploymentID: w.deploymentID, resume: wasSuspended}
	case decisionAllocate:
		release, ok := p.ReserveStartupMemory(0)
		if !ok {
			return placement{kind: placedMemoryPressure}
		}
		slotID := pool.allocateSlotID()
		addElasticWorker(pool, &replicaBackend{
			slotID: slotID,
			status: workerBooting,
		})
		p.bindClientLocked(slug, clientID, slotID)
		return placement{kind: placedBind, slotID: slotID, releaseStart: release}
	default: // decisionReject
		return placement{kind: placedSaturated}
	}
}

// clientConnOpened records that clientID has opened a new connection to its
// assigned worker. It cancels any pending release timer (a reconnecting client
// must not have its worker killed mid-session) and increments liveConns.
// Caller must NOT hold p.mu. Runs under an accounting read stripe plus cs.mu so
// unrelated clients open connections in parallel.
func (p *Proxy) clientConnOpened(slug, clientID string) {
	stripe := p.mu.accountingRLock(slug, clientID)
	defer stripe.RUnlock()
	if cs := p.lookupClientSlot(slug, clientID); cs != nil {
		cs.open()
	}
}

// graceExpiry returns the release-timer callback for one client. It runs under
// the exclusive p.mu WRITE lock, so it reads/writes liveConns and releaseTimer
// without cs.mu (see the clientSlot lock-ordering note). It re-checks that
// liveConns is still zero (a reconnect may have bumped it), removes the client
// slot, decrements the worker's assignedClients, and dispatches p.terminate (via
// goroutine, outside the lock) when the worker reaches zero assigned clients.
//
// armed is the clientSlot this timer was created for. A timer that fires
// after the client has been re-placed (bindClientLocked replaces the slot and
// stops the timer, but a callback already past Stop still runs) finds a
// DIFFERENT clientSlot under the same clientID and must not touch it: without
// the identity check a stale expiry would tear down the fresh binding.
func (p *Proxy) graceExpiry(slug, clientID string, armed *clientSlot) func() {
	return func() {
		p.mu.Lock()
		cs := p.lookupClientSlot(slug, clientID)
		if cs == nil || cs != armed {
			p.mu.Unlock()
			return
		}
		if cs.liveConns != 0 {
			// A reconnect bumped liveConns after the timer was scheduled. Its
			// cs.open() already cleared releaseTimer; clear our stale reference
			// too and leave the slot in place.
			cs.releaseTimer = nil
			p.mu.Unlock()
			return
		}
		slotID := cs.slotID
		cs.releaseTimer = nil

		// Remove the client slot.
		delete(p.clients[slug], clientID)
		if len(p.clients[slug]) == 0 {
			delete(p.clients, slug)
		}

		// Decrement the worker's assignedClients and optionally terminate.
		var term func()
		if pool, ok := p.pools[slug]; ok {
			if w, ok := pool.workers[slotID]; ok {
				w.assignedClients--
				if w.assignedClients == 0 {
					term = p.retireWorkerLocked(slug, w)
				}
			}
		}
		p.mu.Unlock()
		if term != nil {
			// Dispatch outside the lock to avoid re-entry / deadlock.
			safego.Go("proxy elastic grace expiry terminate", term)
		}
	}
}

// armClientReleaseLocked arms the grace-period release timer for a bound client
// that has no live connection (e.g. a ghost client at worker-ready time). It is
// a no-op when the client slot is absent, when liveConns is non-zero, or when a
// timer is already pending. The caller MUST hold p.mu WRITE, under which cs
// fields are touched without cs.mu.
func (p *Proxy) armClientReleaseLocked(slug, clientID string) {
	cs := p.lookupClientSlot(slug, clientID)
	if cs == nil || cs.liveConns != 0 || cs.releaseTimer != nil {
		return
	}
	cs.releaseTimer = safego.AfterFunc(clientGraceTTL, "proxy elastic client grace expiry", p.graceExpiry(slug, clientID, cs))
}

// clientConnClosed records that one connection from clientID has closed. When
// liveConns reaches zero it arms a grace-period timer; if no connection reopens
// within clientGraceTTL the client's slot is deleted, the worker's
// assignedClients is decremented, and - when the worker reaches zero assigned
// clients - p.terminate is dispatched in a goroutine. Caller must NOT hold p.mu.
// Runs under an accounting read stripe plus cs.mu so unrelated clients close
// connections in parallel; the grace timer's callback takes the WRITE lock, so
// it cannot fire while this (or an open) holds the read lock.
func (p *Proxy) clientConnClosed(slug, clientID string, expected ...*clientSlot) {
	stripe := p.mu.accountingRLock(slug, clientID)
	defer stripe.RUnlock()

	cs := p.lookupClientSlot(slug, clientID)
	if cs == nil || (len(expected) > 0 && cs != expected[0]) {
		return
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.liveConns <= 0 {
		return // caller misbehavior: more closes than opens; do not go negative or re-arm the timer
	}
	cs.liveConns--
	if cs.liveConns > 0 {
		return
	}
	// liveConns just hit zero: arm the grace-period release timer under cs.mu.
	if cs.releaseTimer == nil {
		cs.releaseTimer = safego.AfterFunc(clientGraceTTL, "proxy elastic client grace expiry", p.graceExpiry(slug, clientID, cs))
	}
}

// ReleaseReservation removes a booting slot that failed to spawn. It also
// cancels and removes any client slots already bound to this slotID (a client
// that pre-bound during the boot window must not be left dangling). Called by
// the spawn callback (Task 12) when a worker fails to start or pass health
// checks. Caller must NOT hold p.mu.
func (p *Proxy) ReleaseReservation(slug string, slotID int) {
	p.mu.Lock()
	defer p.mu.Unlock()

	pool, ok := p.pools[slug]
	if !ok {
		return
	}
	removeElasticWorker(pool, slotID)

	// Cancel and remove any client slots already bound to this slotID so they
	// do not reference a nonexistent worker after the boot fails.
	for clientID, cs := range p.clients[slug] {
		if cs.slotID == slotID {
			if cs.releaseTimer != nil {
				cs.releaseTimer.Stop()
				cs.releaseTimer = nil
			}
			delete(p.clients[slug], clientID)
		}
	}
	if len(p.clients[slug]) == 0 {
		delete(p.clients, slug)
	}
}

// DeregisterElasticWorker removes a running elastic worker from the pool and
// cancels any client slots bound to it. It is the clean-up path for a
// successfully-started worker that is being intentionally terminated (see
// ElasticSpawner.Terminate). Idempotent: no-ops on unknown slugs or slotIDs.
// Caller must NOT hold p.mu.
func (p *Proxy) DeregisterElasticWorker(slug string, slotID int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deregisterElasticWorkerLocked(slug, slotID)
}

func (p *Proxy) deregisterElasticWorkerLocked(slug string, slotID int) {
	if cancel := p.cancelElasticLifetime; cancel != nil {
		cancel(slug, slotID)
	}

	pool, ok := p.pools[slug]
	if !ok {
		return
	}
	removeElasticWorker(pool, slotID)

	for clientID, cs := range p.clients[slug] {
		if cs.slotID == slotID {
			if cs.releaseTimer != nil {
				cs.releaseTimer.Stop()
				cs.releaseTimer = nil
			}
			delete(p.clients[slug], clientID)
		}
	}
	if len(p.clients[slug]) == 0 {
		delete(p.clients, slug)
	}
}

// lookupClientSlot returns the clientSlot for clientID in slug's clients map,
// or nil if absent. Callers must hold p.mu (read or write) or an accounting stripe.
func (p *Proxy) lookupClientSlot(slug, clientID string) *clientSlot {
	if p.clients[slug] == nil {
		return nil
	}
	return p.clients[slug][clientID]
}

// wsBootParkTTL bounds how long a WebSocket upgrade pinned to a booting
// worker is parked before falling back to the loading page; wsBootParkInterval
// is the status poll cadence. Vars so tests can shorten them. The TTL is
// deliberately below the 60s spawn health timeout: a boot that slow should
// shed the upgrade rather than hold sockets open.
var (
	wsBootParkTTL      = 30 * time.Second
	wsBootParkInterval = 100 * time.Millisecond
)

// isWSUpgrade reports whether r asks for a WebSocket upgrade. Browsers only
// open the WS after the loading page reloads into a ready worker, but
// scripted clients connect straight after the first response and cannot
// retry a non-101 the way the splash's reload loop retries a page.
func isWSUpgrade(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, part := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(part), "upgrade") {
			return true
		}
	}
	return false
}

// waitWorkerReady blocks until slug's slotID worker is running, returning
// false when the worker or pool disappears, the park TTL elapses, or ctx is
// canceled (client hung up). It polls rather than subscribing: parked
// upgrades are rare and boot times dwarf the poll interval. The caller must
// NOT hold p.mu.
func (p *Proxy) waitWorkerReady(ctx context.Context, slug string, slotID int) bool {
	deadline := time.Now().Add(wsBootParkTTL)
	for {
		p.mu.RLock()
		status, exists := workerStatus(0), false
		if pool := p.pools[slug]; pool != nil {
			if w := pool.workers[slotID]; w != nil {
				status, exists = w.status, true
			}
		}
		p.mu.RUnlock()
		switch {
		case !exists || status == workerDraining:
			return false
		case status == workerRunning:
			return true
		case time.Now().After(deadline):
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wsBootParkInterval):
		}
	}
}

// ElasticWorkerStatus is one worker's live routing state in an elastic pool,
// as maintained by the admission path. Sessions counts bound clients
// (assignedClients), which is what the grouped_size cap admits against;
// ActiveConns counts connections open right now.
type ElasticWorkerStatus struct {
	SlotID       int    `json:"slot_id"`
	Status       string `json:"status"` // "booting", "running", or "draining"
	Sessions     int    `json:"sessions"`
	ActiveConns  int64  `json:"active_conns"`
	DeploymentID int64  `json:"deployment_id,omitempty"`
	WarmSpare    bool   `json:"warm_spare,omitempty"`
}

// ElasticPoolSnapshot is a point-in-time capacity view of an elastic pool:
// the admission ceiling is MaxWorkers x SessionsPerWorker.
type ElasticPoolSnapshot struct {
	Mode              string // "grouped" or "per_session"
	SessionsPerWorker int    // per-worker admission cap (grouped_size; always 1 for per_session)
	MaxWorkers        int
	WarmSpareTarget   int
	Workers           []ElasticWorkerStatus // sorted by SlotID
}

func (s workerStatus) label() string {
	switch s {
	case workerBooting:
		return "booting"
	case workerSuspending:
		return "suspending"
	case workerSuspended:
		return "suspended"
	case workerResuming:
		return "resuming"
	case workerDraining:
		return "draining"
	default:
		return "running"
	}
}

// ElasticWorkersSnapshot returns the live capacity view of slug's elastic
// pool for status surfaces (API, CLI, UI), including retained grouped drainers
// while multiplex is active. ok is false for unknown pools or multiplex pools
// without retained workers, so callers can distinguish "no capacity view exists" from
// an elastic pool that currently has zero workers. Callers must NOT hold p.mu.
func (p *Proxy) ElasticWorkersSnapshot(slug string) (ElasticPoolSnapshot, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	pool, ok := p.pools[slug]
	if !ok || (!poolIsElastic(pool) && len(pool.workers) == 0) {
		return ElasticPoolSnapshot{}, false
	}
	snap := ElasticPoolSnapshot{
		Mode:              string(pool.mode),
		SessionsPerWorker: perWorkerCap(pool.mode, pool.groupedSize),
		MaxWorkers:        pool.maxWorkers,
		WarmSpareTarget:   pool.warmSpareTarget,
		Workers:           make([]ElasticWorkerStatus, 0, len(pool.workers)),
	}
	for _, w := range pool.workers {
		status := w.status.label()
		if w.draining.Load() {
			status = "draining"
		}
		snap.Workers = append(snap.Workers, ElasticWorkerStatus{
			SlotID:       w.slotID,
			Status:       status,
			Sessions:     w.assignedClients,
			ActiveConns:  w.activeConns.Load(),
			DeploymentID: w.deploymentID,
			WarmSpare:    w.spare && !w.everAssigned,
		})
	}
	sort.Slice(snap.Workers, func(i, j int) bool { return snap.Workers[i].SlotID < snap.Workers[j].SlotID })
	return snap, true
}
