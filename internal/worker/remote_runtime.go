package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/worker/api"
)

// ProviderRemoteDocker labels replicas started on a remote Docker worker.
const ProviderRemoteDocker = "remote_docker"

// startDialRetries and startDialRetryBackoff bound how long Start re-POSTs a
// replica-start request that was refused at connection time. A worker binds its
// data-plane listener just before its first heartbeat, but a deploy racing that
// heartbeat can dial it a moment too early; the listener then appears within
// about a second. Only a connection-establishment failure is retried (the
// request never reached the worker, so re-POSTing cannot double-start a
// container); any other error fails fast. 5 retries at 200ms is ~1s of cover.
const (
	startDialRetries      = 5
	startDialRetryBackoff = 200 * time.Millisecond
)

// waitRetryBackoff paces Wait's re-dial of a worker it could not reach. The
// interval only has to be small against the heartbeat timeout that resolves the
// question (90s), since the registry - not this loop - decides when a silent
// worker is gone.
const waitRetryBackoff = 2 * time.Second

// bundleGrantTTL is how long a worker may download the bundle of an app it was
// told to run. A worker downloads before it answers the request, and before it
// pulls the image, and the dialer gives up on an answer that has not begun after
// workerResponseHeaderTimeout (2 minutes), which cancels the download. The
// refused dials that Start repeats before that take seconds. Ten minutes is well
// beyond the sum; it only decides when a download may begin, not how long it
// takes, and every start grants anew.
const bundleGrantTTL = 10 * time.Minute

// BundleGranter records that a worker may download an app bundle. *db.Store
// satisfies it.
type BundleGranter interface {
	GrantWorkerBundle(nodeID, digest string, ttl time.Duration) error
}

// WorkerLookup resolves workers for routing. Implemented by *Registry in
// production; a stub is used in tests. PlanPlacementForTier plans where to place
// a batch of new replicas of a slug (least-loaded, spread across the tier, one
// worker per replica); WorkersForTier enumerates every up worker on a tier
// (inventory spans all of them); Worker resolves the specific worker that owns
// an existing handle or a pre-planned target.
type WorkerLookup interface {
	PlanPlacementForTier(tier, slug string, count int) []db.Worker
	WorkersForTier(tier string) []db.Worker
	Worker(nodeID string) (db.Worker, bool)
}

// AgentDialer returns an HTTP client and base URL for talking to a worker over
// its mTLS tunnel. It is a seam: production builds an mTLS client keyed by the
// worker's node id; tests supply a stub backed by httptest.
type AgentDialer interface {
	// DialWorker returns a client whose transport authenticates to the worker
	// and the base URL (scheme://host) to prefix request paths with.
	DialWorker(w db.Worker) (*http.Client, string, error)
	// Transport returns the RoundTripper used to reach the given worker's data
	// plane (for the proxy and health checks).
	Transport(w db.Worker) (http.RoundTripper, error)
}

// remoteRuntime implements process.Runtime by delegating to a worker agent
// resolved from the registry per call. It is bound to a tier, not a fixed
// worker, so replicas follow whichever worker is currently live for the tier.
type remoteRuntime struct {
	lookup WorkerLookup
	tier   string
	dialer AgentDialer
	// grants is asked before a worker is told to run an app. Without it no app
	// with a bundle starts.
	grants BundleGranter
	// waitRetry paces Wait's re-dial of an unreachable worker. Tests shorten it.
	waitRetry time.Duration
}

func newRemoteRuntime(lookup WorkerLookup, tier string, dialer AgentDialer) *remoteRuntime {
	return &remoteRuntime{lookup: lookup, tier: tier, dialer: dialer, waitRetry: waitRetryBackoff}
}

// NewRemoteRuntime builds a tier-bound runtime that delegates to whichever
// worker is currently live for the tier, dialing it over the mTLS tunnel. grants
// lets that worker download the bundle of each app it is told to run.
func NewRemoteRuntime(lookup WorkerLookup, tier string, dialer AgentDialer, grants BundleGranter) process.Runtime {
	r := newRemoteRuntime(lookup, tier, dialer)
	r.grants = grants
	return r
}

// grantBundle lets w download the bundle of p. A start without a digest names no
// bundle; the worker refuses it.
func (r *remoteRuntime) grantBundle(w db.Worker, p process.StartParams) error {
	if p.ContentDigest == "" {
		return nil
	}
	if r.grants == nil {
		return fmt.Errorf("tier %q: no store for bundle grants", r.tier)
	}
	return r.grants.GrantWorkerBundle(w.NodeID, p.ContentDigest, bundleGrantTTL)
}

func encodeRemoteHandle(nodeID, containerID string) string {
	return nodeID + "/" + containerID
}

func decodeRemoteHandle(h string) (nodeID, containerID string, err error) {
	parts := strings.SplitN(h, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("malformed remote handle %q", h)
	}
	return parts[0], parts[1], nil
}

// PlanPlacement plans worker node ids for count new replicas of slug across the
// tier, one per replica in assignment order, so deploy can pin a concurrent pool
// boot up front instead of each replica self-placing against the same snapshot.
// Returns nil when no worker is up on the tier; the caller then fails the boot
// closed via Start's self-placement.
func (r *remoteRuntime) PlanPlacement(slug string, count int) []string {
	ws := r.lookup.PlanPlacementForTier(r.tier, slug, count)
	if len(ws) == 0 {
		return nil
	}
	ids := make([]string, len(ws))
	for i, w := range ws {
		ids[i] = w.NodeID
	}
	return ids
}

// workerForStart resolves the worker to start a replica on. When the replica
// carries a pre-planned target worker (deploy pinned it for batch spread), it
// resolves and validates that worker, failing closed unless it is up and on this
// runtime's tier -- a stale target must never start a replica on a down or
// wrong-tier worker. With no target it self-places against live load, spreading
// across the tier's up workers, which is correct for a single-replica boot such
// as a watchdog restart.
func (r *remoteRuntime) workerForStart(p process.StartParams) (db.Worker, error) {
	if p.TargetWorker != "" {
		w, ok := r.lookup.Worker(p.TargetWorker)
		if !ok {
			return db.Worker{}, fmt.Errorf("target worker %q: %w", p.TargetWorker, process.ErrNoLiveWorker)
		}
		if w.Status != "up" {
			return db.Worker{}, fmt.Errorf("target worker %q is %s: %w", p.TargetWorker, w.Status, process.ErrNoLiveWorker)
		}
		if w.Tier != r.tier {
			return db.Worker{}, fmt.Errorf("target worker %q is on tier %q, not %q: %w", p.TargetWorker, w.Tier, r.tier, process.ErrNoLiveWorker)
		}
		return w, nil
	}
	return r.placeWorker(p.Slug)
}

// placeWorker selects the worker to place a new replica of slug on, spreading
// load across the tier's up workers, failing closed when none is live.
func (r *remoteRuntime) placeWorker(slug string) (db.Worker, error) {
	ws := r.lookup.PlanPlacementForTier(r.tier, slug, 1)
	if len(ws) == 0 {
		return db.Worker{}, fmt.Errorf("tier %q: %w", r.tier, process.ErrNoLiveWorker)
	}
	return ws[0], nil
}

// workerForHandle resolves the worker that owns an opaque handle by the handle's
// encoded node id, failing closed unless that worker is currently up. Resolving
// by the handle's own node (rather than the tier's routing worker) is correct
// under multi-worker placement, where a replica can live on any up worker on the
// tier; a dial to a down or unknown worker would hang or fail, so it is rejected.
func (r *remoteRuntime) workerForHandle(h process.RunHandle) (db.Worker, string, error) {
	nodeID, containerID, err := decodeRemoteHandle(h.ContainerID)
	if err != nil {
		return db.Worker{}, "", err
	}
	w, ok := r.lookup.Worker(nodeID)
	if !ok {
		return db.Worker{}, "", fmt.Errorf("handle node %q: %w", nodeID, process.ErrNoLiveWorker)
	}
	if w.Status != "up" {
		return db.Worker{}, "", fmt.Errorf("handle node %q is %s: %w", nodeID, w.Status, process.ErrNoLiveWorker)
	}
	// Constrain the resolved worker to this runtime's tier so a stale or
	// mismatched handle can never operate on another tier's worker.
	if w.Tier != r.tier {
		return db.Worker{}, "", fmt.Errorf("handle node %q is on tier %q, not %q: %w", nodeID, w.Tier, r.tier, process.ErrNoLiveWorker)
	}
	return w, containerID, nil
}

func (r *remoteRuntime) HostPreparesDeps() bool    { return false }
func (r *remoteRuntime) AppBindHost() string       { return "0.0.0.0" }
func (r *remoteRuntime) HostProvidesAppData() bool { return false }

// ReplicaTransportForWorker returns the mTLS transport for the named worker so
// the proxy and health paths reach that worker's data plane. It fails closed
// (nil) when the worker is unknown, not up, or not on this runtime's tier, so a
// route is never built with the wrong worker's transport; callers fall back to
// the default transport, which then fails the health check cleanly.
func (r *remoteRuntime) ReplicaTransportForWorker(nodeID string) http.RoundTripper {
	w, ok := r.lookup.Worker(nodeID)
	if !ok || w.Status != "up" || w.Tier != r.tier {
		return unavailableWorker{nodeID}
	}
	tr, err := r.dialer.Transport(w)
	if err != nil {
		return unavailableWorker{nodeID}
	}
	return tr
}

// unavailableWorker is the transport to a worker that may not be dialed. It
// refuses every request. A nil transport would mean the proxy's default one,
// which knows nothing of the worker's identity or of its revocation.
type unavailableWorker struct{ node string }

func (t unavailableWorker) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, fmt.Errorf("worker %q is not available", t.node)
}

func (t unavailableWorker) WorkerNodeID() string { return t.node }

func toStartRequest(p process.StartParams) api.ReplicaStartRequest {
	slugs := make([]string, 0, len(p.SharedMounts))
	sourceIDs := make(map[string]int64, len(p.SharedMounts))
	for _, m := range p.SharedMounts {
		slugs = append(slugs, m.SourceSlug)
		if m.SourceAppID != 0 {
			sourceIDs[m.SourceSlug] = m.SourceAppID
		}
	}
	// Convert KEY=VALUE env slices to the map the wire type uses. SecretEnv is
	// folded in alongside Env: a remote_docker container shares the worker's
	// trust boundary like local Docker, so secrets travel as plaintext env (no
	// behavior change). Keys are disjoint between the two slices.
	envMap := make(map[string]string, len(p.Env)+len(p.SecretEnv))
	putEnv := func(kv string) {
		if idx := strings.Index(kv, "="); idx > 0 {
			envMap[kv[:idx]] = kv[idx+1:]
		}
	}
	for _, kv := range p.Env {
		putEnv(kv)
	}
	for _, kv := range p.SecretEnv {
		putEnv(kv)
	}
	return api.ReplicaStartRequest{
		Slug:              p.Slug,
		AppID:             p.AppID,
		Index:             p.Index,
		Tier:              p.Tier,
		ContentDigest:     p.ContentDigest,
		AppVersion:        p.AppVersion,
		DeploymentID:      p.DeploymentID,
		Command:           p.Command,
		Env:               envMap,
		BindPort:          p.Port,
		SharedMountSlugs:  slugs,
		SharedMountAppIDs: sourceIDs,
		MemoryLimitMB:     p.MemoryLimitMB,
		CPUQuotaPercent:   p.CPUQuotaPercent,
		MaxSessions:       p.MaxSessions,
	}
}

// errWorkerReportedFailure wraps a FrameError a worker sent explicitly, so a
// caller can tell that definitive answer apart from a stream that ended
// without one (EOF, a decode error, a connection reset). The latter means the
// request's outcome is unknown - a transport failure, not a result - which
// matters to remoteRuntime.waitOnce: only an explicit FrameError is a final
// answer, everything else must be retried.
var errWorkerReportedFailure = errors.New("worker error")

// workerFailure is a FrameError a worker sent. It unwraps to
// errWorkerReportedFailure and, when the worker proved the replica exited
// (Code set), to the *process.ProcessExitError that exit rebuilds, so a
// caller's errors.As sees the same proof the worker's own Wait had.
type workerFailure struct {
	msg   string
	frame api.Frame
}

func (e *workerFailure) exit() *process.ProcessExitError {
	if e.frame.Code == nil {
		return nil
	}
	return &process.ProcessExitError{Code: *e.frame.Code, Signal: syscall.Signal(e.frame.Signal)}
}

// legacy reports a frame from a worker that predates exit reporting: it
// carries neither an exit code nor the ExitProven marker.
func (e *workerFailure) legacy() bool {
	return e.frame.Code == nil && e.frame.ExitProven == nil
}

func (e *workerFailure) Error() string {
	if exit := e.exit(); exit != nil {
		return fmt.Sprintf("%v: %s: %v", errWorkerReportedFailure, e.msg, exit)
	}
	return fmt.Sprintf("%v: %s", errWorkerReportedFailure, e.msg)
}

func (e *workerFailure) Unwrap() []error {
	if exit := e.exit(); exit != nil {
		return []error{errWorkerReportedFailure, exit}
	}
	return []error{errWorkerReportedFailure}
}

// streamFrames reads NDJSON frames from rc, writing log data to logWriter,
// returning the first FrameResult data bytes, or an error from a FrameError frame.
// On a result, it spawns a goroutine to drain remaining log frames until close.
// Frame.Data carries raw bytes for FrameLog and JSON-marshalled payloads for
// FrameResult. Frame.Error carries the error string for FrameError.
func streamFrames(rc io.ReadCloser, logWriter io.Writer) (json.RawMessage, error) {
	dec := json.NewDecoder(bufio.NewReader(rc))
	for {
		var fr api.Frame
		if err := dec.Decode(&fr); err != nil {
			rc.Close()
			if err == io.EOF {
				return nil, fmt.Errorf("stream ended before result")
			}
			return nil, err
		}
		switch fr.Kind {
		case api.FrameLog:
			if logWriter != nil && len(fr.Data) > 0 {
				_, _ = logWriter.Write(fr.Data)
			}
		case api.FrameError:
			rc.Close()
			msg := fr.Error
			if msg == "" {
				msg = "unknown worker error"
			}
			return nil, &workerFailure{msg: msg, frame: fr}
		case api.FrameResult:
			// Drain remaining log frames in the background so the worker's
			// streaming write side does not block.
			go func() {
				defer rc.Close()
				for {
					var f api.Frame
					if dec.Decode(&f) != nil {
						return
					}
					if f.Kind == api.FrameLog && logWriter != nil && len(f.Data) > 0 {
						_, _ = logWriter.Write(f.Data)
					}
				}
			}()
			return fr.Data, nil
		}
	}
}

func (r *remoteRuntime) Start(ctx context.Context, p process.StartParams, logWriter io.Writer) (process.ReplicaEndpoint, error) {
	w, err := r.workerForStart(p)
	if err != nil {
		return process.ReplicaEndpoint{}, err
	}
	if err := r.grantBundle(w, p); err != nil {
		return process.ReplicaEndpoint{}, err
	}
	body, _ := json.Marshal(toStartRequest(p))

	for attempt := 0; ; attempt++ {
		ep, err := r.startOnce(ctx, w, body, logWriter)
		if err == nil {
			return ep, nil
		}
		// Retry only a refused connection: the request never reached the worker,
		// so re-POSTing cannot double-start a container. Any other failure (a
		// worker HTTP status, a mid-stream error, a non-dial network error) may
		// mean the request landed, so surface it immediately.
		if attempt >= startDialRetries || !isConnRefused(err) {
			return process.ReplicaEndpoint{}, err
		}
		select {
		case <-ctx.Done():
			return process.ReplicaEndpoint{}, ctx.Err()
		case <-time.After(startDialRetryBackoff):
		}
	}
}

// startOnce performs a single replica-start round trip: dial the worker, POST
// the request, and read the result frame. Each call builds a fresh request body
// reader so Start can re-invoke it on a retried connection refusal.
func (r *remoteRuntime) startOnce(ctx context.Context, w db.Worker, body []byte, logWriter io.Writer) (process.ReplicaEndpoint, error) {
	client, base, err := r.dialer.DialWorker(w)
	if err != nil {
		return process.ReplicaEndpoint{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/replicas", bytes.NewReader(body))
	if err != nil {
		return process.ReplicaEndpoint{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return process.ReplicaEndpoint{}, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return process.ReplicaEndpoint{}, replicaRefusal(w, "start", resp)
	}
	payload, err := streamFrames(resp.Body, logWriter)
	if err != nil {
		return process.ReplicaEndpoint{}, err
	}
	var result api.ReplicaResult
	if err := json.Unmarshal(payload, &result); err != nil {
		return process.ReplicaEndpoint{}, err
	}
	if err := checkContainerID(result.ContainerID); err != nil {
		return process.ReplicaEndpoint{}, err
	}
	dataURL, err := workerDataURL(w, result.URL)
	if err != nil {
		return process.ReplicaEndpoint{}, err
	}
	if result.NodeID != w.NodeID {
		slog.Warn("worker answered with another node id; keeping the registered one", "node", w.NodeID, "answered", result.NodeID)
	}
	return process.ReplicaEndpoint{
		URL:      dataURL,
		Provider: ProviderRemoteDocker,
		WorkerID: w.NodeID,
		Handle:   process.RunHandle{ContainerID: encodeRemoteHandle(w.NodeID, result.ContainerID)},
	}, nil
}

// replicaRefusal is the error for an answer of w that is not a 200. A worker
// sends a 409 when the user can do something about the reason, with that reason
// as its text.
func replicaRefusal(w db.Worker, request string, resp *http.Response) error {
	if resp.StatusCode == http.StatusConflict {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		if reason := strings.TrimSpace(string(text)); reason != "" {
			return fmt.Errorf("worker %s refused the %s: %s", w.NodeID, request, reason)
		}
	}
	return fmt.Errorf("worker %s returned %d", request, resp.StatusCode)
}

// workerDataURL returns the data-plane URL of a replica on w. A worker decides
// only which of its own replicas the URL names: the address comes from the
// worker's registration, so its answer cannot route app traffic, or the
// identity that travels with it, to any other host.
func workerDataURL(w db.Worker, reported string) (string, error) {
	u, err := url.Parse(reported)
	if err != nil {
		return "", fmt.Errorf("worker %s reported an unreadable replica url", w.NodeID)
	}
	token, ok := strings.CutPrefix(u.EscapedPath(), "/v1/data/")
	if !ok || token == "" || strings.ContainsAny(token, "/%.") {
		return "", fmt.Errorf("worker %s reported a replica url outside its data plane", w.NodeID)
	}
	if w.AdvertiseAddr == "" {
		return "", fmt.Errorf("worker %s has no advertise address", w.NodeID)
	}
	return "https://" + w.AdvertiseAddr + "/v1/data/" + token, nil
}

// checkContainerID refuses an id that is not one path element. The id becomes
// part of the replica's handle and of the worker API paths built from it.
func checkContainerID(id string) error {
	if strings.TrimSpace(id) == "" || strings.ContainsAny(id, "/?#%") {
		return fmt.Errorf("worker reported an invalid container id %q", id)
	}
	return nil
}

// isConnRefused reports whether err is a connection-establishment refusal
// (ECONNREFUSED), the one failure mode where the start request provably never
// reached the worker and is therefore safe to retry. A connection reset or any
// post-connect error is excluded: the request may already have started a
// container.
func isConnRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED)
}

// RemoveAppFiles has a worker delete the files it keeps for a deleted app. The
// worker answers when they are gone.
func RemoveAppFiles(ctx context.Context, dialer AgentDialer, w db.Worker, slug string, appID int64) error {
	client, base, err := dialer.DialWorker(w)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/v1/apps/%s/%d", base, url.PathEscape(slug), appID), nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("worker app removal returned %d", resp.StatusCode)
	}
	return nil
}

func (r *remoteRuntime) Signal(h process.RunHandle, sig syscall.Signal) error {
	w, containerID, err := r.workerForHandle(h)
	if err != nil {
		return err
	}
	client, base, err := r.dialer.DialWorker(w)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(api.SignalRequest{Signal: int(sig)})
	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/v1/replicas/%s/signal", base, containerID), bytes.NewReader(body))
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("worker signal returned %d", resp.StatusCode)
	}
	return nil
}

// Wait blocks until the remote replica exits. It returns only an error; the
// Manager calls Wait purely to detect exit, so exit codes are not surfaced here.
//
// A transport failure is not an exit. The Manager reads every return from Wait
// as "this replica is gone", so answering a dial failure would fabricate a crash
// -- with an invented exit reason and a spent restart budget -- for a container
// that may still be running, long before anything has established that its
// worker is actually dead. Reachability is unknown then, not zero, so Wait holds
// that unknown and re-dials. The heartbeat monitor is the single authority on
// worker liveness; once it marks the worker down, workerForHandle reports
// process.ErrNoLiveWorker and Wait returns it, which the Manager renders as a
// lost replica rather than a crashed one.
func (r *remoteRuntime) Wait(ctx context.Context, h process.RunHandle) error {
	holding := false
	for {
		done, err := r.waitOnce(ctx, h)
		if done {
			if holding {
				slog.Info("remote wait: replica state resolved after worker was unreachable",
					"handle", h.ContainerID, "tier", r.tier, "err", err)
			}
			return err
		}
		if !holding {
			holding = true
			slog.Warn("remote wait: worker unreachable; holding replica state until the heartbeat monitor rules",
				"handle", h.ContainerID, "tier", r.tier, "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.waitRetry):
		}
	}
}

// waitOnce performs one wait attempt and reports whether its outcome is final.
// An answer from the worker (an exit, or an error status) and a registry verdict
// on the worker are both final. A dial or transport failure is not: it leaves
// the replica's state unknown, which only the registry can resolve.
//
// The worker answers one of two ways, distinguished by status code:
//   - 204: an older worker, which writes headers only once Wait itself
//     returns. Getting the response at all is therefore the final answer.
//   - 200: a current worker, which flushes headers immediately and reports
//     the eventual outcome as a single frame in the body once the replica
//     exits. A FrameError frame is a final, explicit answer (the worker's
//     Wait call itself errored); anything else that ends the body early -
//     EOF, a decode error, a connection reset - is a transport failure, same
//     as a dial failure, and must not be read as an exit.
func (r *remoteRuntime) waitOnce(ctx context.Context, h process.RunHandle) (bool, error) {
	w, containerID, err := r.workerForHandle(h)
	if err != nil {
		return true, err
	}
	client, base, err := r.dialer.DialWorker(w)
	if err != nil {
		return false, err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/v1/replicas/%s/wait", base, containerID), nil)
	req.Header.Set("Accept", waitStreamContentType)
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	switch resp.StatusCode {
	case http.StatusNoContent:
		resp.Body.Close()
		return true, nil
	case http.StatusOK:
		if _, err := streamFrames(resp.Body, nil); err != nil {
			var wf *workerFailure
			if errors.As(err, &wf) && wf.legacy() {
				// A worker that predates exit reporting sent this when its
				// Wait returned, which is how it reports a stopped replica.
				return true, fmt.Errorf("%w: %w", err, &process.ProcessExitError{Code: -1})
			}
			if errors.Is(err, errWorkerReportedFailure) {
				return true, err
			}
			return false, err
		}
		return true, nil
	default:
		resp.Body.Close()
		return true, fmt.Errorf("worker wait returned %d", resp.StatusCode)
	}
}

func (r *remoteRuntime) Stats(ctx context.Context, h process.RunHandle) (*float64, uint64, error) {
	w, containerID, err := r.workerForHandle(h)
	if err != nil {
		return nil, 0, err
	}
	client, base, err := r.dialer.DialWorker(w)
	if err != nil {
		return nil, 0, err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/v1/replicas/%s/stats", base, containerID), nil)
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("worker stats returned %d", resp.StatusCode)
	}
	var out api.StatsResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, 0, err
	}
	return out.CPUPercent, out.RSSBytes, nil
}

func (r *remoteRuntime) RunOnce(ctx context.Context, p process.StartParams, logWriter io.Writer) (process.ExitInfo, error) {
	w, err := r.workerForStart(p)
	if err != nil {
		return process.ExitInfo{}, err
	}
	if err := r.grantBundle(w, p); err != nil {
		return process.ExitInfo{}, err
	}
	client, base, err := r.dialer.DialWorker(w)
	if err != nil {
		return process.ExitInfo{}, err
	}
	body, _ := json.Marshal(toStartRequest(p))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/replicas/run-once", bytes.NewReader(body))
	if err != nil {
		return process.ExitInfo{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return process.ExitInfo{}, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return process.ExitInfo{}, replicaRefusal(w, "run-once", resp)
	}
	payload, err := streamFrames(resp.Body, logWriter)
	if err != nil {
		return process.ExitInfo{}, err
	}
	var out api.ExitResult
	if err := json.Unmarshal(payload, &out); err != nil {
		return process.ExitInfo{}, err
	}
	return process.ExitInfo{Code: out.Code, Signaled: out.Signaled}, nil
}

var (
	_ process.Runtime            = (*remoteRuntime)(nil)
	_ process.ReplicaTransporter = (*remoteRuntime)(nil)
	_ process.ReplicaInventory   = (*remoteRuntime)(nil)
	_ process.ReplicaPlacer      = (*remoteRuntime)(nil)
)
