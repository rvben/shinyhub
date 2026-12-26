package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rvben/shinyhub/internal/fsx"
)

// providerDocker is the provider name DockerRuntime reports for the replicas it
// starts (in ReplicaEndpoint and the shinyhub.provider container label).
const providerDocker = "docker"

// dockerLabels builds the label set for a long-running app replica container.
// An empty StartParams.Tier defaults to DefaultTier so every replica container
// carries a concrete tier for recovery to route on. When present, deployment_id,
// app_version, and content_digest are stamped so recovery can reconcile by
// deployment and reject stale containers. Zero/empty values are omitted to keep
// the label set clean for callers that do not supply deployment metadata.
func dockerLabels(p StartParams) map[string]string {
	tier := p.Tier
	if tier == "" {
		tier = DefaultTier
	}
	labels := map[string]string{
		LabelManaged:      "true",
		LabelSlug:         p.Slug,
		LabelReplicaIndex: strconv.Itoa(p.Index),
		LabelTier:         tier,
		LabelProvider:     providerDocker,
	}
	if p.DeploymentID != 0 {
		labels[LabelDeploymentID] = strconv.FormatInt(p.DeploymentID, 10)
	}
	if p.AppVersion != "" {
		labels[LabelAppVersion] = p.AppVersion
	}
	if p.ContentDigest != "" {
		labels[LabelContentDigest] = p.ContentDigest
	}
	if p.LaunchID != "" {
		labels[LabelLaunchID] = p.LaunchID
	}
	if p.MaxSessions > 0 {
		labels[LabelMaxSessions] = strconv.Itoa(p.MaxSessions)
	}
	return labels
}

// DockerRuntime implements Runtime using the Docker Engine API.
// Each app runs in its own container with the bundle directory mounted at /app.
type DockerRuntime struct {
	startupGuards sync.Map // container ID -> *dockerStartupGuard, only while guarded
	client        *dockerClient
	pythonImage   string
	rImage        string
	// networkMode is the Docker network mode applied to every container this
	// runtime starts. "bridge" (default, isolated namespace + 127.0.0.1 host
	// port mapping) or "host" (shares the host network stack).
	networkMode string

	// snapshotEnabled turns on warm-wake (freeze + cgroup reclaim). When false,
	// Suspend reports ErrRuntimeNotSnapshotter and the watcher hibernates via
	// Stop. reclaimMinFraction is the reclaim-success threshold (see reclaimFreed).
	snapshotEnabled    bool
	reclaimMinFraction float64
}

// Compile-time interface check.
var _ Runtime = (*DockerRuntime)(nil)

// appNetworkName is the dedicated user-defined bridge network for app
// containers, created with inter-container communication disabled so a
// compromised app cannot reach a sibling app's container directly and bypass
// the proxy's access control. Host-published loopback ports still route.
const appNetworkName = "shinyhub-apps"

// containerNetwork returns the network mode to apply to an app container,
// ensuring it exists and keeps containers apart. In bridge mode (the default
// isolation mode) that is the dedicated ICC-disabled app network; in host mode the operator has explicitly
// opted out of network isolation, so the shared host stack is used unchanged.
func (r *DockerRuntime) containerNetwork() (string, error) {
	if r.networkMode == "host" {
		return "host", nil
	}
	if err := r.client.ensureAppNetwork(appNetworkName); err != nil {
		return "", fmt.Errorf("ensure isolated app network: %w", err)
	}
	return appNetworkName, nil
}

// NewDockerRuntime creates a DockerRuntime connected to socketPath.
// networkMode must be "bridge" or "host" (validated by config).
// Returns an error if the socket is unreachable (verified by pinging the API).
// An existing app network that does not keep containers apart is reported here
// so that it is seen at startup; it stops app starts, not the server.
func NewDockerRuntime(socketPath, pythonImage, rImage, networkMode string) (*DockerRuntime, error) {
	client := newDockerClient(socketPath)
	if err := client.get("/_ping", nil); err != nil {
		return nil, fmt.Errorf("docker socket %s: %w", socketPath, err)
	}
	if networkMode == "" {
		networkMode = "bridge"
	}
	if networkMode != "host" {
		if _, err := client.checkAppNetwork(appNetworkName); err != nil {
			slog.Error("docker: apps cannot start on their network", "err", err)
		}
	}
	return &DockerRuntime{
		client:      client,
		pythonImage: pythonImage,
		rImage:      rImage,
		networkMode: networkMode,
	}, nil
}

// HostPreparesDeps reports false: dependency installation happens inside the
// container (via uv/Rscript present in the base image), so callers must not
// run uv sync / renv::restore on the host.
func (r *DockerRuntime) HostPreparesDeps() bool { return false }

// AppBindHost returns the address the app should bind inside the container.
// In host-network mode the container shares the host loopback, so 127.0.0.1
// keeps the "only the proxy can reach the app" boundary intact. In bridge
// mode the container has its own network namespace; the listener must bind
// 0.0.0.0 inside the container so the published 127.0.0.1:port mapping on
// the host can route to it.
func (r *DockerRuntime) AppBindHost() string {
	if r.networkMode == "host" {
		return "127.0.0.1"
	}
	return "0.0.0.0"
}

// HostProvidesAppData reports that the local Docker runtime provisions app data
// on the control-plane host and mounts it into the container.
func (r *DockerRuntime) HostProvidesAppData() bool { return true }

// addSharedMounts appends a read-only mount per SharedMount to cfg.Mounts,
// targeted at /app/data/shared/<source-slug>. Source paths are MkdirAll'd
// host-side so the consumer always has a directory to mount.
//
// dataHostPath is the host directory that backs /app/data inside the container.
// addSharedMounts pre-creates <dataHostPath>/shared/<slug> so the Docker daemon
// (running as root on Linux) does not auto-create it with root ownership; that
// would leave undeletable directories in the workspace owned by the daemon.
func addSharedMounts(cfg *containerConfig, mounts []SharedMount, dataHostPath string) error {
	for _, m := range mounts {
		if err := os.MkdirAll(m.HostPath, 0o750); err != nil {
			return fmt.Errorf("mkdir source data %s: %w", m.HostPath, err)
		}
		if err := ensureMountTarget(dataHostPath, m.SourceSlug); err != nil {
			return fmt.Errorf("mkdir mount target %s: %w", filepath.Join(dataHostPath, "shared", m.SourceSlug), err)
		}
		cfg.Mounts = append(cfg.Mounts, containerMount{
			Source: filepath.Clean(m.HostPath),
			Target: filepath.ToSlash(filepath.Join(cfg.WorkDir, "data", "shared", m.SourceSlug)),
			Mode:   "ro",
		})
	}
	return nil
}

// ensureMountTarget creates <dataHostPath>/shared/<slug> unless something has
// that name already. Containers of the app write to dataHostPath, so a symlink
// in place of the shared directory is refused rather than followed.
func ensureMountTarget(dataHostPath, slug string) error {
	if err := os.MkdirAll(dataHostPath, 0o750); err != nil {
		return err
	}
	data, err := os.OpenRoot(dataHostPath)
	if err != nil {
		return err
	}
	defer data.Close()
	shared, err := fsx.EnsureDirIn(data, "shared", 0o750)
	if err != nil {
		return err
	}
	defer shared.Close()
	if err := shared.Mkdir(slug, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

// hostPublishPort returns the host port that the in-container bind port should
// be published to. A remote worker sets HostPublishPort to a host-allocated
// port; the local case leaves it zero and publishes to the same port.
func hostPublishPort(p StartParams) int {
	if p.HostPublishPort > 0 {
		return p.HostPublishPort
	}
	return p.Port
}

// containerCacheDir is where an activation's result cache namespace is
// mounted inside its container.
const containerCacheDir = "/app-cache"

// addCacheMount binds the activation's result cache namespace into the
// container and points the app at the in-container path. The env is appended
// after any inherited value, so the host path never reaches the app.
func addCacheMount(cfg *containerConfig, p StartParams) {
	if p.AppCachePath == "" {
		return
	}
	cfg.Mounts = append(cfg.Mounts, containerMount{Source: filepath.Clean(p.AppCachePath), Target: containerCacheDir, Mode: "rw"})
	cfg.Env = append(cfg.Env, cacheEnv(containerCacheDir, p.AppCacheMaxMB)...)
}

// bundleOwner returns the uid:gid that owns the bundle directory, or "" (the
// image default) when it cannot be read. Containers run as that owner because
// they drop all capabilities (no CAP_DAC_OVERRIDE): a root process inside is
// still bound by file permissions and cannot write a bundle, data dir or
// result cache the host service created under a different uid. Running as the
// bundle's owner keeps those mounts writable whether the service runs as root
// or as an unprivileged user.
func bundleOwner(dir string) string {
	fi, err := os.Stat(dir)
	if err != nil {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d", st.Uid, st.Gid)
}

// dataHostPath returns the host directory that backs /app/data inside the
// container for the given StartParams. With an explicit AppDataPath that
// directory is used directly; otherwise /app/data lives inside the bundle dir.
func dataHostPath(p StartParams) string {
	if p.AppDataPath != "" {
		return p.AppDataPath
	}
	return filepath.Join(p.Dir, "data")
}

// dockerChildEnv builds the container environment: the scrubbed host env, the
// app's non-secret Env, then its SecretEnv. Secret env vars are injected as
// plaintext (a container shares the host trust boundary like a native process),
// and their keys are disjoint from Env so append order is safe.
func dockerChildEnv(p StartParams) []string {
	// HOME points at the bundle: it is mounted rw and owned by the container's
	// uid (see Start), so uv/renv cache and config writes land in a writable dir.
	// Without this the container, running as a non-root password-less uid, would
	// inherit a HOME (from the scrubbed host env, or "/" by default) it cannot
	// write, and uv would fail. Set before p.Env so an app can still override it.
	env := append(filteredEnv(), "HOME=/app")
	env = append(env, p.Env...)
	env = append(env, p.SecretEnv...)
	return env
}

func (r *DockerRuntime) Start(_ context.Context, p StartParams, logWriter io.Writer) (ReplicaEndpoint, error) {
	image := r.imageForCommand(p.Command)

	// Pull the image if the daemon has never seen it: container create returns a
	// 404 "No such image" otherwise, which is how a deploy onto a fresh worker
	// (or CI runner) fails. A cached image is a no-op.
	if err := r.client.ensureImage(image); err != nil {
		return ReplicaEndpoint{}, fmt.Errorf("ensure image %s for %s: %w", image, p.Slug, err)
	}

	labels := dockerLabels(p)

	network, err := r.containerNetwork()
	if err != nil {
		return ReplicaEndpoint{}, fmt.Errorf("resolve network for %s: %w", p.Slug, err)
	}

	cfg := containerConfig{
		Image:   image,
		Cmd:     p.Command,
		Env:     dockerChildEnv(p),
		WorkDir: "/app",
		Mounts: []containerMount{
			{Source: filepath.Clean(p.Dir), Target: "/app", Mode: "rw"}, // writable: in-container dep prep (uv project sync, renv::restore) writes into the bundle dir
		},
		Labels:      labels,
		NetworkMode: network,
	}
	cfg.User = bundleOwner(p.Dir)
	if r.networkMode != "host" && p.Port > 0 {
		// Bridge (or any non-host) network: publish the container's listening
		// port back to the host's loopback so only local clients (the in-process
		// proxy) can reach it. Container-side bind host is set to 0.0.0.0 by
		// AppBindHost so this mapping actually routes.
		cfg.Ports = []containerPortBinding{{
			ContainerPort: p.Port,
			HostPort:      hostPublishPort(p),
			HostIP:        "127.0.0.1",
		}}
	}
	if p.AppDataPath != "" {
		cfg.Mounts = append(cfg.Mounts,
			containerMount{Source: filepath.Clean(p.AppDataPath), Target: "/app-data", Mode: "rw"},
			containerMount{Source: filepath.Clean(p.AppDataPath), Target: filepath.ToSlash(filepath.Join(cfg.WorkDir, "data")), Mode: "rw"},
		)
		// Override any inherited SHINYHUB_APP_DATA (which would be the host path
		// from the Manager) with the in-container path. Docker env honors
		// last-occurrence-wins so appending here is sufficient.
		cfg.Env = append(cfg.Env, "SHINYHUB_APP_DATA=/app-data")
	}
	addCacheMount(&cfg, p)
	if err := addSharedMounts(&cfg, p.SharedMounts, dataHostPath(p)); err != nil {
		return ReplicaEndpoint{}, err
	}
	if p.MemoryLimitMB > 0 {
		cfg.MemoryBytes = int64(p.MemoryLimitMB) * 1024 * 1024
	}
	if p.CPUQuotaPercent > 0 {
		// NanoCPUs: 1e9 = 1 CPU core. CPUQuotaPercent=100 → 1 core.
		cfg.NanoCPUs = int64(p.CPUQuotaPercent) * 1e7
	}

	id, err := r.client.createContainer(cfg)
	if err != nil {
		return ReplicaEndpoint{}, fmt.Errorf("create container for %s: %w", p.Slug, err)
	}

	ep := ReplicaEndpoint{
		URL:      fmt.Sprintf("http://127.0.0.1:%d", p.Port),
		Provider: providerDocker, WorkerID: id, Handle: RunHandle{ContainerID: id},
	}
	if p.GuardUntilAcknowledged {
		guard := &dockerStartupGuard{runtime: r, id: id, logWriter: logWriter, done: make(chan struct{})}
		r.startupGuards.Store(id, guard)
		ep.StartupGuard = guard
		return ep, nil
	}
	if err := r.client.startContainer(id); err != nil {
		if err := r.client.removeContainer(id); err != nil {
			slog.Warn("docker cleanup container after failed start", "container", id, "err", err)
		}
		return ReplicaEndpoint{}, fmt.Errorf("start container for %s: %w", p.Slug, err)
	}

	go r.streamLogs(id, logWriter)

	return ReplicaEndpoint{
		URL:      fmt.Sprintf("http://127.0.0.1:%d", p.Port),
		Provider: providerDocker,
		WorkerID: id,
		Handle:   RunHandle{ContainerID: id},
	}, nil
}

// RemoveHandle force-removes the container behind handle. Long-running app
// containers are created without AutoRemove (so a crash leaves the container
// inspectable for recovery), so they must be explicitly removed once the
// Manager has confirmed the process exited on stop/replace; otherwise stopped
// containers accumulate. Satisfies the optional containerRemover capability
// the Manager type-asserts for. A nil/empty ID or an already-gone container
// is treated as success.
func (r *DockerRuntime) RemoveHandle(handle RunHandle) error {
	if handle.ContainerID == "" {
		return nil
	}
	return r.client.removeContainer(handle.ContainerID)
}

// RemoveContainer force-removes a container by ID. force=true handles a paused
// container, so recovery can reap an orphaned frozen warm container. Satisfies
// the lifecycle.ContainerLister capability. An empty ID is a no-op.
func (r *DockerRuntime) RemoveContainer(id string) error {
	if id == "" {
		return nil
	}
	return r.client.removeContainer(id)
}

// ContainerSweepScope identifies the backing daemon for startup-sweep
// deduplication when multiple runtime tiers use the same Docker endpoint.
func (r *DockerRuntime) ContainerSweepScope() string {
	if r == nil || r.client == nil {
		return ""
	}
	return r.client.base
}

// SetSnapshot enables warm-wake (freeze + cgroup reclaim) and sets the
// reclaim-success threshold. Called once at startup from buildRuntime.
func (r *DockerRuntime) SetSnapshot(enabled bool, reclaimMinFraction float64) {
	r.snapshotEnabled = enabled
	r.reclaimMinFraction = reclaimMinFraction
}

// Suspend freezes the container (docker pause) and reclaims its resident memory
// to swap via cgroup v2 memory.reclaim, returning freed=true only when the
// reclaimed fraction meets the configured threshold. On any non-(true,nil)
// result it unpauses so the caller's Stop path operates on a normal container.
// When snapshot is disabled it reports ErrRuntimeNotSnapshotter so the watcher
// hibernates via Stop.
func (r *DockerRuntime) Suspend(_ context.Context, handle RunHandle) (bool, error) {
	if !r.snapshotEnabled {
		return false, ErrRuntimeNotSnapshotter
	}
	id := handle.ContainerID
	st, err := r.client.inspectContainer(id)
	if err != nil {
		return false, fmt.Errorf("inspect for suspend: %w", err)
	}
	if st.Pid == 0 {
		return false, fmt.Errorf("container %s has no pid to reclaim", id)
	}
	if err := r.client.pauseContainer(id); err != nil {
		return false, fmt.Errorf("pause: %w", err)
	}
	unpause := func(reason string) {
		if uerr := r.client.unpauseContainer(id); uerr != nil {
			slog.Warn("docker: unpause after "+reason, "container", id, "err", uerr)
		}
	}
	// Measure the baseline AFTER the freeze: a frozen container's memory cannot
	// change between the baseline and the reclaim, so the threshold is stable.
	preMem, err := cgroupCurrentMemory(st.Pid)
	if err != nil {
		unpause("failed pre-measure")
		return false, fmt.Errorf("measure memory before reclaim: %w", err)
	}
	if err := reclaimPIDMemory(st.Pid, preMem); err != nil {
		unpause("failed reclaim")
		return false, fmt.Errorf("reclaim: %w", err)
	}
	postMem, err := cgroupCurrentMemory(st.Pid)
	if err != nil {
		unpause("failed post-measure")
		return false, fmt.Errorf("measure memory after reclaim: %w", err)
	}
	if !reclaimFreed(preMem, postMem, r.reclaimMinFraction) {
		// Not enough RAM freed (e.g. no swap): thaw and let the caller Stop,
		// which frees all the RAM. Never leave a paused-but-resident idle app.
		unpause("insufficient reclaim")
		return false, nil
	}
	return true, nil
}

// Resume thaws a paused container. It is idempotent: a running, non-paused
// container returns immediately. pause/unpause leaves the route URL unchanged, so
// the returned endpoint carries an empty URL and the Manager preserves the known
// route.
func (r *DockerRuntime) Resume(_ context.Context, handle RunHandle) (ReplicaEndpoint, error) {
	id := handle.ContainerID
	st, err := r.client.inspectContainer(id)
	if err != nil {
		return ReplicaEndpoint{}, fmt.Errorf("inspect for resume: %w", err)
	}
	if st.Running && !st.Paused {
		return ReplicaEndpoint{Provider: providerDocker, WorkerID: id, Handle: handle}, nil
	}
	if err := r.client.unpauseContainer(id); err != nil {
		return ReplicaEndpoint{}, fmt.Errorf("unpause: %w", err)
	}
	return ReplicaEndpoint{Provider: providerDocker, WorkerID: id, Handle: handle}, nil
}

func (r *DockerRuntime) Signal(handle RunHandle, sig syscall.Signal) error {
	sigStr := sigName(sig)
	if err := r.client.killContainer(handle.ContainerID, sigStr); err != nil {
		return fmt.Errorf("signal container %s: %w", handle.ContainerID, err)
	}
	return nil
}

func (r *DockerRuntime) Wait(ctx context.Context, handle RunHandle) error {
	if pending, ok := r.startupGuards.Load(handle.ContainerID); ok {
		guard := pending.(*dockerStartupGuard)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-guard.done:
		}
		if guard.result != nil {
			return guard.result
		}
	}
	code, err := r.client.waitContainer(ctx, handle.ContainerID)
	if errors.Is(err, errContainerNotFound) {
		// Removed (an aborted guarded launch, a forced cleanup, an operator's
		// docker rm), so it is not running; its exit code is unknown.
		return &ProcessExitError{Code: -1}
	}
	if err != nil {
		return err
	}
	return &ProcessExitError{Code: code}
}

func (r *DockerRuntime) Stats(ctx context.Context, handle RunHandle) (*float64, uint64, error) {
	return r.client.containerStats(ctx, handle.ContainerID)
}

// ListByLabel returns containers with the given label filter (JSON filter string).
func (r *DockerRuntime) ListByLabel(labelFilter string) ([]ContainerInfo, error) {
	containers, err := r.client.listContainers(labelFilter)
	if err != nil {
		return nil, err
	}
	out := make([]ContainerInfo, len(containers))
	for i, c := range containers {
		out[i] = ContainerInfo{ID: c.ID, Labels: c.Labels, State: c.State, MountSources: c.MountSources}
	}
	return out, nil
}

// InspectPID returns the host PID of the container's init process.
func (r *DockerRuntime) InspectPID(containerID string) (int, error) {
	state, err := r.client.inspectContainer(containerID)
	if err != nil {
		return 0, err
	}
	return state.Pid, nil
}

// PublishedHostPort returns the host port the container's published bind port
// maps to, or 0 when nothing is published. The data-plane proxy uses this to
// rebuild its target after an agent restart re-adopts a running container.
func (r *DockerRuntime) PublishedHostPort(containerID string) (int, error) {
	return r.client.publishedHostPort(containerID)
}

// imageForCommand selects the base image based on the command.
// uv → Python image; Rscript → R image.
func (r *DockerRuntime) imageForCommand(cmd []string) string {
	if len(cmd) == 0 {
		return r.pythonImage
	}
	base := filepath.Base(cmd[0])
	if strings.HasPrefix(base, "Rscript") {
		return r.rImage
	}
	return r.pythonImage
}

// streamLogs attaches to the container stdout/stderr and copies to w.
// Docker attach uses a multiplexed stream format with 8-byte frame headers.
func (r *DockerRuntime) streamLogs(id string, w io.Writer) {
	r.streamLogsContext(context.Background(), id, w)
}

func (r *DockerRuntime) streamLogsContext(ctx context.Context, id string, w io.Writer) {
	r.streamContainerOutput(ctx, id, w, http.MethodPost, "attach?stream=1&stdout=1&stderr=1&logs=1")
}

// The logs endpoint replays persisted output even when a one-shot process has
// already exited before the request arrives. Attach may return no data then.
func (r *DockerRuntime) streamRunLogsContext(ctx context.Context, id string, w io.Writer) {
	r.streamContainerOutput(ctx, id, w, http.MethodGet, "logs?follow=1&stdout=1&stderr=1")
}

func (r *DockerRuntime) streamContainerOutput(ctx context.Context, id string, w io.Writer, method, endpoint string) {
	streamURL := fmt.Sprintf("%s/containers/%s/%s", r.client.base, url.PathEscape(id), endpoint)
	req, err := http.NewRequestWithContext(ctx, method, streamURL, nil)
	if err != nil {
		return
	}
	resp, err := r.client.stream.Do(req)
	if err != nil || resp == nil {
		return
	}
	defer resp.Body.Close()
	// Docker multiplexed stream: 8-byte header [stream_type(1), 0,0,0, size(4 BE)] + payload.
	buf := make([]byte, 32*1024)
	hdr := make([]byte, 8)
	for {
		if _, err := io.ReadFull(resp.Body, hdr); err != nil {
			return
		}
		size := int(hdr[4])<<24 | int(hdr[5])<<16 | int(hdr[6])<<8 | int(hdr[7])
		if size == 0 {
			continue
		}
		remaining := size
		for remaining > 0 {
			n := remaining
			if n > len(buf) {
				n = len(buf)
			}
			nr, err := io.ReadFull(resp.Body, buf[:n])
			if nr > 0 {
				w.Write(buf[:nr]) //nolint:errcheck
			}
			remaining -= nr
			if err != nil {
				return
			}
		}
	}
}

// sigName converts a syscall.Signal to the string Docker's kill API expects.
func sigName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGHUP:
		return "SIGHUP"
	default:
		return fmt.Sprintf("%d", sig)
	}
}

// RunOnce retains a one-shot container until its exit status and logs have been
// collected, then removes it. Ctx cancel sends SIGTERM via the kill API,
// then SIGKILL after a 10-second grace.
func (r *DockerRuntime) RunOnce(ctx context.Context, p StartParams, logWriter io.Writer) (ExitInfo, error) {
	image := r.imageForCommand(p.Command)
	network, err := r.containerNetwork()
	if err != nil {
		return ExitInfo{}, fmt.Errorf("resolve network for %s: %w", p.Slug, err)
	}
	cfg := containerConfig{
		Image:   image,
		Cmd:     p.Command,
		Env:     dockerChildEnv(p),
		WorkDir: "/app",
		Mounts: []containerMount{
			{Source: filepath.Clean(p.Dir), Target: "/app", Mode: "rw"}, // writable: in-container dep prep (uv project sync, renv::restore) writes into the bundle dir
		},
		Labels: map[string]string{
			LabelManaged: "true",
			LabelSlug:    p.Slug,
			LabelKind:    KindScheduleRun,
		},
		NetworkMode: network,
		AutoRemove:  false,
		User:        bundleOwner(p.Dir),
	}
	if p.AppDataPath != "" {
		cfg.Mounts = append(cfg.Mounts,
			containerMount{Source: filepath.Clean(p.AppDataPath), Target: "/app-data", Mode: "rw"},
			containerMount{Source: filepath.Clean(p.AppDataPath), Target: filepath.ToSlash(filepath.Join(cfg.WorkDir, "data")), Mode: "rw"},
		)
		cfg.Env = append(cfg.Env, "SHINYHUB_APP_DATA=/app-data")
	}
	addCacheMount(&cfg, p)
	if err := addSharedMounts(&cfg, p.SharedMounts, dataHostPath(p)); err != nil {
		return ExitInfo{}, err
	}
	if p.MemoryLimitMB > 0 {
		cfg.MemoryBytes = int64(p.MemoryLimitMB) * 1024 * 1024
	}
	if p.CPUQuotaPercent > 0 {
		cfg.NanoCPUs = int64(p.CPUQuotaPercent) * 1e7
	}

	id, err := r.client.createContainer(cfg)
	if err != nil {
		return ExitInfo{}, fmt.Errorf("create one-shot container for %s: %w", p.Slug, err)
	}
	defer func() { _ = r.client.removeContainer(id) }()
	if err := r.client.startContainer(id); err != nil {
		return ExitInfo{}, fmt.Errorf("start one-shot container for %s: %w", p.Slug, err)
	}

	logCtx, cancelLogs := context.WithCancel(context.Background())
	logsDone := make(chan struct{})
	go func() {
		defer close(logsDone)
		r.streamRunLogsContext(logCtx, id, logWriter)
	}()
	defer func() {
		// Normally attach reaches EOF on exit. Bound draining when the daemon
		// fails or leaves the stream open, and never outlive the caller's writer.
		timer := time.AfterFunc(5*time.Second, cancelLogs)
		defer timer.Stop()
		defer cancelLogs()
		<-logsDone
	}()

	waitDone := make(chan waitResult, 1)
	go func() {
		code, err := r.client.waitContainer(context.Background(), id)
		waitDone <- waitResult{code: code, err: err}
	}()

	select {
	case <-ctx.Done():
		_ = r.client.killContainer(id, "SIGTERM")
		select {
		case <-waitDone:
		case <-time.After(10 * time.Second):
			_ = r.client.killContainer(id, "SIGKILL")
			<-waitDone
		}
		return ExitInfo{Code: -1, Signaled: true}, nil
	case res := <-waitDone:
		if res.err != nil {
			return ExitInfo{}, fmt.Errorf("wait one-shot %s: %w", id, res.err)
		}
		return ExitInfo{Code: res.code}, nil
	}
}

// waitResult carries the outcome of a waitContainer call.
type waitResult struct {
	code int
	err  error
}

// SupportsGuardedStart advertises that durable identity can precede execution.
func (r *DockerRuntime) SupportsGuardedStart() bool { return true }

// dockerStartupGuard leaves the container in Docker's created state until the
// acknowledgement has been written and closed. A controller crash therefore
// cannot leave app code running before its identity has been persisted.
type dockerStartupGuard struct {
	mu           sync.Mutex
	runtime      *DockerRuntime
	id           string
	logWriter    io.Writer
	acknowledged bool
	closed       bool
	done         chan struct{}
	result       error
}

func (g *dockerStartupGuard) Write(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return 0, io.ErrClosedPipe
	}
	if string(p) != "ready\n" || g.acknowledged {
		return 0, errors.New("invalid startup acknowledgement")
	}
	g.acknowledged = true
	return len(p), nil
}

func (g *dockerStartupGuard) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return g.result
	}
	g.closed = true
	defer close(g.done)
	defer g.runtime.startupGuards.Delete(g.id)
	if g.acknowledged {
		if err := g.runtime.client.startContainer(g.id); err == nil {
			go g.runtime.streamLogs(g.id, g.logWriter)
			return nil
		} else {
			g.result = fmt.Errorf("start guarded container %s: %w", g.id, err)
		}
	}
	if err := g.runtime.client.removeContainer(g.id); err != nil {
		g.result = errors.Join(g.result, fmt.Errorf("remove guarded container %s: %w", g.id, err))
	}
	return g.result
}
