package process

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// dockerClient is a minimal Docker Engine API client over a Unix socket.
// It implements only the operations ShinyHub needs.
type dockerClient struct {
	base   string       // e.g. "http://localhost" for Unix socket, or test server URL
	hc     *http.Client // for short-lived API calls (30s timeout)
	stream *http.Client // for long-lived streaming connections (no timeout)
}

// newDockerClient dials the Docker Unix socket at socketPath.
func newDockerClient(socketPath string) *dockerClient {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	}
	hc := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{DialContext: dial},
	}
	stream := &http.Client{
		Transport: &http.Transport{DialContext: dial},
	}
	return &dockerClient{base: "http://localhost", hc: hc, stream: stream}
}

// containerConfig holds the subset of Docker container config ShinyHub uses.
type containerConfig struct {
	Image       string
	Cmd         []string
	Env         []string
	User        string // "uid:gid" the container process runs as; empty = image default
	WorkDir     string
	Mounts      []containerMount
	Labels      map[string]string
	MemoryBytes int64 // 0 = unlimited
	NanoCPUs    int64 // 0 = unlimited; 1e9 = 1 CPU
	NetworkMode string
	AutoRemove  bool                   // remove container automatically when it exits
	Ports       []containerPortBinding // published TCP ports; empty in host-network mode
}

type containerMount struct {
	Source string
	Target string
	Mode   string // "rw" or "ro"
}

// containerPortBinding describes a single TCP port published from the
// container (ContainerPort) to the host (HostIP:HostPort). Used in bridge
// network mode to expose the app's listener back to the in-process proxy.
type containerPortBinding struct {
	ContainerPort int
	HostPort      int
	HostIP        string // typically "127.0.0.1"
}

type containerState struct {
	Running  bool
	Paused   bool
	Pid      int
	ExitCode int
}

type containerSummary struct {
	ID     string
	Labels map[string]string
	State  string
	// MountSources is nil when the daemon did not report the mounts.
	MountSources []string
}

// ensureImage makes image present in the daemon's local cache, pulling it on
// demand. Container create fails with a 404 "No such image" if the image is
// absent, so a deploy onto a host that has never run the app (any fresh worker
// or CI runner) needs the pull. A cached image is left untouched so a
// steady-state start neither contacts the registry nor pays a pull round-trip.
func (c *dockerClient) ensureImage(image string) error {
	if c.imageExists(image) {
		return nil
	}
	return c.pullImage(image)
}

// imageExists reports whether image is already in the daemon's local cache. Any
// transport error or non-200 status is treated as "not present" so ensureImage
// falls through to a pull rather than failing the start outright.
func (c *dockerClient) imageExists(image string) bool {
	resp, err := c.hc.Get(c.base + "/images/" + image + "/json")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body) //nolint:errcheck
	return resp.StatusCode == http.StatusOK
}

// pullImage pulls image via the Docker pull API. The endpoint streams NDJSON
// progress and only finishes the download once the body is drained; a mid-pull
// failure is reported as a JSON object with an "error" field while the HTTP
// status stays 200, so the stream is scanned for one.
func (c *dockerClient) pullImage(image string) error {
	fromImage, tag := splitImageTag(image)
	q := url.Values{"fromImage": {fromImage}}
	if tag != "" {
		q.Set("tag", tag)
	}
	resp, err := c.stream.Post(c.base+"/images/create?"+q.Encode(), "application/json", nil)
	if err != nil {
		return fmt.Errorf("pull image %s: %w", image, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("pull image %s: status %d: %s", image, resp.StatusCode, body)
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("pull image %s: read progress: %w", image, err)
		}
		if msg.Error != "" {
			return fmt.Errorf("pull image %s: %s", image, msg.Error)
		}
	}
}

// splitImageTag splits a Docker image reference into the fromImage + tag the
// pull API expects. The tag is the part after the last colon, but only when that
// colon falls in the final path segment (after the last slash), so a registry
// host:port (e.g. registry:5000/repo) is not mistaken for a tag. A digest-pinned
// ref is passed through whole as fromImage (Docker pulls it by digest); an
// untagged ref defaults to "latest".
func splitImageTag(image string) (fromImage, tag string) {
	if strings.LastIndex(image, "@") >= 0 {
		return image, ""
	}
	if colon := strings.LastIndex(image, ":"); colon > strings.LastIndex(image, "/") {
		return image[:colon], image[colon+1:]
	}
	return image, "latest"
}

// defaultNetworkMode resolves the Docker network mode for a container, failing
// secure: an unset mode becomes "bridge" (an isolated network namespace), never
// "host" (which shares the host stack and is the least isolated option). An
// explicit mode is preserved.
func defaultNetworkMode(mode string) string {
	if mode == "" {
		return "bridge"
	}
	return mode
}

// iccOption is the bridge driver's switch for inter-container communication,
// which is on unless a network says otherwise.
const iccOption = "com.docker.network.bridge.enable_icc"

// ensureAppNetwork makes a user-defined bridge network named `name` present on
// which containers cannot reach each other directly (inter-container
// communication, ICC, is disabled) - only the host-published loopback ports the
// proxy dials remain reachable. A network that exists already, or that
// something else creates meanwhile (409 Conflict), is used only when it has
// those properties.
func (c *dockerClient) ensureAppNetwork(name string) error {
	exists, err := c.checkAppNetwork(name)
	if err != nil || exists {
		return err
	}
	body, err := json.Marshal(map[string]any{
		"Name":    name,
		"Driver":  "bridge",
		"Options": map[string]string{iccOption: "false"},
	})
	if err != nil {
		return fmt.Errorf("create network %s: %w", name, err)
	}
	resp, err := c.hc.Post(c.base+"/networks/create", "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create network %s: %w", name, err)
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(resp.Body)
	switch resp.StatusCode {
	case http.StatusCreated:
		return nil
	case http.StatusConflict:
		if exists, err := c.checkAppNetwork(name); err != nil || exists {
			return err
		}
	}
	return fmt.Errorf("create network %s: daemon returned %d: %s", name, resp.StatusCode, rb)
}

// checkAppNetwork reports whether the network called name exists, and fails
// when containers on it could reach each other.
func (c *dockerClient) checkAppNetwork(name string) (exists bool, err error) {
	resp, err := c.hc.Get(c.base + "/networks/" + name)
	if err != nil {
		return false, fmt.Errorf("inspect network %s: %w", name, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, fmt.Errorf("inspect network %s: %w", name, err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("inspect network %s: daemon returned %d: %s", name, resp.StatusCode, body)
	}
	var network struct {
		Driver  string
		Options map[string]string
	}
	if err := json.Unmarshal(body, &network); err != nil {
		return false, fmt.Errorf("inspect network %s: %w", name, err)
	}
	var problem string
	if network.Driver != "bridge" {
		problem = fmt.Sprintf("its driver is %q instead of \"bridge\"", network.Driver)
	} else if value, set := network.Options[iccOption]; !set {
		problem = iccOption + " is not set to \"false\""
	} else if icc, err := strconv.ParseBool(value); err != nil || icc {
		problem = fmt.Sprintf("%s is %q instead of \"false\"", iccOption, value)
	}
	if problem != "" {
		return true, fmt.Errorf("docker network %q does not keep app containers apart: %s; "+
			"stop its containers, run `docker network rm %s`, and start the app again, which creates it correctly", name, problem, name)
	}
	return true, nil
}

// createContainer creates a container and returns its ID.
func (c *dockerClient) createContainer(cfg containerConfig) (string, error) {
	mounts := make([]map[string]any, len(cfg.Mounts))
	for i, m := range cfg.Mounts {
		mounts[i] = map[string]any{
			"Type":     "bind",
			"Source":   m.Source,
			"Target":   m.Target,
			"ReadOnly": m.Mode == "ro",
		}
	}
	networkMode := defaultNetworkMode(cfg.NetworkMode)
	hostConfig := map[string]any{
		"Mounts":      mounts,
		"NetworkMode": networkMode,
		"Memory":      cfg.MemoryBytes,
		"NanoCPUs":    cfg.NanoCPUs,
		"AutoRemove":  cfg.AutoRemove,
		// Defensive container hardening, safe for a Shiny serving process:
		// no-new-privileges blocks setuid escalation, CapDrop ALL removes every
		// Linux capability (a serving process needs none), and PidsLimit contains
		// fork bombs. The root filesystem stays writable so apps can still use
		// /tmp, $HOME, and dependency caches.
		"SecurityOpt": []string{"no-new-privileges:true"},
		"CapDrop":     []string{"ALL"},
		"PidsLimit":   512,
	}
	body := map[string]any{
		"Image":      cfg.Image,
		"Cmd":        cfg.Cmd,
		"Env":        cfg.Env,
		"WorkingDir": cfg.WorkDir,
		"Labels":     cfg.Labels,
		"HostConfig": hostConfig,
	}
	// Run as a specific uid:gid when set (empty leaves the image default).
	if cfg.User != "" {
		body["User"] = cfg.User
	}
	// Translate ports to Docker's PortBindings + ExposedPorts shape. The
	// PortBindings value is a map keyed by "<port>/tcp" → []map{HostIp,HostPort}.
	// ExposedPorts is required for bridge mode even when PortBindings is set.
	if len(cfg.Ports) > 0 {
		exposed := make(map[string]struct{}, len(cfg.Ports))
		bindings := make(map[string][]map[string]string, len(cfg.Ports))
		for _, p := range cfg.Ports {
			key := fmt.Sprintf("%d/tcp", p.ContainerPort)
			exposed[key] = struct{}{}
			bindings[key] = append(bindings[key], map[string]string{
				"HostIp":   p.HostIP,
				"HostPort": fmt.Sprintf("%d", p.HostPort),
			})
		}
		body["ExposedPorts"] = exposed
		hostConfig["PortBindings"] = bindings
	}
	var resp struct {
		Id string `json:"Id"`
	}
	if err := c.post("/containers/create", body, &resp); err != nil {
		return "", fmt.Errorf("create container: %w", err)
	}
	return resp.Id, nil
}

// startContainer starts a created container by ID.
func (c *dockerClient) startContainer(id string) error {
	return c.postEmpty(fmt.Sprintf("/containers/%s/start", id))
}

// pauseContainer freezes a running container's processes via the cgroup freezer
// (POST /containers/{id}/pause). The container keeps its memory and PID; thaw it
// with unpauseContainer.
func (c *dockerClient) pauseContainer(id string) error {
	return c.postEmpty(fmt.Sprintf("/containers/%s/pause", id))
}

// unpauseContainer thaws a paused container (POST /containers/{id}/unpause).
func (c *dockerClient) unpauseContainer(id string) error {
	return c.postEmpty(fmt.Sprintf("/containers/%s/unpause", id))
}

// removeContainer forcibly removes a container.
func (c *dockerClient) removeContainer(id string) error {
	url := fmt.Sprintf("%s/containers/%s?force=true", c.base, id)
	req, err := http.NewRequest(http.MethodDelete, url, nil)
	if err != nil {
		return fmt.Errorf("remove container: %w", err)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("remove container: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("remove container: status %d: %s", resp.StatusCode, body)
	}
	io.Copy(io.Discard, resp.Body) //nolint:errcheck
	return nil
}

// inspectContainer returns the running state of a container.
func (c *dockerClient) inspectContainer(id string) (containerState, error) {
	var resp struct {
		State struct {
			Running  bool `json:"Running"`
			Paused   bool `json:"Paused"`
			Pid      int  `json:"Pid"`
			ExitCode int  `json:"ExitCode"`
		} `json:"State"`
	}
	if err := c.get(fmt.Sprintf("/containers/%s/json", id), &resp); err != nil {
		return containerState{}, fmt.Errorf("inspect container: %w", err)
	}
	return containerState{Running: resp.State.Running, Paused: resp.State.Paused, Pid: resp.State.Pid, ExitCode: resp.State.ExitCode}, nil
}

// errContainerNotFound reports that Docker has no container with the given
// ID: it was removed, so nothing of it can still be running.
var errContainerNotFound = errors.New("no such container")

// waitContainer blocks until the container exits and returns its exit code.
// ctx cancellation aborts the wait. A container Docker does not know yields
// an error wrapping errContainerNotFound.
func (c *dockerClient) waitContainer(ctx context.Context, id string) (int, error) {
	url := fmt.Sprintf("%s/containers/%s/wait?condition=not-running", c.base, id)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.stream.Do(req)
	if err != nil {
		return 0, fmt.Errorf("wait container: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("wait container: %w: %s", errContainerNotFound, body)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("wait container: status %d: %s", resp.StatusCode, body)
	}
	var result struct {
		StatusCode int `json:"StatusCode"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, fmt.Errorf("wait container: decode response: %w", err)
	}
	return result.StatusCode, nil
}

// containerStats returns CPU percent and RSS bytes for a running container.
// Uses the Docker one-shot stats endpoint (stream=false).
func (c *dockerClient) containerStats(ctx context.Context, id string) (*float64, uint64, error) {
	url := fmt.Sprintf("%s/containers/%s/stats?stream=false", c.base, id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("container stats: %w", err)
	}
	defer resp.Body.Close()

	var stats struct {
		CPUStats struct {
			CPUUsage struct {
				TotalUsage uint64 `json:"total_usage"`
			} `json:"cpu_usage"`
			SystemUsage uint64 `json:"system_cpu_usage"`
			OnlineCPUs  int    `json:"online_cpus"`
		} `json:"cpu_stats"`
		PreCPUStats struct {
			CPUUsage struct {
				TotalUsage uint64 `json:"total_usage"`
			} `json:"cpu_usage"`
			SystemUsage uint64 `json:"system_cpu_usage"`
		} `json:"precpu_stats"`
		MemoryStats struct {
			Usage uint64 `json:"usage"`
			Cache uint64 `json:"cache"` // v1 cgroups
			Stats struct {
				InactiveFile uint64 `json:"inactive_file"` // v2 cgroups
			} `json:"stats"`
		} `json:"memory_stats"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return nil, 0, fmt.Errorf("decode stats: %w", err)
	}

	// CPU percent calculation per Docker documentation. The rate is meaningful
	// only against a previous reading, which the daemon supplies as precpu_stats.
	// Some engine versions send that block zeroed for a one-shot (stream=false)
	// query; taking the difference anyway would divide this container's total
	// usage by the host's usage since boot and report a fraction of a percent for
	// a container pinning a core. An absent baseline is reported as an absent
	// rate instead.
	numCPU := stats.CPUStats.OnlineCPUs
	if numCPU == 0 {
		numCPU = 1
	}
	var cpuPercent *float64
	if stats.PreCPUStats.SystemUsage > 0 {
		cpuDelta := float64(stats.CPUStats.CPUUsage.TotalUsage) - float64(stats.PreCPUStats.CPUUsage.TotalUsage)
		systemDelta := float64(stats.CPUStats.SystemUsage) - float64(stats.PreCPUStats.SystemUsage)
		if systemDelta > 0 {
			pct := (cpuDelta / systemDelta) * float64(numCPU) * 100.0
			cpuPercent = &pct
		}
	}

	// RSS excludes page cache (not real memory pressure).
	rss := stats.MemoryStats.Usage
	if stats.MemoryStats.Cache > 0 {
		rss -= stats.MemoryStats.Cache
	} else if stats.MemoryStats.Stats.InactiveFile > 0 {
		rss -= stats.MemoryStats.Stats.InactiveFile
	}

	return cpuPercent, rss, nil
}

// listContainers returns containers in every state matching the given filters
// JSON string. all=1 is required for startup orphan cleanup: Docker otherwise
// returns only running containers and exited managed replicas accumulate.
// Example filtersJSON: `{"label":["shinyhub.slug"]}`
func (c *dockerClient) listContainers(filtersJSON string) ([]containerSummary, error) {
	reqURL := fmt.Sprintf("%s/containers/json?all=1&filters=%s", c.base, url.QueryEscape(filtersJSON))
	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list containers: unexpected HTTP status %d", resp.StatusCode)
	}
	var raw []struct {
		ID     string            `json:"Id"`
		Labels map[string]string `json:"Labels"`
		State  string            `json:"State"`
		Mounts *[]struct {
			Source string `json:"Source"`
		} `json:"Mounts"`
	}
	decoder := json.NewDecoder(resp.Body)
	if err := decoder.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode containers: %w", err)
	}
	// Inventory is used as proof of removal. A null response is not an
	// authoritative empty list and must not release reserved capacity.
	if raw == nil {
		return nil, fmt.Errorf("decode containers: expected an array, got null")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("decode containers: unexpected trailing data")
	}
	out := make([]containerSummary, len(raw))
	for i, r := range raw {
		if strings.TrimSpace(r.ID) == "" {
			return nil, fmt.Errorf("decode containers: missing container identity")
		}
		out[i] = containerSummary{ID: r.ID, Labels: r.Labels, State: r.State}
		if r.Mounts != nil {
			out[i].MountSources = make([]string, 0, len(*r.Mounts))
			for _, m := range *r.Mounts {
				if m.Source != "" {
					out[i].MountSources = append(out[i].MountSources, m.Source)
				}
			}
		}
	}
	return out, nil
}

// killContainer sends a signal to a container. A 404 response means the
// container is already gone and is treated as a no-op.
func (c *dockerClient) killContainer(id string, sig string) error {
	path := fmt.Sprintf("/containers/%s/kill?signal=%s", id, sig)
	req, err := http.NewRequest(http.MethodPost, c.base+path, nil)
	if err != nil {
		return fmt.Errorf("kill container: %w", err)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("kill container: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		io.Copy(io.Discard, resp.Body) //nolint:errcheck
		return nil
	}
	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("kill container: status %d: %s", resp.StatusCode, body)
}

// publishedHostPort returns the host port the container's first published TCP
// port maps to, or 0 when nothing is published (for example host-network mode).
// A replica container publishes exactly one port, so the first binding is the
// one the data plane needs.
func (c *dockerClient) publishedHostPort(id string) (int, error) {
	var resp struct {
		NetworkSettings struct {
			Ports map[string][]struct {
				HostIP   string `json:"HostIp"`
				HostPort string `json:"HostPort"`
			} `json:"Ports"`
		} `json:"NetworkSettings"`
	}
	if err := c.get(fmt.Sprintf("/containers/%s/json", id), &resp); err != nil {
		return 0, fmt.Errorf("inspect container ports: %w", err)
	}
	for _, bindings := range resp.NetworkSettings.Ports {
		for _, b := range bindings {
			if b.HostPort == "" {
				continue
			}
			p, err := strconv.Atoi(b.HostPort)
			if err != nil {
				return 0, fmt.Errorf("parse host port %q: %w", b.HostPort, err)
			}
			return p, nil
		}
	}
	return 0, nil
}

// --- helpers ---

func (c *dockerClient) post(path string, body any, out any) error {
	return c.postContext(context.Background(), path, body, out)
}

func (c *dockerClient) postContext(ctx context.Context, path string, body any, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("post %s: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("status %d: %s", resp.StatusCode, rawBody)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (c *dockerClient) postEmpty(path string) error {
	req, err := http.NewRequest(http.MethodPost, c.base+path, nil)
	if err != nil {
		return fmt.Errorf("post %s: %w", path, err)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("status %d: %s", resp.StatusCode, body)
	}
	return nil
}

func (c *dockerClient) get(path string, out any) error {
	resp, err := c.hc.Get(c.base + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("status %d: %s", resp.StatusCode, body)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
