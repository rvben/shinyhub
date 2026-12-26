// internal/worker/agent/agent.go
package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/rvben/shinyhub/internal/worker"
	workerapi "github.com/rvben/shinyhub/internal/worker/api"
)

// Config holds the worker agent's CLI-supplied settings.
type Config struct {
	ServerURL     string
	Token         string
	AdvertiseAddr string
	Tier          string
	DataDir       string
	Version       string
	Name          string
	// CAPEM pins the control plane's CA certificate for the join handshake.
	// The worker has no CA bundle until register completes, so without this
	// the register TLS connection verifies against the host's system roots and
	// fails for the internal self-signed CA. When empty, system roots are used
	// (sufficient only when the worker API is fronted by a publicly trusted
	// certificate). After register, the CA bundle the control plane returns
	// pins every subsequent mTLS call.
	CAPEM []byte
}

// Agent is a running worker: it holds its identity (node id + signed cert), an
// mTLS client to the control plane, and the local process Manager.
type Agent struct {
	cfg     Config
	nodeID  string
	client  *worker.Client
	cache   *BundleCache
	cacerts *worker.CAHolder

	// certs holds the current issued keypair. The inbound mTLS server and the
	// outbound control-plane client both read it through the holder, so a
	// renewed cert applied during the heartbeat loop takes effect on both
	// without a restart.
	certs *worker.CertHolder
	// keyPEM and csrPEM are retained so the agent can renew its certificate: it
	// resubmits the same CSR on heartbeat and rebuilds the keypair from the
	// re-signed cert plus this key.
	keyPEM []byte
	csrPEM []byte

	// renewFailures counts consecutive heartbeats where renewal was due but not
	// fulfilled. It accompanies the escalating renewal log so an operator can see
	// how long renewal has been stuck; a successful renewal resets it to zero.
	renewFailures int

	// incarnation is the generation counter this worker was last assigned by
	// the control plane. It rides on every heartbeat so the control plane can
	// fence a stale rejoin. It is seeded from RegisterResponse.Incarnation on a
	// fresh join and adopted from HeartbeatResponse.Incarnation thereafter. A
	// re-adopted (persisted-cert) worker seeds it at 0 (legacy grace) - see
	// buildAgent's re-adopt caller.
	incarnation int64

	// OnFenced is invoked when a heartbeat response reports Fenced: the control
	// plane has reaped this worker's prior incarnation (e.g. after a network
	// partition healed) and reassigned its work elsewhere, so this node must
	// stop serving every replica it still runs before adopting the new
	// incarnation. The boot wiring binds it to replicaServer.StopAll; nil (e.g.
	// in tests that don't set it) is a no-op.
	OnFenced func()

	// Listen binds the agent's inbound mTLS listener. Run calls it synchronously
	// before its up-front heartbeat, so a bind failure (e.g. the advertised port
	// is already in use) is returned before the worker ever announces itself up,
	// and a success means the port is already held when it does. Serve then runs
	// concurrently with the heartbeat loop on the bound listener. The agent's
	// inbound mTLS server sets both before Run is called; nil disables the
	// inbound server (used by tests that only exercise heartbeating).
	Listen func() (net.Listener, error)
	Serve  func(ctx context.Context, ln net.Listener) error
}

// NodeID returns the control-plane-assigned node id.
func (a *Agent) NodeID() string { return a.nodeID }

// Bundles returns the agent's bundle cache so the replica server can pull
// and mount app bundles by content digest on demand.
func (a *Agent) Bundles() *BundleCache { return a.cache }

// Certs returns the holder for the cert issued during Bootstrap. The inbound
// mTLS server reads its identity through it, so a cert renewed on heartbeat
// takes effect on the next handshake.
func (a *Agent) Certs() *worker.CertHolder { return a.certs }

// CACerts returns the holder for the CA bundle pinned during Bootstrap. The
// inbound server reads its ClientCAs through it, so a bundle rotated on
// heartbeat takes effect on the next handshake.
func (a *Agent) CACerts() *worker.CAHolder { return a.cacerts }

// Bootstrap returns a ready agent, reusing a still-valid persisted identity when
// one exists and otherwise performing the join handshake. Re-adopting an on-disk
// cert keeps the worker's node id stable across restarts and lets an established
// worker restart even after the operator has rotated away its join token.
func Bootstrap(ctx context.Context, cfg Config) (*Agent, error) {
	agentDir := filepath.Join(cfg.DataDir, "agent")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		return nil, fmt.Errorf("agent dir: %w", err)
	}

	if ag, ok, err := readoptFromDisk(cfg, agentDir, time.Now()); err != nil {
		return nil, err
	} else if ok {
		return ag, nil
	}

	return register(ctx, cfg, agentDir)
}

// register performs the join handshake: it loads or creates the worker's key,
// registers with the control plane, persists the issued identity, and builds the
// agent. The key is on disk before the first request, so a worker that stops, or
// loses the answer, after the control plane accepted it repeats its request with
// the same key. That is how the control plane recognizes it when its join token
// can be used only once. Changing --advertise-addr or --tier on an already-joined worker requires
// clearing the agent data dir so this fresh-join path runs and carries the new
// values to the control plane (heartbeat does not).
func register(ctx context.Context, cfg Config, agentDir string) (*Agent, error) {
	// The join token is required only to register a new worker; re-adopting a
	// persisted identity (handled before this path) needs none. Enforcing it here
	// rather than at the CLI lets a worker restart after its join token has been
	// rotated away, as long as its on-disk certificate is still valid.
	if cfg.Token == "" {
		return nil, fmt.Errorf("join token required to register a new worker")
	}
	key, keyPEM, err := joinKey(filepath.Join(agentDir, "client-key.pem"))
	if err != nil {
		return nil, err
	}
	csrPEM, err := csrPEMFromKey(key)
	if err != nil {
		return nil, err
	}

	resp, err := registerWithRetry(ctx, cfg, workerapi.RegisterRequest{
		Token:         cfg.Token,
		Name:          cfg.Name,
		AdvertiseAddr: cfg.AdvertiseAddr,
		Tier:          cfg.Tier,
		Version:       cfg.Version,
		CSRPEM:        string(csrPEM),
	})
	if err != nil {
		return nil, err
	}

	// Persist identity so a restart re-adopts it without re-registering.
	if err := os.WriteFile(filepath.Join(agentDir, "client-cert.pem"), []byte(resp.CertPEM), 0o600); err != nil {
		return nil, fmt.Errorf("write cert: %w", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "ca-bundle.pem"), []byte(resp.CABundle), 0o600); err != nil {
		return nil, fmt.Errorf("write ca bundle: %w", err)
	}

	return buildAgent(cfg, resp.NodeID, keyPEM, csrPEM, []byte(resp.CertPEM), []byte(resp.CABundle), resp.Incarnation)
}

// joinKey returns the private key stored at path, creating it when there is none
// that can be used.
func joinKey(path string) (*ecdsa.PrivateKey, []byte, error) {
	keyPEM, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("read key: %w", err)
	}
	if block, _ := pem.Decode(keyPEM); block != nil {
		if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
			return key, keyPEM, nil
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate key: %w", err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal key: %w", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	dirErr, err := persistAtomically(path, keyPEM, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("write key: %w", err)
	}
	if dirErr != nil {
		slog.Warn("worker key: could not sync its directory; a power loss now could lose the key", "err", dirErr)
	}
	return key, keyPEM, nil
}

// registerWithRetry performs the join, retrying while the control plane is
// reachable-but-not-the-ready-owner (HTTP 503 -> ErrControlPlaneUnavailable) or
// not yet listening (connection refused), with capped exponential backoff, until
// it succeeds or ctx is cancelled. Permanent failures - a bad join token (401), a
// bad request (400), a CA-pin/TLS mismatch - fail fast so a misconfigured worker
// does not spin forever. With owner-gated registration a fresh join can transiently
// hit a non-owner (or an owner still warming up); retrying makes the join correct
// rather than crashing the worker.
func registerWithRetry(ctx context.Context, cfg Config, req workerapi.RegisterRequest) (workerapi.RegisterResponse, error) {
	backoff := time.Second
	const maxBackoff = 30 * time.Second
	for {
		resp, err := worker.Register(ctx, cfg.ServerURL, req, cfg.CAPEM)
		if err == nil {
			return resp, nil
		}
		if !isRetryableRegister(err) {
			return workerapi.RegisterResponse{}, fmt.Errorf("register: %w", err)
		}
		slog.Warn("worker register: control plane not ready, retrying", "err", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return workerapi.RegisterResponse{}, ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < maxBackoff {
			if backoff *= 2; backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

// isRetryableRegister reports whether a failed registration should be retried:
// the control plane is reachable but not the ready owner (503), or the connection
// failed transiently while it boots or restarts - refused (not yet listening) or
// reset (accepted then dropped during a restart/socket handoff). Auth/validation
// and TLS-pin failures are permanent and fail fast.
func isRetryableRegister(err error) bool {
	return errors.Is(err, worker.ErrControlPlaneUnavailable) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET)
}

// readoptFromDisk rebuilds the agent from a previously persisted identity when
// one is present and its certificate is still valid as of now. A missing,
// unparseable, or expired identity returns ok=false so Bootstrap falls back to a
// fresh join; only an unrecoverable build error (after a usable identity was
// found) returns a non-nil error.
func readoptFromDisk(cfg Config, agentDir string, now time.Time) (*Agent, bool, error) {
	keyPEM, err := os.ReadFile(filepath.Join(agentDir, "client-key.pem"))
	if err != nil {
		return nil, false, nil
	}
	certPEM, err := os.ReadFile(filepath.Join(agentDir, "client-cert.pem"))
	if err != nil {
		return nil, false, nil
	}
	caBundle, err := os.ReadFile(filepath.Join(agentDir, "ca-bundle.pem"))
	if err != nil {
		return nil, false, nil
	}

	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return nil, false, nil
	}
	leaf, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, false, nil
	}
	if !now.Before(leaf.NotAfter) {
		return nil, false, nil // expired: re-join to get a fresh cert
	}
	nodeID := worker.NodeIDFromCert(leaf)
	if nodeID == "" {
		return nil, false, nil
	}

	// Rebuild a CSR from the persisted key so heartbeat renewal still works.
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, false, nil
	}
	key, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, false, nil
	}
	csrPEM, err := csrPEMFromKey(key)
	if err != nil {
		return nil, false, err
	}

	// Re-adopting a persisted cert has no RegisterResponse to source an
	// incarnation from (the process restarted; nothing was just registered), so
	// this always seeds 0 here - on any worker-process restart that re-adopts a
	// persisted cert, not only a cross-version upgrade. A restarted-and-re-adopted
	// worker is treated as grace: 0 is never fenced, even if the control plane
	// reaped and reassigned its replicas while it was down. Reconciling a
	// worker-process restart (and its container re-adopting those replicas) with
	// the fencing incarnation is a documented out-of-scope follow-up.
	ag, err := buildAgent(cfg, nodeID, keyPEM, csrPEM, certPEM, caBundle, 0)
	if err != nil {
		return nil, false, err
	}
	slog.Info("worker re-adopted persisted identity", "node_id", nodeID, "cert_not_after", leaf.NotAfter)
	return ag, true, nil
}

// csrPEMFromKey builds the worker's PEM-encoded CSR from its private key. The
// same subject is used at join and renewal; the control plane binds the node id
// from the presented cert, not the CSR subject.
func csrPEMFromKey(key *ecdsa.PrivateKey) ([]byte, error) {
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "shinyhub-worker"},
	}, key)
	if err != nil {
		return nil, fmt.Errorf("create csr: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER}), nil
}

// buildAgent assembles an Agent from an identity (issued cert + retained key +
// CSR) and the pinned CA bundle. Both the fresh-join and re-adopt paths converge
// here so the running agent is wired identically however it obtained its cert.
// incarnation seeds the agent's generation counter: the fresh-join caller passes
// the control plane's RegisterResponse.Incarnation, while the re-adopt caller
// (no register response available) passes 0, the legacy-grace value the control
// plane never fences.
func buildAgent(cfg Config, nodeID string, keyPEM, csrPEM, certPEM, caBundle []byte, incarnation int64) (*Agent, error) {
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load issued keypair: %w", err)
	}
	cacerts, err := worker.NewCAHolder(caBundle)
	if err != nil {
		return nil, err
	}
	certs := worker.NewCertHolder(cert)
	client, err := worker.NewClient(cfg.ServerURL, certs, cacerts)
	if err != nil {
		return nil, fmt.Errorf("build mtls client: %w", err)
	}

	ag := &Agent{cfg: cfg, nodeID: nodeID, client: client, certs: certs, keyPEM: keyPEM, csrPEM: csrPEM, cacerts: cacerts, incarnation: incarnation}
	ag.cache = NewBundleCache(filepath.Join(cfg.DataDir, "bundles"), func(ctx context.Context, digest string) (io.ReadCloser, error) {
		return client.FetchBundle(ctx, digest)
	})
	return ag, nil
}

// heartbeatOnce posts a single heartbeat, requesting certificate renewal when
// the current cert is past its half-life, applying any renewed cert and rotated
// CA bundle the control plane returns, and logging the renewal outcome with a
// severity that escalates as an unfulfilled renewal nears the cert's expiry.
func (a *Agent) heartbeatOnce(ctx context.Context) error {
	now := time.Now()
	phase, notAfter := a.currentRenewalPhase(now)
	csr := ""
	if phase >= renewalDue {
		csr = string(a.csrPEM)
	}

	resp, err := a.client.Heartbeat(ctx, a.cfg.Version, csr, a.incarnation)
	if err != nil {
		a.recordRenewal(ctx, phase, notAfter, false, err)
		return err
	}
	if resp.Fenced {
		// Reaped while partitioned: kill every replica we're still running (they
		// were reassigned) and adopt the new incarnation so the next heartbeat
		// matches and re-ups us clean.
		if a.OnFenced != nil {
			a.OnFenced()
		}
		a.incarnation = resp.Incarnation
		return nil
	}
	if resp.Incarnation != 0 {
		a.incarnation = resp.Incarnation
	}
	// Apply a rotated CA bundle before the renewed cert: the new cert may be
	// signed by the new CA, and the worker must trust that root first.
	if resp.CABundle != "" {
		if err := a.applyCABundle(resp.CABundle); err != nil {
			return err
		}
	}
	renewed := false
	if resp.CertPEM != "" {
		if err := a.applyRenewedCert(resp.CertPEM); err != nil {
			return err
		}
		renewed = true
		// Report the freshly issued cert's expiry, not the cert just replaced.
		_, notAfter = a.currentRenewalPhase(now)
	}
	a.recordRenewal(ctx, phase, notAfter, renewed, nil)
	return nil
}

// certExpired returns an error when the worker's certificate is no longer valid
// at now. No heartbeat can succeed after that, and only a restart joins again.
func (a *Agent) certExpired(now time.Time) error {
	cert := a.certs.Get().Leaf
	if cert == nil || !now.After(cert.NotAfter) {
		return nil
	}
	return fmt.Errorf("the worker's certificate expired at %s; start the worker again with a valid join token and the same data directory", cert.NotAfter.UTC().Format(time.RFC3339))
}

// Run blocks, heartbeating every interval until ctx is cancelled. It also ends
// when the worker's certificate has expired. If Listen is
// set, the inbound listener is bound synchronously first (a bind failure aborts
// Run before any heartbeat) and then served concurrently; a non-nil error from
// Serve terminates the run loop.
func (a *Agent) Run(ctx context.Context, interval time.Duration) error {
	t := time.NewTicker(interval)
	defer t.Stop()

	serveErrCh := make(chan error, 1)
	listening := false
	if a.Listen != nil {
		// Bind before announcing liveness. Binding is the fail-fast half of
		// serving, so doing it synchronously means a port conflict surfaces here,
		// before the up-front heartbeat, and a success guarantees the port is held
		// when the worker reports up. This closes the race a deferred bind would
		// open: heartbeating up just as the serving side fails to start.
		ln, err := a.Listen()
		if err != nil {
			return fmt.Errorf("agent server: %w", err)
		}
		listening = true
		go func() { serveErrCh <- a.Serve(ctx, ln) }()
	}

	// announceReady emits the readiness signal exactly once, on the first
	// SUCCESSFUL heartbeat after the listener bound. At that point the worker is
	// both listening (Listen succeeded above) and routable (the control plane
	// promotes it joining->up on a heartbeat), so anything waiting on this signal
	// can safely route to it. Tying readiness to the first success rather than
	// specifically the up-front heartbeat means a transient initial failure that a
	// later tick recovers still announces readiness instead of hanging the waiter.
	ready := false
	announceReady := func(hbErr error) {
		if !ready && hbErr == nil && listening {
			ready = true
			slog.Info("worker data-plane ready", "advertise_addr", a.cfg.AdvertiseAddr)
		}
	}

	// Heartbeat once up front so a freshly bootstrapped or re-adopted worker
	// checks in (and renews a cert already past its half-life) without waiting a
	// full interval. This closes the window where a re-adopted cert with little
	// life left would expire before the first ticker-driven renewal.
	if ctx.Err() == nil {
		err := a.heartbeatOnce(ctx)
		if err != nil {
			slog.Warn("worker heartbeat failed", "err", err)
		}
		announceReady(err)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-serveErrCh:
			if err != nil {
				return fmt.Errorf("agent server: %w", err)
			}
		case <-t.C:
			err := a.heartbeatOnce(ctx)
			if err != nil {
				slog.Warn("worker heartbeat failed", "err", err)
				if expired := a.certExpired(time.Now()); expired != nil {
					return expired
				}
			}
			announceReady(err)
		}
	}
}
