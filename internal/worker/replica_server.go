package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/go-chi/chi/v5"
	"github.com/rvben/shinyhub/internal/deploy"
	"github.com/rvben/shinyhub/internal/httpbuf"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/worker/api"
)

// replicaRecord tracks one running replica on this worker.
type replicaRecord struct {
	token       string
	containerID string
	handle      process.RunHandle
	hostPort    int // host publish port the in-container bind port maps to
	// maxSessions is the per-replica active-connection hard cap. 0 means no cap.
	maxSessions int
	// activeConns is the count of data-plane requests currently being served by
	// this replica. Incremented on accept, decremented when the handler returns.
	activeConns atomic.Int64
}

// BundleEnsurer makes an app bundle present on the worker's local disk, keyed
// by content digest, and returns an extracted directory that only app uses. The
// directory is kept at least until release is called, which the caller does once
// a container that mounts it exists or will not be created. release is nil only
// together with an error.
// It is an interface rather than the concrete *agent.BundleCache because
// the agent package imports this one; depending on the concrete type
// would create an import cycle.
type BundleEnsurer interface {
	Ensure(ctx context.Context, app, digest string) (dir string, release func(), err error)
}

// ReplicaServerConfig configures a replicaServer. AllocatePort is injectable
// for tests; production wraps deploy.AllocatePort (which returns int, no error).
type ReplicaServerConfig struct {
	Runtime      process.Runtime
	DataDir      string
	NodeID       string
	Advertise    string // host:port base used to build tunnel URLs
	AllocatePort func() int
	// Bundles, when set, is called on every remote replica start to pull and
	// verify the app bundle by content digest, returning the local extracted dir.
	Bundles BundleEnsurer
	// AuthorizeElastic must verify the live controller lease AND the immutable
	// reservation binding. Nil disables the experimental elastic protocol.
	AuthorizeElastic func(context.Context, api.ElasticAuthority) error
}

// replicaServer runs and tracks app replicas on a worker and proxies their
// data-plane traffic over the agent's mTLS listener.
type replicaServer struct {
	runtime   process.Runtime
	dataDir   string
	nodeID    string
	advertise string
	allocate  func() int
	bundles   BundleEnsurer
	appData   *appData

	mu               sync.RWMutex
	byContainer      map[string]*replicaRecord
	byToken          map[string]*replicaRecord
	elasticMu        sync.Mutex
	elasticGuards    map[string]io.WriteCloser
	elasticFenced    bool
	authorizeElastic func(context.Context, api.ElasticAuthority) error
}

// NewReplicaServer constructs a replicaServer from the given config. If
// AllocatePort is nil, deploy.AllocatePort is used.
func NewReplicaServer(cfg ReplicaServerConfig) *replicaServer {
	alloc := cfg.AllocatePort
	if alloc == nil {
		alloc = deploy.AllocatePort
	}
	return &replicaServer{
		runtime:          cfg.Runtime,
		dataDir:          cfg.DataDir,
		nodeID:           cfg.NodeID,
		advertise:        cfg.Advertise,
		allocate:         alloc,
		bundles:          cfg.Bundles,
		appData:          &appData{root: filepath.Join(cfg.DataDir, "app-data")},
		byContainer:      make(map[string]*replicaRecord),
		byToken:          make(map[string]*replicaRecord),
		elasticGuards:    make(map[string]io.WriteCloser),
		authorizeElastic: cfg.AuthorizeElastic,
	}
}

// allocatePort returns a free host port for publishing a replica's bind port.
func (s *replicaServer) allocatePort() int { return s.allocate() }

// errLogWriterClosed is returned by writes after the handler has closed the
// writer; it signals the runtime's detached log goroutine to stop.
var errLogWriterClosed = errors.New("frame log writer closed")

// frameLogWriter writes each Write call as a FrameLog frame and flushes so the
// control plane receives logs continuously over the long-lived response.
//
// The runtime keeps a detached goroutine writing container logs into this
// writer for the replica's lifetime, but the request handler returns (and the
// ResponseWriter is finalized) as soon as the client disconnects. Touching a
// finalized ResponseWriter panics, so the handler calls close() before
// returning and every frame write goes through the mutex: after close the
// writer is inert and the late goroutine can no longer reach the response.
type frameLogWriter struct {
	enc     *json.Encoder
	flusher http.Flusher

	mu     sync.Mutex
	closed bool
}

// writeFrame encodes a frame and flushes under the lock. Once closed it is a
// no-op that reports errLogWriterClosed, so concurrent writers neither race on
// the encoder nor touch the finalized response.
func (w *frameLogWriter) writeFrame(f api.Frame) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errLogWriterClosed
	}
	if err := w.enc.Encode(f); err != nil {
		return err
	}
	if w.flusher != nil {
		w.flusher.Flush()
	}
	return nil
}

func (w *frameLogWriter) Write(p []byte) (int, error) {
	if err := w.writeFrame(api.Frame{Kind: api.FrameLog, Data: p}); err != nil {
		return 0, err
	}
	return len(p), nil
}

// close makes the writer inert. After it returns, Write and writeFrame stop
// encoding and flushing, so a detached log goroutine cannot write to the
// response once the handler has returned.
func (w *frameLogWriter) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
}

// newToken returns a random opaque data-plane token.
func newToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// buildStartParams makes everything a replica needs present on this worker. The
// caller calls release when the runtime has started the replica or failed to.
func (s *replicaServer) buildStartParams(ctx context.Context, reqBody api.ReplicaStartRequest, hostPort int) (params process.StartParams, release func(), err error) {
	appData, err := s.appData.claim(reqBody.Slug, reqBody.AppID)
	if err != nil {
		return process.StartParams{}, nil, err
	}
	mounts := make([]process.SharedMount, 0, len(reqBody.SharedMountSlugs))
	for _, slug := range reqBody.SharedMountSlugs {
		// Shared sources are provisioned on this worker; resolve to the local
		// app-data path for that source slug.
		source, err := s.appData.mount(slug, reqBody.SharedMountAppIDs[slug])
		if err != nil {
			return process.StartParams{}, nil, err
		}
		mounts = append(mounts, process.SharedMount{SourceSlug: slug, HostPath: source})
	}
	// Convert the wire env map to the KEY=VALUE slice that StartParams expects.
	env := make([]string, 0, len(reqBody.Env))
	for k, v := range reqBody.Env {
		env = append(env, k+"="+v)
	}
	params = process.StartParams{
		Slug:            reqBody.Slug,
		Index:           reqBody.Index,
		Tier:            reqBody.Tier,
		Command:         reqBody.Command,
		Env:             env,
		Port:            reqBody.BindPort,
		HostPublishPort: hostPort,
		AppDataPath:     appData,
		SharedMounts:    mounts,
		MemoryLimitMB:   reqBody.MemoryLimitMB,
		CPUQuotaPercent: reqBody.CPUQuotaPercent,
		AppVersion:      reqBody.AppVersion,
		DeploymentID:    reqBody.DeploymentID,
		ContentDigest:   reqBody.ContentDigest,
		MaxSessions:     reqBody.MaxSessions,
	}
	release = func() {}
	if s.bundles != nil {
		if reqBody.ContentDigest == "" {
			return process.StartParams{}, nil, fmt.Errorf("remote replica start for %q missing content digest", reqBody.Slug)
		}
		// The app id keeps a recreated slug away from its predecessor's directory.
		app := fmt.Sprintf("%s-%d", reqBody.Slug, reqBody.AppID)
		params.Dir, release, err = s.bundles.Ensure(ctx, app, reqBody.ContentDigest)
		if err != nil {
			return process.StartParams{}, nil, fmt.Errorf("ensure bundle %s: %w", reqBody.ContentDigest, err)
		}
	}
	return params, release, nil
}

// refuseReplica answers a request whose start parameters could not be built. The
// control plane passes the text of a 409 on to the user, so that holds only what
// is meant for them; the reason of any other failure is in this worker's log.
func refuseReplica(w http.ResponseWriter, req api.ReplicaStartRequest, err error) {
	slog.Warn("replica not started", "slug", req.Slug, "replica", req.Index, "err", err)
	var foreign *foreignDataError
	if errors.As(err, &foreign) {
		http.Error(w, foreign.Error(), http.StatusConflict)
		return
	}
	http.Error(w, "provision failed", http.StatusInternalServerError)
}

func (s *replicaServer) handleStart(w http.ResponseWriter, r *http.Request) {
	var reqBody api.ReplicaStartRequest
	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	hostPort := s.allocatePort()
	params, release, err := s.buildStartParams(r.Context(), reqBody, hostPort)
	if err != nil {
		refuseReplica(w, reqBody, err)
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	logw := &frameLogWriter{enc: json.NewEncoder(w), flusher: flusher}
	// Close the writer before returning so the runtime's detached log goroutine
	// cannot write to the response once it is finalized.
	defer logw.close()

	endpoint, err := s.runtime.Start(r.Context(), params, logw)
	// The container keeps the bundle in use from here on, and this handler
	// stays for as long as the replica does.
	release()
	if err != nil {
		_ = logw.writeFrame(api.Frame{Kind: api.FrameError, Error: err.Error()})
		return
	}

	token, err := newToken()
	if err != nil {
		_ = logw.writeFrame(api.Frame{Kind: api.FrameError, Error: err.Error()})
		return
	}

	rec := &replicaRecord{
		token:       token,
		containerID: endpoint.Handle.ContainerID,
		handle:      endpoint.Handle,
		hostPort:    hostPort,
		maxSessions: reqBody.MaxSessions,
	}
	s.mu.Lock()
	s.byContainer[rec.containerID] = rec
	s.byToken[token] = rec
	s.mu.Unlock()

	result := api.ReplicaResult{
		NodeID:      s.nodeID,
		ContainerID: endpoint.Handle.ContainerID,
		URL:         fmt.Sprintf("https://%s/v1/data/%s", s.advertise, token),
	}
	resultData, _ := json.Marshal(result)
	_ = logw.writeFrame(api.Frame{Kind: api.FrameResult, Data: resultData})

	// Keep streaming logs until the replica's output writer is closed by the
	// runtime or the request context ends. The runtime drives writes into logw
	// for its lifetime; block until the client disconnects.
	<-r.Context().Done()
}

// lookupContainer resolves a tracked replica by its worker-local container id.
func (s *replicaServer) lookupContainer(id string) (*replicaRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.byContainer[id]
	return rec, ok
}

func (s *replicaServer) handleSignal(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "container")
	rec, ok := s.lookupContainer(id)
	if !ok {
		http.Error(w, "unknown container", http.StatusNotFound)
		return
	}
	var req api.SignalRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := s.runtime.Signal(rec.handle, syscall.Signal(req.Signal)); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *replicaServer) handleStats(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "container")
	rec, ok := s.lookupContainer(id)
	if !ok {
		http.Error(w, "unknown container", http.StatusNotFound)
		return
	}
	cpu, rss, err := s.runtime.Stats(r.Context(), rec.handle)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(api.StatsResult{CPUPercent: cpu, RSSBytes: rss})
}

// handleWait blocks until the named replica exits, then reports the outcome.
// A replica can run for hours, so the response headers go out immediately
// (200, flushed before Wait is even called) rather than only once Wait
// returns: the client's response-header timeout bounds only "did the worker
// answer at all", never "how long is the replica going to run". The outcome
// itself - success or the runtime's error - travels afterwards as a single
// NDJSON frame once the replica actually exits, reusing the same framing
// handleStart/handleRunOnce use to stream a terminal result over a long-lived
// response.
//
// The streamed form is sent only to a client that asks for it with
// "Accept: application/x-ndjson". An older control plane reads any 200 from
// this endpoint as "the replica has exited", so it keeps the original
// contract: nothing until the replica exits, then 204 (or 500 on a Wait
// error). The current client (remoteRuntime.waitOnce) always asks, and still
// accepts a bare 204 from an older worker that ignores the header.
func (s *replicaServer) handleWait(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "container")
	rec, ok := s.lookupContainer(id)
	if !ok {
		http.Error(w, "unknown container", http.StatusNotFound)
		return
	}

	if !strings.Contains(r.Header.Get("Accept"), waitStreamContentType) {
		if err := s.runtime.Wait(r.Context(), rec.handle); err != nil {
			var exitErr *process.ProcessExitError
			if errors.As(err, &exitErr) {
				s.forgetReplica(rec)
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.forgetReplica(rec)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	w.Header().Set("Content-Type", waitStreamContentType)
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	logw := &frameLogWriter{enc: json.NewEncoder(w), flusher: flusher}
	defer logw.close()

	// A Wait error is a proven exit only when it is a *ProcessExitError; the
	// frame says which, so the control plane neither mistakes a transport
	// failure for an exit nor this worker for one that predates the marker.
	if err := s.runtime.Wait(r.Context(), rec.handle); err != nil {
		proven := false
		frame := api.Frame{Kind: api.FrameError, Error: err.Error(), ExitProven: &proven}
		var exitErr *process.ProcessExitError
		if errors.As(err, &exitErr) {
			s.forgetReplica(rec)
			proven = true
			code := exitErr.Code
			frame.Code = &code
			frame.Signal = int(exitErr.Signal)
		}
		_ = logw.writeFrame(frame)
		return
	}
	s.forgetReplica(rec)
	_ = logw.writeFrame(api.Frame{Kind: api.FrameResult})
}

// waitStreamContentType is the media type a client sends in Accept to opt in
// to the streamed wait response, and the Content-Type that response carries.
const waitStreamContentType = "application/x-ndjson"

// forgetReplica drops an exited replica from both lookup tables.
func (s *replicaServer) forgetReplica(rec *replicaRecord) {
	s.mu.Lock()
	delete(s.byContainer, rec.containerID)
	delete(s.byToken, rec.token)
	s.mu.Unlock()
}

// handleRunOnce runs a job to completion, streaming logs as NDJSON FrameLog
// frames and finishing with a FrameResult carrying the ExitResult.
func (s *replicaServer) handleRunOnce(w http.ResponseWriter, r *http.Request) {
	var reqBody api.ReplicaStartRequest
	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	hostPort := s.allocatePort()
	params, release, err := s.buildStartParams(r.Context(), reqBody, hostPort)
	if err != nil {
		refuseReplica(w, reqBody, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	logw := &frameLogWriter{enc: json.NewEncoder(w), flusher: flusher}
	defer logw.close()
	defer release()

	info, err := s.runtime.RunOnce(r.Context(), params, logw)
	if err != nil {
		_ = logw.writeFrame(api.Frame{Kind: api.FrameError, Error: err.Error()})
		return
	}
	resultData, _ := json.Marshal(api.ExitResult{Code: info.Code, Signaled: info.Signaled})
	_ = logw.writeFrame(api.Frame{Kind: api.FrameResult, Data: resultData})
}

// handleData reverse-proxies a data-plane request to the worker-local host port
// the replica's container is published on. The /v1/data/{token} prefix is
// stripped so the backend sees the app-relative path.
//
// When maxSessions > 0, the handler enforces a hard active-connection cap:
// it atomically increments the counter, and if the new value exceeds the cap it
// decrements and responds 503 without proxying. Established long-lived
// connections (e.g. WebSocket) hold the handler goroutine open and therefore
// remain counted for their full lifetime; only new connections beyond the cap
// are shed.
func (s *replicaServer) handleData(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	s.mu.RLock()
	rec, ok := s.byToken[token]
	s.mu.RUnlock()
	if !ok {
		http.Error(w, "unknown replica", http.StatusNotFound)
		return
	}
	if rec.hostPort == 0 {
		http.Error(w, "replica port not resolved", http.StatusServiceUnavailable)
		return
	}

	// Enforce the per-replica session cap. Increment first so concurrent admits
	// cannot both read the same count and both pass; decrement on the 503 path
	// so the slot is released immediately and the next request can take it.
	if rec.maxSessions > 0 {
		n := rec.activeConns.Add(1)
		if n > int64(rec.maxSessions) {
			rec.activeConns.Add(-1)
			http.Error(w, "replica session cap reached", http.StatusServiceUnavailable)
			return
		}
		defer rec.activeConns.Add(-1)
	}

	target := &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", rec.hostPort)}
	rp := httpbuf.ReverseProxy(target)

	// Strip the /v1/data/{token} prefix; forward only the app-relative path.
	// The router matches the escaped path when there is one, and an escaped
	// slash must reach the app as one, exactly as it does on the hub's own host.
	prefix := "/v1/data/" + token
	path, rawPath := strings.TrimPrefix(r.URL.Path, prefix), ""
	if r.URL.RawPath != "" {
		rawPath = strings.TrimPrefix(r.URL.RawPath, prefix)
	}
	r.URL.Path, r.URL.RawPath = path, rawPath

	rp.ServeHTTP(w, r)
}

// portResolver is the optional runtime capability used to recover a re-adopted
// container's published host port after an agent restart. *process.DockerRuntime
// satisfies it.
type portResolver interface {
	PublishedHostPort(containerID string) (int, error)
}

// RebuildFromContainers re-adopts managed replica containers after an agent
// restart. The byContainer/byToken tables start empty on restart while managed
// containers may still be running; this enumerates them, mints a fresh
// data-plane token per replica, and resolves each container's published host
// port so inventory reports a tunnel URL and the data plane routes again.
// One-shot job containers (no replica_index label) are skipped, and any
// container already tracked is left untouched.
func (s *replicaServer) RebuildFromContainers() error {
	lister, ok := s.runtime.(containerLister)
	if !ok {
		return nil
	}
	containers, err := lister.ListByLabel(`{"label":["shinyhub.managed=true"]}`)
	if err != nil {
		return err
	}
	resolver, _ := s.runtime.(portResolver)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range containers {
		if containerExited(c.State) || c.Labels[process.LabelLaunchID] != "" {
			continue
		}
		if _, isReplica := c.Labels["shinyhub.replica_index"]; !isReplica {
			continue
		}
		if _, already := s.byContainer[c.ID]; already {
			continue
		}
		token, err := newToken()
		if err != nil {
			return err
		}
		rec := &replicaRecord{token: token, containerID: c.ID}
		if resolver != nil {
			if port, err := resolver.PublishedHostPort(c.ID); err != nil {
				slog.Warn("agent: resolve published host port for re-adopted container", "container", c.ID, "err", err)
			} else {
				rec.hostPort = port
			}
		}
		// Restore the per-replica session cap from the container label. A missing
		// or unparseable label (e.g. a container started by an older version before
		// this label existed) is treated as no cap so re-adoption does not refuse a
		// healthy app. The CP-side soft admission still sheds at the configured
		// ceiling; the blast radius is bounded until the app is redeployed to
		// persist the label.
		//
		// "0" is a valid parseable value meaning uncapped - it must not warn.
		// Warn only on a genuinely missing label or an unparseable value.
		if capStr, ok := c.Labels[process.LabelMaxSessions]; ok {
			if n, err := strconv.Atoi(capStr); err == nil {
				rec.maxSessions = n // 0 = uncapped, positive = enforced
			} else {
				slog.Warn("agent: re-adopted container has unparseable max_sessions label; treating as uncapped - redeploy to restore cap",
					"container", c.ID, "value", capStr)
			}
		} else {
			slog.Warn("agent: re-adopted container has no max_sessions label; treating as uncapped - redeploy to restore cap",
				"container", c.ID)
		}
		s.byContainer[c.ID] = rec
		s.byToken[token] = rec
	}
	return nil
}

// StopAll signals every tracked replica to terminate and drops it from the
// tracking maps, so the worker stops serving /v1/data/{token} for any of them.
// The agent calls this when the control plane fences it (it was reaped while
// partitioned and its replicas were reassigned), converging to single-owner.
//
// The maps are cleared under the lock first, before any runtime call, so a
// concurrent data-plane request sees the replica as gone even if the signal
// itself is slow or fails. Signalling runs outside the lock: a Signal error
// (e.g. the runtime is already gone) is logged and does not abort the loop.
func (s *replicaServer) StopAll() {
	s.fenceElastic()
	s.mu.Lock()
	recs := make([]*replicaRecord, 0, len(s.byContainer))
	for _, rec := range s.byContainer {
		recs = append(recs, rec)
	}
	s.byContainer = make(map[string]*replicaRecord)
	s.byToken = make(map[string]*replicaRecord)
	s.mu.Unlock()

	for _, rec := range recs {
		if err := s.runtime.Signal(rec.handle, syscall.SIGKILL); err != nil {
			slog.Warn("stop-all: signal replica failed", "container", rec.containerID, "err", err)
		}
	}
}

// Routes registers the replica-control and data-plane endpoints on r. The agent
// mounts this on its mTLS listener.
func (s *replicaServer) Routes(r chi.Router) {
	r.Post("/v1/elastic/prepare", s.handleElasticPrepare)
	r.Post("/v1/elastic/ack", s.handleElasticAck)
	r.Post("/v1/elastic/stop", s.handleElasticStop)
	r.Get("/v1/inventory", s.handleInventory)
	r.Post("/v1/replicas", s.handleStart)
	r.Post("/v1/replicas/run-once", s.handleRunOnce)
	r.Post("/v1/replicas/{container}/signal", s.handleSignal)
	r.Get("/v1/replicas/{container}/wait", s.handleWait)
	r.Get("/v1/replicas/{container}/stats", s.handleStats)
	r.Delete("/v1/apps/{slug}/{app_id}", s.handleRemoveApp)
	r.HandleFunc("/v1/data/{token}/*", s.handleData)
}
