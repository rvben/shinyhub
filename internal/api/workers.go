package api

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/worker"
	workerapi "github.com/rvben/shinyhub/internal/worker/api"
)

// WorkerAPI serves the worker-facing endpoints (register, heartbeat, bundle
// fetch). It is mounted on a dedicated mTLS listener; the register path is the
// only one reachable before a client cert exists and is rate-limited per source.
type WorkerAPI struct {
	store    *db.Store
	registry *worker.Registry
	ca       *worker.CA
	appsDir  string
	// remoteTiers are the tiers that run on joined workers. A worker of any other
	// tier would never be given anything to run.
	remoteTiers []string
	certTTL     time.Duration

	// registerRL throttles the register endpoint per source host. Its
	// sliding-window limiter self-evicts idle source keys on a periodic sweep,
	// so the tracked-source map cannot grow without bound over long uptime.
	registerRL *keyedRateLimiter

	// ownMu guards isOwner, the control-plane ownership-and-readiness predicate
	// that gates the worker mutation endpoints (register/heartbeat). While it
	// is nil those endpoints refuse; the boot path upgrades it to
	// elector-and-ready once that exists.
	ownMu   sync.RWMutex
	isOwner func() bool
}

// workerCertTTL is how long a worker certificate lasts. The worker renews it on
// heartbeat from half of that on, so it survives at least 12 hours without the
// hub. After that it has to join again, which a worker that joined with a
// one-use token cannot do by itself. Revocation does not wait for expiry: each
// request a worker makes is checked against its row in the database, and the hub
// closes its connections to a revoked worker and opens no new ones.
const workerCertTTL = 24 * time.Hour

// NewWorkerAPI constructs the worker API. appsDir is the root directory under
// which per-app bundle zips are stored; it may be empty during tests that
// override appsDir directly. remoteTiers are the tiers a worker may join.
func NewWorkerAPI(store *db.Store, reg *worker.Registry, ca *worker.CA, appsDir string, remoteTiers []string) *WorkerAPI {
	return &WorkerAPI{
		store:       store,
		registry:    reg,
		ca:          ca,
		appsDir:     appsDir,
		remoteTiers: remoteTiers,
		certTTL:     workerCertTTL,
		// Five registrations per second per source: a small burst for legitimate
		// retries while throttling join-token guessing.
		registerRL: newKeyedRateLimiter(5, time.Second),
	}
}

// NewStandaloneWorkerAPI constructs a worker API that always serves worker
// mutations, for a single process with no elector (every test).
func NewStandaloneWorkerAPI(store *db.Store, reg *worker.Registry, ca *worker.CA, appsDir string, remoteTiers []string) *WorkerAPI {
	a := NewWorkerAPI(store, reg, ca, appsDir, remoteTiers)
	a.SetOwnership(AlwaysOwner)
	return a
}

// SetOwnership wires the control-plane ownership-and-readiness predicate. Until
// it is set the worker mutation endpoints refuse with 503; a process with no
// elector passes AlwaysOwner.
func (a *WorkerAPI) SetOwnership(fn func() bool) {
	a.ownMu.Lock()
	a.isOwner = fn
	a.ownMu.Unlock()
}

// owner reports whether this instance may handle worker mutations. An unwired
// predicate means "refuse" (see SetOwnership).
func (a *WorkerAPI) owner() bool {
	a.ownMu.RLock()
	fn := a.isOwner
	a.ownMu.RUnlock()
	return fn != nil && fn()
}

func sourceHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// HandleRegister joins a worker. It presents either the shared token of
// worker.join_token_file, which admits any number of workers to any remote tier,
// or a one-use token, which admits one worker to one tier. Everything in the
// request is checked before the first write, so a refused request neither uses
// up a token nor takes over the address of a worker that is up.
func (a *WorkerAPI) HandleRegister(w http.ResponseWriter, r *http.Request) {
	// Worker registration mutates control-plane state (worker rows), so only the
	// ready owner accepts it. A standby returns 503; the agent retries.
	if !a.owner() {
		writeError(w, http.StatusServiceUnavailable, "not control-plane owner")
		return
	}
	if !a.registerRL.allow(sourceHost(r)) {
		writeError(w, http.StatusTooManyRequests, "rate limited")
		return
	}
	var req workerapi.RegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	if req.Tier == "" || req.AdvertiseAddr == "" || req.CSRPEM == "" {
		writeError(w, http.StatusBadRequest, "missing tier, advertise_addr, or csr")
		return
	}
	csr, err := worker.ParseWorkerCSR([]byte(req.CSRPEM))
	if err != nil {
		reqLog(r).Warn("worker register: bad csr", "err", err)
		writeError(w, http.StatusBadRequest, "bad csr")
		return
	}
	reg, ok := a.admitWorker(w, r, req, csr)
	if !ok {
		return
	}
	node := reg.Worker
	joinToken := reg.JoinTokenID
	if joinToken == "" {
		joinToken = "shared"
	}
	a.store.LogAuditEvent(db.AuditEventParams{
		Action:       "register_worker",
		ResourceType: "worker",
		ResourceID:   node.NodeID,
		Detail: db.AuditDetail(map[string]any{
			"tier":           node.Tier,
			"advertise_addr": node.AdvertiseAddr,
			"join_token":     joinToken,
			"repeated":       reg.Repeated,
		}),
		IPAddress: sourceHost(r),
	})
	certPEM, err := a.ca.SignWorkerCSR(node.NodeID, []byte(req.CSRPEM), a.certTTL)
	if err != nil {
		writeInternal(w, r, "could not sign worker certificate", err)
		return
	}
	writeJSON(w, http.StatusOK, workerapi.RegisterResponse{
		NodeID:      node.NodeID,
		CertPEM:     string(certPEM),
		CABundle:    string(a.ca.CertPEM()),
		Incarnation: node.Incarnation,
	})
}

// admitWorker checks the join token of a well-formed request and registers the
// worker, or writes the refusal. Every reason to refuse a one-use token gets the
// same answer, because the caller has proved nothing yet; the log has the
// details it can act on.
func (a *WorkerAPI) admitWorker(w http.ResponseWriter, r *http.Request, req workerapi.RegisterRequest, csr *x509.CertificateRequest) (db.WorkerRegistration, bool) {
	params := worker.RegisterParams{
		Name:          req.Name,
		AdvertiseAddr: req.AdvertiseAddr,
		Tier:          req.Tier,
		Version:       req.Version,
	}
	remote := slices.Contains(a.remoteTiers, req.Tier)
	if a.ca.VerifyJoinToken(req.Token) {
		if !remote {
			writeError(w, http.StatusBadRequest, "tier is not a remote_docker tier of this server")
			return db.WorkerRegistration{}, false
		}
		node, err := a.registry.Register(params)
		if err != nil {
			writeInternal(w, r, "could not register worker", err)
			return db.WorkerRegistration{}, false
		}
		return db.WorkerRegistration{Worker: node}, true
	}
	var reg db.WorkerRegistration
	err := db.ErrWorkerJoinRefused
	if remote {
		reg, err = a.registry.Join(params, db.WorkerJoinClaim{
			TokenHash: joinTokenDigest(req.Token),
			KeyHash:   fmt.Sprintf("%x", sha256.Sum256(csr.RawSubjectPublicKeyInfo)),
		})
	}
	if errors.Is(err, db.ErrWorkerJoinRefused) {
		reqLog(r).Warn("worker register: join token refused", "source", sourceHost(r), "tier", req.Tier, "remote_tier", remote)
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return db.WorkerRegistration{}, false
	}
	if err != nil {
		writeInternal(w, r, "could not register worker", err)
		return db.WorkerRegistration{}, false
	}
	return reg, true
}

func (a *WorkerAPI) HandleHeartbeat(w http.ResponseWriter, r *http.Request) {
	// Heartbeat mutates worker liveness/cert state, so only the ready owner
	// accepts it (checked before auth). A standby returns 503; the agent retries.
	if !a.owner() {
		writeError(w, http.StatusServiceUnavailable, "not control-plane owner")
		return
	}
	nodeID, ok := a.authenticatedNodeID(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req workerapi.HeartbeatRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	fingerprint := worker.Fingerprint(r.TLS.PeerCertificates[0])
	fenced, current, err := a.registry.Heartbeat(nodeID, fingerprint, req.Incarnation)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unknown node")
		return
	}
	var resp workerapi.HeartbeatResponse
	resp.Incarnation = current
	resp.Fenced = fenced
	// Renew the worker's certificate when it submits a CSR, binding the same
	// node id so the renewed cert keeps the worker's identity and SAN. The
	// worker presents the current (still-valid) cert on this very call, then
	// swaps in the returned one before the old cert expires.
	if req.RenewCSRPEM != "" {
		certPEM, err := a.ca.SignWorkerCSR(nodeID, []byte(req.RenewCSRPEM), a.certTTL)
		if err != nil {
			reqLog(r).Error("worker heartbeat: renew sign failed", "node", nodeID, "err", err)
			writeError(w, http.StatusBadRequest, "bad csr")
			return
		}
		resp.CertPEM = string(certPEM)
	}
	// Carry the current CA bundle on every heartbeat so a rotated trust root
	// reaches established workers without re-registration. The worker applies it
	// only when it differs from the bundle it already trusts.
	resp.CABundle = string(a.ca.CertPEM())
	writeJSON(w, http.StatusOK, resp)
}

// authenticatedNodeID derives the caller's node id from its client certificate
// and confirms the node exists and is not revoked, reading the AUTHORITATIVE
// store rather than the in-memory routing index. On a standby the index can be
// stale in either direction - missing a worker registered after this instance
// booted, or still holding a worker the active has since revoked - so the open
// bundle-fetch endpoint must consult the shared store, not byID, or a revoked
// worker presenting a still-valid cert could pull bundles off a stale standby.
// The store read is on a non-proxy-hot path (replica start / heartbeat interval).
func (a *WorkerAPI) authenticatedNodeID(r *http.Request) (string, bool) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return "", false
	}
	nodeID := worker.NodeIDFromCert(r.TLS.PeerCertificates[0])
	if nodeID == "" {
		return "", false
	}
	w, err := a.store.GetWorker(nodeID) // ErrNotFound => unauthenticated
	if err != nil || w.Revoked() {
		return "", false
	}
	return nodeID, true
}

// serveBundleByDigest resolves digest to a deployment, opens the stored bundle
// zip, and streams it to w. It is the shared implementation called by both the
// worker mTLS handler (HandleBundleFetch) and the Fargate capability-token
// handler (FargateBundleHandler.Handle). Both callers perform their own
// authentication before delegating here.
func serveBundleByDigest(w http.ResponseWriter, r *http.Request, store *db.Store, appsDir, digest string) {
	dep, err := store.GetDeploymentByDigest(digest)
	if err != nil {
		writeError(w, http.StatusNotFound, "bundle not found")
		return
	}
	app, err := store.GetAppByID(dep.AppID)
	if err != nil {
		writeError(w, http.StatusNotFound, "bundle not found")
		return
	}
	zipPath := filepath.Join(appsDir, app.Slug, "bundles", dep.Version+".zip")
	f, err := os.Open(zipPath)
	if err != nil {
		reqLog(r).Error("bundle fetch: open artifact", "digest", digest, "path", zipPath, "err", err)
		writeError(w, http.StatusNotFound, "bundle artifact missing")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/zip")
	http.ServeContent(w, r, dep.Version+".zip", time.Time{}, f)
}

// HandleBundleFetch streams the stored bundle zip for a content digest. The
// caller (worker agent) presents a mTLS client certificate for authentication,
// and gets only a bundle it was told to run: every start on a worker writes a
// short grant for it first. Without one the answer is the same as for a digest
// that does not exist.
// Bundle serving is delegated to the shared serveBundleByDigest helper so both
// the mTLS worker path and the Fargate capability-token path have identical
// behavior.
func (a *WorkerAPI) HandleBundleFetch(w http.ResponseWriter, r *http.Request) {
	nodeID, ok := a.authenticatedNodeID(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	digest := chi.URLParam(r, "digest")
	granted, err := a.store.WorkerMayFetchBundle(nodeID, digest)
	if err != nil {
		writeInternal(w, r, "could not check bundle access", err)
		return
	}
	if !granted {
		reqLog(r).Warn("bundle fetch: worker was not told to run this bundle", "node", nodeID, "digest", digest)
		writeError(w, http.StatusNotFound, "bundle not found")
		return
	}
	serveBundleByDigest(w, r, a.store, a.appsDir, digest)
}
