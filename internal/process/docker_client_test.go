package process

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestDockerClient wires a dockerClient to a httptest.Server using TCP (not Unix socket).
func newTestDockerClient(srv *httptest.Server) *dockerClient {
	return &dockerClient{base: srv.URL, hc: srv.Client(), stream: srv.Client()}
}

// TestEnsureImagePullsWhenMissing verifies the runtime pulls an app image that
// is not in the daemon's local cache before creating a container. Without this a
// deploy onto a fresh host (every clean CI runner) fails with a 404 "No such
// image" because the container create assumes the image is already present.
func TestEnsureImagePullsWhenMissing(t *testing.T) {
	present := false
	var pulledFromImage, pulledTag string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			if present {
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(map[string]string{"Id": "img1"})
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create"):
			pulledFromImage = r.URL.Query().Get("fromImage")
			pulledTag = r.URL.Query().Get("tag")
			present = true
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"status":"Pulling from astral-sh/uv"}`+"\n"+`{"status":"Status: Downloaded newer image"}`+"\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestDockerClient(srv)
	if err := c.ensureImage("ghcr.io/astral-sh/uv:python3.12-bookworm-slim"); err != nil {
		t.Fatalf("ensureImage: %v", err)
	}
	if pulledFromImage != "ghcr.io/astral-sh/uv" || pulledTag != "python3.12-bookworm-slim" {
		t.Fatalf("pulled fromImage=%q tag=%q, want ghcr.io/astral-sh/uv / python3.12-bookworm-slim", pulledFromImage, pulledTag)
	}
}

// TestEnsureImageSkipsPullWhenPresent verifies a cached image is not re-pulled,
// so a steady-state start does not require registry reachability or pay a pull
// round-trip on every replica boot.
func TestEnsureImageSkipsPullWhenPresent(t *testing.T) {
	pulled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "img1"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create"):
			pulled = true
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestDockerClient(srv)
	if err := c.ensureImage("rocker/r-base:latest"); err != nil {
		t.Fatalf("ensureImage: %v", err)
	}
	if pulled {
		t.Fatal("pulled an image that was already present")
	}
}

// TestEnsureImageSurfacesPullStreamError verifies a pull that fails mid-stream
// (Docker reports it as a JSON {"error":...} line while the HTTP status stays
// 200) is surfaced as an error rather than silently treated as success.
func TestEnsureImageSurfacesPullStreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create"):
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"status":"Pulling"}`+"\n"+`{"error":"manifest unknown"}`+"\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestDockerClient(srv)
	err := c.ensureImage("ghcr.io/x/missing:tag")
	if err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Fatalf("ensureImage err = %v, want an error surfacing 'manifest unknown'", err)
	}
}

func TestDockerClientCreateAndStart(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
			json.NewDecoder(r.Body).Decode(&gotBody)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"Id": "abc123"})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestDockerClient(srv)
	id, err := c.createContainer(containerConfig{
		Image:   "alpine",
		Cmd:     []string{"sleep", "10"},
		WorkDir: "/app",
	})
	if err != nil {
		t.Fatalf("createContainer: %v", err)
	}
	if id != "abc123" {
		t.Errorf("expected id abc123, got %s", id)
	}

	if err := c.startContainer(id); err != nil {
		t.Fatalf("startContainer: %v", err)
	}
}

func TestDockerClientInspect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/json") {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"State": map[string]any{"Running": true, "Pid": 1234},
			})
		}
	}))
	defer srv.Close()

	c := newTestDockerClient(srv)
	state, err := c.inspectContainer("abc123")
	if err != nil {
		t.Fatalf("inspectContainer: %v", err)
	}
	if !state.Running {
		t.Error("expected Running=true")
	}
	if state.Pid != 1234 {
		t.Errorf("expected Pid=1234, got %d", state.Pid)
	}
}

func TestDockerClientContainerStatsFormula(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/stats") {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"cpu_stats": map[string]any{
					"cpu_usage":        map[string]any{"total_usage": uint64(200_000_000)},
					"system_cpu_usage": uint64(1_000_000_000),
					"online_cpus":      2,
				},
				"precpu_stats": map[string]any{
					"cpu_usage":        map[string]any{"total_usage": uint64(100_000_000)},
					"system_cpu_usage": uint64(900_000_000),
				},
				"memory_stats": map[string]any{
					"usage": uint64(50 * 1024 * 1024),
					"cache": uint64(10 * 1024 * 1024),
				},
			})
		}
	}))
	defer srv.Close()

	c := newTestDockerClient(srv)
	cpu, rss, err := c.containerStats(context.Background(), "abc")
	if err != nil {
		t.Fatalf("containerStats: %v", err)
	}
	// cpuDelta=100M, systemDelta=100M, numCPU=2 → (100M/100M)*2*100 = 200%
	if cpu == nil {
		t.Fatalf("expected cpu=200.0, got nil")
	}
	if *cpu != 200.0 {
		t.Errorf("expected cpu=200.0, got %f", *cpu)
	}
	// rss = 50MB - 10MB cache = 40MB
	if rss != 40*1024*1024 {
		t.Errorf("expected rss=40MB, got %d", rss)
	}
}

func TestDockerClientContainerStatsWithoutBaseline(t *testing.T) {
	// Some engine versions answer a one-shot (stream=false) stats query with a
	// zeroed precpu_stats block. There is no previous reading to subtract, so
	// there is no rate to report. Differencing against the zero would divide the
	// container's total usage by the host's usage since boot: the container
	// below has burned a full second of CPU, yet the old arithmetic called that
	// 0.02% and every consumer drew a flat idle line for a container pinning a
	// core.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/stats") {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"cpu_stats": map[string]any{
					"cpu_usage":        map[string]any{"total_usage": uint64(1_000_000_000)},
					"system_cpu_usage": uint64(5_000_000_000_000),
					"online_cpus":      2,
				},
				"precpu_stats": map[string]any{
					"cpu_usage":        map[string]any{"total_usage": uint64(0)},
					"system_cpu_usage": uint64(0),
				},
				"memory_stats": map[string]any{
					"usage": uint64(50 * 1024 * 1024),
					"cache": uint64(10 * 1024 * 1024),
				},
			})
		}
	}))
	defer srv.Close()

	c := newTestDockerClient(srv)
	cpu, rss, err := c.containerStats(context.Background(), "abc")
	if err != nil {
		t.Fatalf("containerStats: %v", err)
	}
	if cpu != nil {
		t.Errorf("expected cpu=nil without a baseline, got %f", *cpu)
	}
	// RSS needs no baseline, so it is still reported.
	if rss != 40*1024*1024 {
		t.Errorf("expected rss=40MB, got %d", rss)
	}
}

// TestDockerClientCreateContainer_PortBindingsJSONShape verifies the wire
// shape Docker requires for port publishing: ExposedPorts at the top level
// AND HostConfig.PortBindings, both keyed by "<port>/tcp", with a single
// {HostIp, HostPort} entry per container port. Mistakes in this shape are
// silently ignored by the daemon, which is why we lock it down explicitly.
func TestDockerClientCreateContainer_PortBindingsJSONShape(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create") {
			json.NewDecoder(r.Body).Decode(&captured)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"Id": "p1"})
		}
	}))
	defer srv.Close()

	c := newTestDockerClient(srv)
	if _, err := c.createContainer(containerConfig{
		Image:       "alpine",
		WorkDir:     "/app",
		NetworkMode: "bridge",
		Ports: []containerPortBinding{
			{ContainerPort: 31415, HostPort: 31415, HostIP: "127.0.0.1"},
		},
	}); err != nil {
		t.Fatalf("createContainer: %v", err)
	}

	exposed, ok := captured["ExposedPorts"].(map[string]any)
	if !ok {
		t.Fatalf("expected top-level ExposedPorts map, got %v", captured["ExposedPorts"])
	}
	if _, ok := exposed["31415/tcp"]; !ok {
		t.Errorf("ExposedPorts must contain 31415/tcp, got %v", exposed)
	}

	host, ok := captured["HostConfig"].(map[string]any)
	if !ok {
		t.Fatalf("expected HostConfig, got %v", captured["HostConfig"])
	}
	bindings, ok := host["PortBindings"].(map[string]any)
	if !ok {
		t.Fatalf("expected HostConfig.PortBindings map, got %v", host["PortBindings"])
	}
	entry, ok := bindings["31415/tcp"].([]any)
	if !ok || len(entry) != 1 {
		t.Fatalf("expected single PortBindings[31415/tcp] entry, got %v", bindings["31415/tcp"])
	}
	first, _ := entry[0].(map[string]any)
	if first["HostIp"] != "127.0.0.1" {
		t.Errorf("HostIp = %v, want 127.0.0.1", first["HostIp"])
	}
	if first["HostPort"] != "31415" {
		t.Errorf("HostPort = %v, want \"31415\"", first["HostPort"])
	}
}

// TestDockerClientCreateContainer_NoPortsOmitsBindings verifies that omitting
// Ports entirely produces a body with neither ExposedPorts nor PortBindings —
// host-network mode containers must not carry vestigial port-binding fields.
func TestDockerClientCreateContainer_NoPortsOmitsBindings(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create") {
			json.NewDecoder(r.Body).Decode(&captured)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"Id": "p2"})
		}
	}))
	defer srv.Close()

	c := newTestDockerClient(srv)
	if _, err := c.createContainer(containerConfig{
		Image:       "alpine",
		WorkDir:     "/app",
		NetworkMode: "host",
	}); err != nil {
		t.Fatalf("createContainer: %v", err)
	}

	if _, ok := captured["ExposedPorts"]; ok {
		t.Errorf("ExposedPorts must be absent when Ports is empty, got %v", captured["ExposedPorts"])
	}
	host, _ := captured["HostConfig"].(map[string]any)
	if _, ok := host["PortBindings"]; ok {
		t.Errorf("HostConfig.PortBindings must be absent when Ports is empty, got %v", host["PortBindings"])
	}
}

func TestDockerClientListByLabelUsesExactManagedFilterAndIncludesExited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/containers/json" {
			if got := r.URL.Query().Get("all"); got != "1" {
				t.Errorf("all query = %q, want 1", got)
			}
			if got := r.URL.Query().Get("filters"); got != ManagedContainerFilterJSON {
				t.Errorf("filters query = %q, want %q", got, ManagedContainerFilterJSON)
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "cid-running", "Labels": map[string]string{LabelManaged: "true"}, "State": "running", "Mounts": []map[string]any{
					{"Type": "bind", "Source": "/srv/bundle", "Destination": "/app"}, {"Type": "bind", "Source": "/srv/data", "Destination": "/app-data"},
				}},
				{"Id": "cid-exited", "Labels": map[string]string{LabelManaged: "true"}, "State": "exited"},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := newTestDockerClient(srv)
	containers, err := c.listContainers(ManagedContainerFilterJSON)
	if err != nil {
		t.Fatalf("listContainers: %v", err)
	}
	if len(containers) != 2 {
		t.Fatalf("containers = %v, want running and exited managed containers", containers)
	}
	if containers[0].ID != "cid-running" || containers[0].State != "running" {
		t.Errorf("running container = %+v", containers[0])
	}
	if containers[1].ID != "cid-exited" || containers[1].State != "exited" {
		t.Errorf("exited container = %+v", containers[1])
	}
	if got := containers[0].MountSources; len(got) != 2 || got[0] != "/srv/bundle" || got[1] != "/srv/data" {
		t.Errorf("mount sources = %q, want the two bind sources", got)
	}
	if containers[1].MountSources != nil {
		t.Errorf("mount sources of a container the daemon reported none for = %q, want nil for unknown", containers[1].MountSources)
	}
}

func TestDockerClientListContainersRejectsUnverifiedEmptyInventory(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		wantError bool
	}{
		{"failed empty array", http.StatusInternalServerError, "[]", true},
		{"failed null", http.StatusInternalServerError, "null", true},
		{"successful null", http.StatusOK, "null", true},
		{"missing identity", http.StatusOK, `[{}]`, true},
		{"empty identity", http.StatusOK, `[{"Id":""}]`, true},
		{"null row", http.StatusOK, `[null]`, true},
		{"trailing value", http.StatusOK, `[] []`, true},
		{"trailing garbage", http.StatusOK, `[] invalid`, true},
		{"authoritative empty array", http.StatusOK, "[]", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			containers, err := newTestDockerClient(server).listContainers(ManagedContainerFilterJSON)
			if tc.wantError {
				if err == nil {
					t.Fatalf("HTTP %d %s accepted as absence proof: %+v", tc.status, tc.body, containers)
				}
				return
			}
			if err != nil || containers == nil || len(containers) != 0 {
				t.Fatalf("valid empty inventory = %+v, err=%v", containers, err)
			}
		})
	}
}
