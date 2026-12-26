package process

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

const dockerSocketPath = "/var/run/docker.sock"

// dockerRuntimeWithImage returns a real DockerRuntime with imageRef ready to
// run. It transparently pulls imageRef when missing so CI runners do not need
// to pre-seed an image cache. The test is skipped (not failed) if either the
// daemon or the registry cannot satisfy the precondition; image-cache state
// and network reachability are environmental, not behaviour the code under
// test is responsible for.
func dockerRuntimeWithImage(t *testing.T, imageRef string) *DockerRuntime {
	t.Helper()
	// Use "host" network so the integration tests don't need TCP port
	// publishing on the test daemon's loopback (which would race with parallel
	// runs that all want the same host port).
	rt, err := NewDockerRuntime(dockerSocketPath, imageRef, imageRef, "host")
	if err != nil {
		t.Skipf("Docker daemon unavailable: %v", err)
	}
	ensureDockerImage(t, rt.client, imageRef)
	return rt
}

// ensureDockerImage makes imageRef present in the daemon's local cache, pulling
// it on demand. Callers should already hold a working *dockerClient. The test
// is skipped on any environmental failure (no network, registry rate-limit,
// daemon refusal) — failing would mask cache state as a code defect.
func ensureDockerImage(t *testing.T, c *dockerClient, imageRef string) {
	t.Helper()
	inspectPath := "/images/" + url.PathEscape(imageRef) + "/json"
	if err := c.get(inspectPath, nil); err == nil {
		return
	}

	repo, tag, ok := strings.Cut(imageRef, ":")
	if !ok {
		tag = "latest"
	}
	pullURL := c.base + "/images/create?fromImage=" + url.QueryEscape(repo) + "&tag=" + url.QueryEscape(tag)
	req, err := http.NewRequest(http.MethodPost, pullURL, nil)
	if err != nil {
		t.Skipf("ensure %s: build pull request: %v", imageRef, err)
	}
	resp, err := c.stream.Do(req)
	if err != nil {
		t.Skipf("ensure %s: pull dispatch: %v", imageRef, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		t.Skipf("ensure %s: daemon returned %d: %s", imageRef, resp.StatusCode, body)
	}
	// The Docker pull API streams JSON progress lines; the actual download
	// only completes once the response body is fully drained.
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Skipf("ensure %s: pull stream interrupted: %v", imageRef, err)
	}
	if err := c.get(inspectPath, nil); err != nil {
		t.Skipf("ensure %s: image still missing after pull: %v", imageRef, err)
	}
}

func newDockerRuntimeWithServer(t *testing.T, handler http.Handler) *DockerRuntime {
	t.Helper()
	return newDockerRuntimeWithServerAndMode(t, handler, "host")
}

func newDockerRuntimeWithServerAndMode(t *testing.T, handler http.Handler, networkMode string) *DockerRuntime {
	t.Helper()
	// Make every image look already-present so Start's ensureImage is a no-op:
	// these tests exercise container create/start/networking, not image pulling
	// (that is covered directly against the dockerClient). Registering on the
	// passed mux keeps each test's explicit routes intact.
	if mux, ok := handler.(*http.ServeMux); ok {
		mux.HandleFunc("/images/", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"Id":"img-present"}`)
		})
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client := &dockerClient{base: srv.URL, hc: srv.Client(), stream: srv.Client()}
	return &DockerRuntime{
		client:      client,
		pythonImage: "uv-test:latest",
		rImage:      "r-test:latest",
		networkMode: networkMode,
	}
}

// TestDockerRuntime_EnsureAppNetwork_RealDaemon proves, against a real Docker
// daemon, that bridge mode provisions the dedicated app network with
// inter-container communication disabled, and does so idempotently. Combined
// with TestDockerRuntime_Start_BridgeUsesIsolatedICCNetwork (which proves a
// container is attached to appNetworkName), this establishes the full isolation
// chain: app containers share a network on which they cannot reach each other.
// Skipped (not failed) when no daemon is available - that is environmental.
func TestDockerRuntime_EnsureAppNetwork_RealDaemon(t *testing.T) {
	rt, err := NewDockerRuntime(dockerSocketPath, "alpine:3", "alpine:3", "bridge")
	if err != nil {
		t.Skipf("Docker daemon unavailable: %v", err)
	}

	network, err := rt.containerNetwork()
	if err != nil {
		t.Fatalf("containerNetwork: %v", err)
	}
	if network != appNetworkName {
		t.Fatalf("bridge mode network = %q, want %q", network, appNetworkName)
	}

	var got struct {
		Name    string            `json:"Name"`
		Driver  string            `json:"Driver"`
		Options map[string]string `json:"Options"`
	}
	if err := rt.client.get("/networks/"+appNetworkName, &got); err != nil {
		t.Fatalf("inspect network %s: %v", appNetworkName, err)
	}
	if got.Driver != "bridge" {
		t.Errorf("network driver = %q, want bridge", got.Driver)
	}
	if got.Options["com.docker.network.bridge.enable_icc"] != "false" {
		t.Errorf("app network must disable inter-container communication (ICC), got Options=%v", got.Options)
	}

	// Idempotent: a second resolve on an existing network must succeed.
	if _, err := rt.containerNetwork(); err != nil {
		t.Errorf("containerNetwork must be idempotent on an existing network, got %v", err)
	}
}

// appNetworkDaemon answers for the app network only. inspect holds the body of
// each successive GET; an empty body means the network does not exist.
func appNetworkDaemon(createStatus int, inspect ...string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `"OK"`) })
	mux.HandleFunc("POST /networks/create", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(createStatus)
		_, _ = io.WriteString(w, `{"message":"create answered"}`)
	})
	mux.HandleFunc("GET /networks/"+appNetworkName, func(w http.ResponseWriter, _ *http.Request) {
		body := inspect[0]
		if len(inspect) > 1 {
			inspect = inspect[1:]
		}
		if body == "" {
			w.WriteHeader(http.StatusNotFound)
			body = `{"message":"no such network"}`
		}
		_, _ = io.WriteString(w, body)
	})
	return mux
}

const (
	isolatedNetwork = `{"Driver":"bridge","Options":{"com.docker.network.bridge.enable_icc":"false"}}`
	defaultNetwork  = `{"Driver":"bridge","Options":{}}`
)

// An app network is used only when containers on it cannot reach each other,
// whoever created it. Everything else refuses the start and says what to do.
func TestDockerRuntime_AppNetworkMustKeepContainersApart(t *testing.T) {
	for name, tc := range map[string]struct {
		create  int
		inspect []string
		refused string
	}{
		"isolated":               {http.StatusTeapot, []string{isolatedNetwork}, ""},
		"other spelling":         {http.StatusTeapot, []string{`{"Driver":"bridge","Options":{"com.docker.network.bridge.enable_icc":"0"}}`}, ""},
		"created":                {http.StatusCreated, []string{""}, ""},
		"option absent":          {http.StatusTeapot, []string{defaultNetwork}, "enable_icc is not set"},
		"no options":             {http.StatusTeapot, []string{`{"Driver":"bridge","Options":null}`}, "enable_icc is not set"},
		"option on":              {http.StatusTeapot, []string{`{"Driver":"bridge","Options":{"com.docker.network.bridge.enable_icc":"true"}}`}, `enable_icc is "true"`},
		"option unreadable":      {http.StatusTeapot, []string{`{"Driver":"bridge","Options":{"com.docker.network.bridge.enable_icc":"nope"}}`}, `enable_icc is "nope"`},
		"other driver":           {http.StatusTeapot, []string{`{"Driver":"overlay","Options":{"com.docker.network.bridge.enable_icc":"false"}}`}, `driver is "overlay"`},
		"lost race, isolated":    {http.StatusConflict, []string{"", isolatedNetwork}, ""},
		"lost race, open":        {http.StatusConflict, []string{"", defaultNetwork}, "enable_icc is not set"},
		"conflict, still absent": {http.StatusConflict, []string{""}, "daemon returned 409"},
		"inspect unreadable":     {http.StatusTeapot, []string{"<html>"}, "inspect network"},
	} {
		t.Run(name, func(t *testing.T) {
			rt := newDockerRuntimeWithServerAndMode(t, appNetworkDaemon(tc.create, tc.inspect...), "bridge")
			_, err := rt.Start(context.Background(), StartParams{Slug: "demo", Dir: t.TempDir(), Command: []string{"true"}, Port: 20124}, &bytes.Buffer{})
			// The daemon has no containers, so an accepted network fails later.
			if refused := err != nil && strings.Contains(err.Error(), "resolve network"); refused != (tc.refused != "") {
				t.Fatalf("Start = %v; want refused for its network = %v", err, tc.refused != "")
			}
			if tc.refused == "" {
				return
			}
			for _, want := range []string{tc.refused, appNetworkName} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
			if strings.Contains(tc.refused, "enable_icc") && !strings.Contains(err.Error(), "docker network rm shinyhub-apps") {
				t.Errorf("error %q does not say how to repair the network", err)
			}
		})
	}
}

func TestNewDockerRuntime_ReportsAnAppNetworkThatDoesNotKeepContainersApart(t *testing.T) {
	// A socket path has to be short, which the test's own directory may not be.
	dir, err := os.MkdirTemp("/tmp", "shinyhub-docker-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	inspect := defaultNetwork
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/networks/") {
			_, _ = io.WriteString(w, inspect)
			return
		}
		_, _ = io.WriteString(w, `"OK"`)
	})
	listener, err := net.Listen("unix", filepath.Join(dir, "docker.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	for _, tc := range []struct {
		inspect, mode string
		reported      bool
	}{
		{defaultNetwork, "bridge", true},
		{defaultNetwork, "", true},
		{isolatedNetwork, "bridge", false},
		{defaultNetwork, "host", false},
	} {
		inspect = tc.inspect
		var log strings.Builder
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
		_, err := NewDockerRuntime(listener.Addr().String(), "python", "r", tc.mode)
		slog.SetDefault(previous)
		if err != nil {
			t.Fatalf("mode %q: %v", tc.mode, err)
		}
		if reported := strings.Contains(log.String(), "level=ERROR") && strings.Contains(log.String(), appNetworkName); reported != tc.reported {
			t.Errorf("mode %q, network %s: reported = %v, want %v:\n%s", tc.mode, tc.inspect, reported, tc.reported, log.String())
		}
	}
}

// TestDefaultNetworkMode_FailsSecureToBridge verifies an unset network mode
// falls back to bridge (an isolated network namespace) rather than host (the
// least isolated mode). A future caller that forgets to set NetworkMode must
// not silently get the host network stack.
func TestDefaultNetworkMode_FailsSecureToBridge(t *testing.T) {
	if got := defaultNetworkMode(""); got != "bridge" {
		t.Errorf("empty network mode must fail secure to bridge, got %q", got)
	}
	if got := defaultNetworkMode("host"); got != "host" {
		t.Errorf("explicit host must be preserved, got %q", got)
	}
	if got := defaultNetworkMode("bridge"); got != "bridge" {
		t.Errorf("explicit bridge must be preserved, got %q", got)
	}
}

func TestDockerLabels_StampsTierAndProvider(t *testing.T) {
	got := dockerLabels(StartParams{Slug: "my-app", Index: 2, Tier: "burst"})
	want := map[string]string{
		LabelManaged:      "true",
		LabelSlug:         "my-app",
		LabelReplicaIndex: "2",
		LabelTier:         "burst",
		LabelProvider:     providerDocker,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("label %q = %q, want %q", k, got[k], v)
		}
	}
}

func TestDockerLabels_EmptyTierDefaultsToDefaultTier(t *testing.T) {
	got := dockerLabels(StartParams{Slug: "my-app", Index: 0})
	if got[LabelTier] != DefaultTier {
		t.Errorf("label %q = %q, want %q", LabelTier, got[LabelTier], DefaultTier)
	}
}

func TestDockerLabels_IncludeDeploymentMetadata(t *testing.T) {
	labels := dockerLabels(StartParams{
		Slug:          "app",
		Index:         1,
		Tier:          "burst",
		DeploymentID:  7,
		AppVersion:    "v3",
		ContentDigest: "sha256:abc",
	})
	if labels[LabelDeploymentID] != "7" {
		t.Errorf("deployment_id label = %q, want 7", labels[LabelDeploymentID])
	}
	if labels[LabelAppVersion] != "v3" {
		t.Errorf("app_version label = %q, want v3", labels[LabelAppVersion])
	}
	if labels[LabelContentDigest] != "sha256:abc" {
		t.Errorf("content_digest label = %q, want sha256:abc", labels[LabelContentDigest])
	}
	// Existing labels remain.
	if labels[LabelSlug] != "app" || labels[LabelReplicaIndex] != "1" || labels[LabelTier] != "burst" {
		t.Errorf("base labels changed: %v", labels)
	}
}

func TestDockerLabels_OmitEmptyDeploymentMetadata(t *testing.T) {
	labels := dockerLabels(StartParams{Slug: "app", Index: 0})
	if _, ok := labels[LabelDeploymentID]; ok {
		t.Error("deployment_id label present for zero DeploymentID")
	}
	if _, ok := labels[LabelAppVersion]; ok {
		t.Error("app_version label present for empty AppVersion")
	}
	if _, ok := labels[LabelContentDigest]; ok {
		t.Error("content_digest label present for empty ContentDigest")
	}
}

func TestDockerRuntimeStart(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/create", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"Id": "cont1"})
	})
	mux.HandleFunc("/containers/cont1/start", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	rt := newDockerRuntimeWithServer(t, mux)
	ep, err := rt.Start(context.Background(), StartParams{
		Slug:    "my-app",
		Dir:     t.TempDir(),
		Command: []string{"uv", "run", "shiny", "run", "app.py"},
		Port:    20001,
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if ep.Handle.ContainerID != "cont1" {
		t.Errorf("expected cont1, got %s", ep.Handle.ContainerID)
	}
}

// TestDockerRuntimeStart_RunsAsBundleOwnerWithWritableHome verifies the app
// container runs as the uid:gid that owns the bundle directory and is given a
// writable HOME. The bundle is bind-mounted rw and uv/renv must write into it,
// but the container drops all capabilities (no CAP_DAC_OVERRIDE), so a root
// process inside cannot bypass file permissions. When the worker and the image's
// default user are different uids (e.g. a non-root worker), the container could
// not write the worker-owned bundle and the app failed to start; running it as
// the bundle's owner restores write access without relying on root.
func TestDockerRuntimeStart_RunsAsBundleOwnerWithWritableHome(t *testing.T) {
	var captured map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/create", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "cont1"})
	})
	mux.HandleFunc("/containers/cont1/start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	bundleDir := t.TempDir()
	fi, err := os.Stat(bundleDir)
	if err != nil {
		t.Fatalf("stat bundle dir: %v", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("no syscall.Stat_t on this platform")
	}
	wantUser := fmt.Sprintf("%d:%d", st.Uid, st.Gid)

	rt := newDockerRuntimeWithServer(t, mux)
	if _, err := rt.Start(context.Background(), StartParams{
		Slug:    "my-app",
		Dir:     bundleDir,
		Command: []string{"uv", "run", "shiny", "run", "app.py"},
		Port:    20001,
	}, &bytes.Buffer{}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if got, _ := captured["User"].(string); got != wantUser {
		t.Errorf("container User = %q, want %q (the bundle dir owner)", got, wantUser)
	}
	var home string
	if env, ok := captured["Env"].([]any); ok {
		for _, e := range env {
			if s, _ := e.(string); strings.HasPrefix(s, "HOME=") {
				home = strings.TrimPrefix(s, "HOME=")
			}
		}
	}
	if home != "/app" {
		t.Errorf("container HOME = %q, want /app (a dir the container owns and can write)", home)
	}
}

func TestDockerRuntimeSignal(t *testing.T) {
	killed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/kill") {
			killed = true
			w.WriteHeader(http.StatusNoContent)
		}
	})

	rt := newDockerRuntimeWithServer(t, mux)
	if err := rt.Signal(RunHandle{ContainerID: "cont1"}, syscall.SIGTERM); err != nil {
		t.Fatalf("Signal: %v", err)
	}
	if !killed {
		t.Error("expected kill request")
	}
}

func TestDockerRuntimeStart_AppDataPathBindsTwiceAndOverridesEnv(t *testing.T) {
	var captured map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/create", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		captured = body
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"Id": "cont-data"})
	})
	mux.HandleFunc("/containers/cont-data/start", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	rt := newDockerRuntimeWithServer(t, mux)
	hostData := "/var/lib/shinyhub/data/demo"

	_, err := rt.Start(context.Background(), StartParams{
		Slug:        "demo",
		Dir:         t.TempDir(),
		Command:     []string{"uv", "run", "shiny", "run", "app.py"},
		Port:        9999,
		AppDataPath: hostData,
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	host, ok := captured["HostConfig"].(map[string]any)
	if !ok {
		t.Fatalf("no HostConfig in body: %v", captured)
	}
	mounts, ok := host["Mounts"].([]any)
	if !ok {
		t.Fatalf("no Mounts in HostConfig: %v", host)
	}

	hasMount := func(target string) bool {
		for _, m := range mounts {
			mm, _ := m.(map[string]any)
			if mm["Source"] == hostData && mm["Target"] == target {
				return true
			}
		}
		return false
	}
	if !hasMount("/app-data") {
		t.Errorf("missing /app-data mount in: %v", mounts)
	}
	if !hasMount("/app/data") {
		t.Errorf("missing /app/data mount in: %v", mounts)
	}

	envRaw, _ := captured["Env"].([]any)
	var lastAppData string
	for _, e := range envRaw {
		s, _ := e.(string)
		if strings.HasPrefix(s, "SHINYHUB_APP_DATA=") {
			lastAppData = strings.TrimPrefix(s, "SHINYHUB_APP_DATA=")
		}
	}
	if lastAppData != "/app-data" {
		t.Errorf("SHINYHUB_APP_DATA last value = %q, want /app-data", lastAppData)
	}
}

// TestDockerRuntimeRunOnce_AppDataPathBindsTwiceAndOverridesEnv mirrors the
// Start-path test for the one-shot/schedule path. Both must bind the host
// data dir at /app-data and /app/data, and both must set
// SHINYHUB_APP_DATA=/app-data so user-supplied env can't shadow the
// platform value. Without this test, the schedule path could regress
// silently — exactly what happened on the native runtime.
func TestDockerRuntimeRunOnce_AppDataPathBindsTwiceAndOverridesEnv(t *testing.T) {
	var captured map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/create", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		captured = body
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"Id": "cont-oneshot"})
	})
	mux.HandleFunc("/containers/cont-oneshot/start", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/containers/cont-oneshot/attach", func(w http.ResponseWriter, r *http.Request) {
		// Attach upgrades to a hijacked TCP stream. The test daemon never
		// produces output; closing immediately is enough.
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/containers/cont-oneshot/wait", func(w http.ResponseWriter, r *http.Request) {
		// Report a clean exit so RunOnce returns without hitting the kill path.
		json.NewEncoder(w).Encode(map[string]int{"StatusCode": 0})
	})

	rt := newDockerRuntimeWithServer(t, mux)
	hostData := "/var/lib/shinyhub/data/demo"

	if _, err := rt.RunOnce(context.Background(), StartParams{
		Slug: "demo", Dir: t.TempDir(),
		Command:     []string{"python", "helpers/show_env.py"},
		Env:         []string{"SHINYHUB_APP_DATA=/evil"},
		AppDataPath: hostData,
	}, &bytes.Buffer{}); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	host, ok := captured["HostConfig"].(map[string]any)
	if !ok {
		t.Fatalf("no HostConfig in body: %v", captured)
	}
	mounts, ok := host["Mounts"].([]any)
	if !ok {
		t.Fatalf("no Mounts in HostConfig: %v", host)
	}

	hasMount := func(target string) bool {
		for _, m := range mounts {
			mm, _ := m.(map[string]any)
			if mm["Source"] == hostData && mm["Target"] == target {
				return true
			}
		}
		return false
	}
	if !hasMount("/app-data") {
		t.Errorf("missing /app-data mount in: %v", mounts)
	}
	if !hasMount("/app/data") {
		t.Errorf("missing /app/data mount in: %v", mounts)
	}

	envRaw, _ := captured["Env"].([]any)
	var lastAppData string
	for _, e := range envRaw {
		s, _ := e.(string)
		if strings.HasPrefix(s, "SHINYHUB_APP_DATA=") {
			lastAppData = strings.TrimPrefix(s, "SHINYHUB_APP_DATA=")
		}
	}
	if lastAppData != "/app-data" {
		t.Errorf("SHINYHUB_APP_DATA last value = %q, want /app-data", lastAppData)
	}
}

func TestDockerRuntimeStart_NoAppDataPathSkipsDataMounts(t *testing.T) {
	var captured map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/create", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		captured = body
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"Id": "cont-nodata"})
	})
	mux.HandleFunc("/containers/cont-nodata/start", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	rt := newDockerRuntimeWithServer(t, mux)
	bundleDir := t.TempDir()

	_, err := rt.Start(context.Background(), StartParams{
		Slug:    "no-data",
		Dir:     bundleDir,
		Command: []string{"uv", "run", "shiny", "run", "app.py"},
		Port:    9999,
		// AppDataPath intentionally empty.
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	host, _ := captured["HostConfig"].(map[string]any)
	mounts, _ := host["Mounts"].([]any)
	for _, m := range mounts {
		mm, _ := m.(map[string]any)
		if mm["Target"] == "/app-data" || mm["Target"] == "/app/data" {
			t.Errorf("should not have data mount when AppDataPath is empty, got %v", mm)
		}
	}
}

// TestAddSharedMounts_PreCreatesMountTargetHostSide locks in the host-side
// pre-creation that prevents the Docker daemon from materializing the bind-
// mount target with root ownership (which would leave the workspace with
// undeletable directories).
func TestAddSharedMounts_PreCreatesMountTargetHostSide(t *testing.T) {
	workspace := t.TempDir()
	sourceData := t.TempDir()
	cfg := &containerConfig{WorkDir: "/app"}

	err := addSharedMounts(cfg,
		[]SharedMount{{SourceSlug: "fetch", HostPath: sourceData}},
		filepath.Join(workspace, "data"),
	)
	if err != nil {
		t.Fatalf("addSharedMounts: %v", err)
	}

	target := filepath.Join(workspace, "data", "shared", "fetch")
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat target: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("expected target %s to be a directory", target)
	}
}

// The app's containers can write to the data directory, so a link they put in
// place of the shared directory must not make the server create directories
// where it points.
func TestAddSharedMounts_RefusesALinkInPlaceOfTheSharedDirectory(t *testing.T) {
	data, other := t.TempDir(), t.TempDir()
	if err := os.Symlink(other, filepath.Join(data, "shared")); err != nil {
		t.Fatal(err)
	}
	cfg := &containerConfig{WorkDir: "/app"}
	if err := addSharedMounts(cfg, []SharedMount{{SourceSlug: "fetch", HostPath: t.TempDir()}}, data); err == nil {
		t.Error("addSharedMounts accepted a link in place of data/shared")
	}
	if entries, err := os.ReadDir(other); err != nil || len(entries) != 0 {
		t.Errorf("the link's target holds %v, %v; want nothing", entries, err)
	}
}

// TestDockerRuntime_AppBindHost_ByMode locks in the per-mode bind address:
// host-network mode keeps the loopback boundary; bridge mode must bind
// 0.0.0.0 so the published 127.0.0.1:port mapping actually routes.
func TestDockerRuntime_AppBindHost_ByMode(t *testing.T) {
	tests := []struct {
		mode string
		want string
	}{
		{"host", "127.0.0.1"},
		{"bridge", "0.0.0.0"},
		{"", "0.0.0.0"}, // unspecified collapses to bridge semantics
	}
	for _, tc := range tests {
		t.Run(tc.mode, func(t *testing.T) {
			rt := &DockerRuntime{networkMode: tc.mode}
			if got := rt.AppBindHost(); got != tc.want {
				t.Errorf("AppBindHost(mode=%q) = %q, want %q", tc.mode, got, tc.want)
			}
		})
	}
}

// TestDockerRuntime_Start_BridgeModePublishesPortToLoopback verifies that
// bridge-network containers ship their listening port back to 127.0.0.1:port
// via PortBindings — the missing piece that would otherwise leave bridge
// containers unreachable from the in-process proxy.
func TestDockerRuntime_Start_BridgeModePublishesPortToLoopback(t *testing.T) {
	var captured map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/create", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"Id": "cont-bridge"})
	})
	mux.HandleFunc("/containers/cont-bridge/start", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	// Bridge mode attaches to the dedicated ICC-disabled network, so Start
	// ensures it first: report not-present then accept the create.
	mux.HandleFunc("/networks/create", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "net-1"})
	})
	mux.HandleFunc("/networks/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	rt := newDockerRuntimeWithServerAndMode(t, mux, "bridge")
	if _, err := rt.Start(context.Background(), StartParams{
		Slug:    "br",
		Dir:     t.TempDir(),
		Command: []string{"true"},
		Port:    20123,
	}, &bytes.Buffer{}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	host, _ := captured["HostConfig"].(map[string]any)
	if got := host["NetworkMode"]; got != appNetworkName {
		t.Errorf("HostConfig.NetworkMode = %v, want the isolated network %q", got, appNetworkName)
	}
	bindings, _ := host["PortBindings"].(map[string]any)
	entry, ok := bindings["20123/tcp"].([]any)
	if !ok || len(entry) == 0 {
		t.Fatalf("expected PortBindings[20123/tcp] entry, got %v", bindings)
	}
	first, _ := entry[0].(map[string]any)
	if first["HostIp"] != "127.0.0.1" {
		t.Errorf("HostIp = %v, want 127.0.0.1", first["HostIp"])
	}
	if first["HostPort"] != "20123" {
		t.Errorf("HostPort = %v, want \"20123\"", first["HostPort"])
	}
	exposed, _ := captured["ExposedPorts"].(map[string]any)
	if _, ok := exposed["20123/tcp"]; !ok {
		t.Errorf("expected ExposedPorts to declare 20123/tcp, got %v", exposed)
	}
}

// TestDockerRuntime_Start_BridgeUsesIsolatedICCNetwork verifies that in bridge
// mode Start attaches the app container to a dedicated user-defined network
// created with inter-container communication (ICC) disabled, so a compromised
// app cannot reach a sibling app's container directly and bypass the proxy's
// access control. Host-published loopback ports are unaffected.
func TestDockerRuntime_Start_BridgeUsesIsolatedICCNetwork(t *testing.T) {
	var createdNetwork map[string]any
	var captured map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/networks/create", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&createdNetwork)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "net-1"})
	})
	mux.HandleFunc("/networks/", func(w http.ResponseWriter, _ *http.Request) {
		// GET /networks/<name>: report not-present so Start creates it.
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/containers/create", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&captured)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "cont-iso"})
	})
	mux.HandleFunc("/containers/cont-iso/start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	rt := newDockerRuntimeWithServerAndMode(t, mux, "bridge")
	if _, err := rt.Start(context.Background(), StartParams{
		Slug: "iso", Dir: t.TempDir(), Command: []string{"true"}, Port: 20500,
	}, &bytes.Buffer{}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	opts, _ := createdNetwork["Options"].(map[string]any)
	if opts["com.docker.network.bridge.enable_icc"] != "false" {
		t.Errorf("app network must disable inter-container communication, got Options=%v", opts)
	}
	host, _ := captured["HostConfig"].(map[string]any)
	if got := host["NetworkMode"]; got != appNetworkName {
		t.Errorf("HostConfig.NetworkMode = %v, want the isolated network %q", got, appNetworkName)
	}
}

// TestDockerRuntime_Start_HostModeOmitsPortBindings verifies that host-network
// mode does NOT publish ports — the container is already on the host network
// stack, so adding PortBindings would be redundant and confusing in `docker ps`.
func TestDockerRuntime_Start_HostModeOmitsPortBindings(t *testing.T) {
	var captured map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/create", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"Id": "cont-host"})
	})
	mux.HandleFunc("/containers/cont-host/start", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	rt := newDockerRuntimeWithServerAndMode(t, mux, "host")
	if _, err := rt.Start(context.Background(), StartParams{
		Slug:    "hm",
		Dir:     t.TempDir(),
		Command: []string{"true"},
		Port:    20999,
	}, &bytes.Buffer{}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	host, _ := captured["HostConfig"].(map[string]any)
	if got := host["NetworkMode"]; got != "host" {
		t.Errorf("HostConfig.NetworkMode = %v, want host", got)
	}
	if _, ok := host["PortBindings"]; ok {
		t.Errorf("HostConfig.PortBindings must be absent in host mode, got %v", host["PortBindings"])
	}
	if _, ok := captured["ExposedPorts"]; ok {
		t.Errorf("ExposedPorts must be absent in host mode, got %v", captured["ExposedPorts"])
	}
}

func TestDockerRuntimeImageForCommand(t *testing.T) {
	rt := &DockerRuntime{pythonImage: "uv:latest", rImage: "r-base:latest"}

	tests := []struct {
		cmd  []string
		want string
	}{
		{[]string{"uv", "run", "app.py"}, "uv:latest"},
		{[]string{"Rscript", "app.R"}, "r-base:latest"},
		{[]string{"/usr/bin/Rscript", "app.R"}, "r-base:latest"},
		{[]string{}, "uv:latest"}, // empty → python default
	}

	for _, tc := range tests {
		got := rt.imageForCommand(tc.cmd)
		if got != tc.want {
			t.Errorf("imageForCommand(%v) = %q, want %q", tc.cmd, got, tc.want)
		}
	}
}

func TestDockerRuntime_RunOnce_ExitsCleanly(t *testing.T) {
	rt := dockerRuntimeWithImage(t, "alpine:3")
	var buf bytes.Buffer
	p := StartParams{
		Slug: "x", Dir: t.TempDir(),
		Command: []string{"sh", "-c", "echo hello; exit 5"},
	}
	info, err := rt.RunOnce(context.Background(), p, &buf)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if info.Code != 5 {
		t.Fatalf("expected exit 5, got %d", info.Code)
	}
	if !strings.Contains(buf.String(), "hello") {
		t.Fatalf("missing final container output: %q", buf.String())
	}
}

func TestHostPublishPort_FallsBackToBindPort(t *testing.T) {
	if got := hostPublishPort(StartParams{Port: 8080}); got != 8080 {
		t.Errorf("hostPublishPort with no HostPublishPort = %d, want 8080", got)
	}
	if got := hostPublishPort(StartParams{Port: 8080, HostPublishPort: 49213}); got != 49213 {
		t.Errorf("hostPublishPort with HostPublishPort = %d, want 49213", got)
	}
}

func TestDockerRuntime_PublishedHostPort(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/c-1/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"NetworkSettings": map[string]any{
				"Ports": map[string]any{
					"8080/tcp": []map[string]string{{"HostIp": "127.0.0.1", "HostPort": "49001"}},
				},
			},
		})
	})
	rt := newDockerRuntimeWithServer(t, mux)
	port, err := rt.PublishedHostPort("c-1")
	if err != nil {
		t.Fatalf("PublishedHostPort: %v", err)
	}
	if port != 49001 {
		t.Errorf("port = %d, want 49001", port)
	}
}

func TestDockerRuntime_PublishedHostPort_NonePublished(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/c-2/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"NetworkSettings": map[string]any{"Ports": map[string]any{}},
		})
	})
	rt := newDockerRuntimeWithServer(t, mux)
	port, err := rt.PublishedHostPort("c-2")
	if err != nil {
		t.Fatalf("PublishedHostPort: %v", err)
	}
	if port != 0 {
		t.Errorf("port = %d, want 0", port)
	}
}

func TestDockerRuntime_RunOnce_SharedMountIsReadOnly(t *testing.T) {
	rt := dockerRuntimeWithImage(t, "alpine:3")
	sourceData := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceData, "marker"), []byte("ok"), 0o644); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	var buf bytes.Buffer
	p := StartParams{
		Slug: "consumer", Dir: t.TempDir(),
		Command:      []string{"sh", "-c", "echo hi > /app/data/shared/fetch/should-fail"},
		SharedMounts: []SharedMount{{SourceSlug: "fetch", HostPath: sourceData}},
	}
	info, err := rt.RunOnce(context.Background(), p, &buf)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if info.Code == 0 {
		t.Fatalf("expected nonzero exit (write to RO mount), got 0; output=%q", buf.String())
	}
}

// A fast job can exit before wait or log collection arrives. Docker must retain it
// until both the exit result and final output have reached the caller.
func TestDockerRuntimeRunOnce_RetainsFastExitUntilCollected(t *testing.T) {
	for _, code := range []int{0, 5} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var autoRemove, removed atomic.Bool
			waited := make(chan struct{})
			mux := http.NewServeMux()
			mux.HandleFunc("/containers/create", func(w http.ResponseWriter, r *http.Request) {
				var cfg struct{ HostConfig struct{ AutoRemove bool } }
				if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
					t.Error(err)
				}
				autoRemove.Store(cfg.HostConfig.AutoRemove)
				w.WriteHeader(http.StatusCreated)
				io.WriteString(w, `{"Id":"fast"}`)
			})
			mux.HandleFunc("/containers/fast/start", func(w http.ResponseWriter, r *http.Request) {
				removed.Store(autoRemove.Load()) // exits immediately at start
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("/containers/fast/wait", func(w http.ResponseWriter, r *http.Request) {
				defer close(waited)
				if removed.Load() {
					http.NotFound(w, r)
					return
				}
				json.NewEncoder(w).Encode(map[string]int{"StatusCode": code})
			})
			mux.HandleFunc("/containers/fast/attach", func(w http.ResponseWriter, r *http.Request) {
				t.Error("attach cannot reliably replay an already-exited job")
			})
			mux.HandleFunc("/containers/fast/logs", func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Query().Get("follow") != "1" {
					t.Errorf("expected following GET logs, got %s %s", r.Method, r.URL)
				}
				<-waited // delay the final log until the wait request has completed
				if removed.Load() {
					http.NotFound(w, r)
					return
				}
				w.Write([]byte{1, 0, 0, 0, 0, 0, 0, 6})
				io.WriteString(w, "hello\n")
			})
			mux.HandleFunc("/containers/fast", func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete {
					t.Errorf("unexpected method %s", r.Method)
				}
				removed.Store(true)
				w.WriteHeader(http.StatusNoContent)
			})
			rt := newDockerRuntimeWithServer(t, mux)
			var output bytes.Buffer
			info, err := rt.RunOnce(context.Background(), StartParams{Slug: "fast", Dir: t.TempDir(), Command: []string{"sh", "-c", "echo hello"}}, &output)
			if err != nil {
				t.Fatal(err)
			}
			if info.Code != code || output.String() != "hello\n" {
				t.Fatalf("exit=%d output=%q", info.Code, output.String())
			}
			if !removed.Load() {
				t.Fatal("one-shot container was not cleaned up")
			}
		})
	}
}
