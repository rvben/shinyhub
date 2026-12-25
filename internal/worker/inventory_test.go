package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/worker/api"
)

// TestRemoteRuntime_Inventory_QueriesWorkersConcurrently verifies inventory
// fans out across a tier's workers in parallel rather than serially, so one
// slow worker does not add its latency to every other worker's. Each handler
// holds a short overlap window and records the max simultaneous in-flight
// requests; serial querying can never exceed 1.
func TestRemoteRuntime_Inventory_QueriesWorkersConcurrently(t *testing.T) {
	var mu sync.Mutex
	concurrent, maxConcurrent := 0, 0
	handler := func(container string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			concurrent++
			if concurrent > maxConcurrent {
				maxConcurrent = concurrent
			}
			mu.Unlock()
			time.Sleep(150 * time.Millisecond) // overlap window
			mu.Lock()
			concurrent--
			mu.Unlock()
			_ = json.NewEncoder(w).Encode([]api.InventoryItem{{ContainerID: container, Running: true, URL: "https://x/v1/data/" + container}})
		}
	}
	sa := httptest.NewServer(handler("ca"))
	defer sa.Close()
	sb := httptest.NewServer(handler("beta"))
	defer sb.Close()

	lookup := newStubLookup(
		db.Worker{NodeID: "node-a", Tier: "remote", AdvertiseAddr: "a:8443", Status: "up"},
		db.Worker{NodeID: "node-b", Tier: "remote", AdvertiseAddr: "b:8443", Status: "up"},
	)
	dialer := &perWorkerInventoryDialer{client: sa.Client(), bases: map[string]string{"node-a": sa.URL, "node-b": sb.URL}}
	rr := newRemoteRuntime(lookup, "remote", dialer)

	items, err := rr.Inventory(context.Background())
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("want items from both workers, got %d: %+v", len(items), items)
	}
	mu.Lock()
	mc := maxConcurrent
	mu.Unlock()
	if mc < 2 {
		t.Errorf("workers must be queried concurrently; max simultaneous in-flight = %d, want 2", mc)
	}
}

// TestRemoteRuntime_Inventory_SlowWorkerHonorsContextDeadline guards that a
// worker which never responds is bounded by the caller's context deadline (not
// the multi-minute HTTP header timeout) and does not suppress a healthy
// worker's items. The recovery path relies on this: it now calls Inventory with
// a bounded context so one hung off-host worker cannot stall fleet recovery.
func TestRemoteRuntime_Inventory_SlowWorkerHonorsContextDeadline(t *testing.T) {
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]api.InventoryItem{{ContainerID: "cfast", Running: true, URL: "https://x/v1/data/cfast"}})
	}))
	defer fast.Close()
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // block until the request's context is cancelled
	}))
	defer slow.Close()

	lookup := newStubLookup(
		db.Worker{NodeID: "fast", Tier: "remote", AdvertiseAddr: "f:8443", Status: "up"},
		db.Worker{NodeID: "slow", Tier: "remote", AdvertiseAddr: "s:8443", Status: "up"},
	)
	dialer := &perWorkerInventoryDialer{client: fast.Client(), bases: map[string]string{"fast": fast.URL, "slow": slow.URL}}
	rr := newRemoteRuntime(lookup, "remote", dialer)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	items, err := rr.Inventory(ctx)
	elapsed := time.Since(start)

	if len(items) != 1 || items[0].ContainerID != "cfast" {
		t.Fatalf("healthy worker's item must survive a hung peer, got %+v", items)
	}
	var partial *process.PartialInventoryError
	if !errors.As(err, &partial) {
		t.Fatalf("want PartialInventoryError naming the hung worker, got %v", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("Inventory blocked %v on the hung worker; must be bounded by the context deadline", elapsed)
	}
}

// fakeLister is a fakeRuntime that also lists containers and resolves published
// ports, standing in for the worker DockerRuntime during inventory and rebuild tests.
type fakeLister struct {
	fakeRuntime
	containers []process.ContainerInfo
	hostPorts  map[string]int
}

func (f *fakeLister) ListByLabel(string) ([]process.ContainerInfo, error) { return f.containers, nil }
func (f *fakeLister) PublishedHostPort(id string) (int, error)            { return f.hostPorts[id], nil }

func TestReplicaServer_Inventory_ReturnsLabelsAndTunnelURL(t *testing.T) {
	dir := t.TempDir()
	rt := &fakeLister{containers: []process.ContainerInfo{
		{ID: "c-1", Labels: map[string]string{
			"shinyhub.slug": "app", "shinyhub.replica_index": "0",
			"shinyhub.deployment_id": "7",
		}},
	}}
	srv := NewReplicaServer(ReplicaServerConfig{
		Runtime: rt, DataDir: dir, NodeID: "node-a", Advertise: "w:8443",
		AllocatePort: func() int { return 49001 },
	})
	srv.mu.Lock()
	record := &replicaRecord{token: "tok", containerID: "c-1", hostPort: 49001}
	srv.byContainer["c-1"] = record
	srv.byToken["tok"] = record
	srv.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/v1/inventory", nil)
	rec := httptest.NewRecorder()
	srv.handleInventory(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var items []api.InventoryItem
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if items[0].ContainerID != "c-1" || items[0].Labels["shinyhub.deployment_id"] != "7" {
		t.Errorf("item = %+v", items[0])
	}
	if items[0].URL != "https://w:8443/v1/data/tok" {
		t.Errorf("URL = %q, want tunnel URL", items[0].URL)
	}
}

func TestRemoteRuntime_Inventory_ReconcilesAgainstAgent(t *testing.T) {
	dir := t.TempDir()
	rt := &fakeLister{containers: []process.ContainerInfo{
		{ID: "c-1", Labels: map[string]string{"shinyhub.slug": "app", "shinyhub.replica_index": "0"}},
	}}
	srv := NewReplicaServer(ReplicaServerConfig{
		Runtime: rt, DataDir: dir, NodeID: "node-a", Advertise: "w:8443",
		AllocatePort: func() int { return 49001 },
	})
	srv.mu.Lock()
	record := &replicaRecord{token: "tok", containerID: "c-1", hostPort: 49001}
	srv.byContainer["c-1"] = record
	srv.byToken["tok"] = record
	srv.mu.Unlock()

	router := chi.NewRouter()
	srv.Routes(router)
	ts := httptest.NewServer(router)
	defer ts.Close()

	lookup := newStubLookup(db.Worker{NodeID: "node-a", Tier: "remote", AdvertiseAddr: "w:8443", Status: "up"})
	rr := newRemoteRuntime(lookup, "remote", &stubDialer{client: ts.Client(), base: ts.URL})

	items, err := rr.Inventory(context.Background())
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	if len(items) != 1 || items[0].ContainerID != "c-1" {
		t.Fatalf("items = %+v", items)
	}
	// Capability is satisfied.
	var _ process.ReplicaInventory = rr
}

// perWorkerInventoryDialer routes each worker to its own inventory base URL,
// returning a single item naming the worker so the aggregation can be checked.
type perWorkerInventoryDialer struct {
	client *http.Client
	bases  map[string]string // nodeID -> base URL
}

func (d *perWorkerInventoryDialer) DialWorker(w db.Worker) (*http.Client, string, error) {
	return d.client, d.bases[w.NodeID], nil
}
func (d *perWorkerInventoryDialer) Transport(db.Worker) (http.RoundTripper, error) {
	return d.client.Transport, nil
}

// TestRemoteRuntime_InventoryAggregatesAllUpWorkers asserts that inventory spans
// every up worker on the tier, not just the routing worker: once distinct-address
// workers coexist, a replica can live on any of them, so recovery must see them
// all or it would miss (and leak) replicas on the non-routing workers.
func TestRemoteRuntime_InventoryAggregatesAllUpWorkers(t *testing.T) {
	mk := func(container string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode([]api.InventoryItem{
				{ContainerID: container, Running: true, URL: "https://x/v1/data/" + container},
			})
		}))
	}
	sa := mk("ca")
	defer sa.Close()
	sb := mk("beta")
	defer sb.Close()

	lookup := newStubLookup(
		db.Worker{NodeID: "node-a", Tier: "remote", AdvertiseAddr: "a:8443", Status: "up"},
		db.Worker{NodeID: "node-b", Tier: "remote", AdvertiseAddr: "b:8443", Status: "up"},
	)
	dialer := &perWorkerInventoryDialer{
		client: sa.Client(),
		bases:  map[string]string{"node-a": sa.URL, "node-b": sb.URL},
	}
	rr := newRemoteRuntime(lookup, "remote", dialer)

	items, err := rr.Inventory(context.Background())
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	got := map[string]bool{}
	for _, it := range items {
		got[it.ContainerID] = true
	}
	if !got["ca"] || !got["beta"] {
		t.Fatalf("inventory = %+v, want items from both workers (ca, beta)", items)
	}
}

// failingWorkerDialer serves one worker over the given client/base and fails the
// dial for any other worker, modelling a tier where one worker is reachable and
// another is not.
type failingWorkerDialer struct {
	okNode string
	client *http.Client
	base   string
}

func (d *failingWorkerDialer) DialWorker(w db.Worker) (*http.Client, string, error) {
	if w.NodeID != d.okNode {
		return nil, "", fmt.Errorf("dial %s: unreachable", w.NodeID)
	}
	return d.client, d.base, nil
}
func (d *failingWorkerDialer) Transport(db.Worker) (http.RoundTripper, error) {
	return d.client.Transport, nil
}

// TestRemoteRuntime_InventoryPartialFailureReportsUnreachable asserts that when
// one worker on the tier is reachable and another is not, Inventory returns the
// reachable worker's items (each stamped with its owning worker) alongside a
// *process.PartialInventoryError naming the unreachable worker, so recovery can
// tell a genuinely-missing replica from one whose owner could not be queried.
func TestRemoteRuntime_InventoryPartialFailureReportsUnreachable(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]api.InventoryItem{
			{ContainerID: "ca", Running: true, URL: "https://x/v1/data/ca"},
		})
	}))
	defer ts.Close()

	lookup := newStubLookup(
		db.Worker{NodeID: "node-a", Tier: "remote", AdvertiseAddr: "a:8443", Status: "up"},
		db.Worker{NodeID: "node-b", Tier: "remote", AdvertiseAddr: "b:8443", Status: "up"},
	)
	dialer := &failingWorkerDialer{okNode: "node-a", client: ts.Client(), base: ts.URL}
	rr := newRemoteRuntime(lookup, "remote", dialer)

	items, err := rr.Inventory(context.Background())

	var partial *process.PartialInventoryError
	if !errors.As(err, &partial) {
		t.Fatalf("err = %v, want *process.PartialInventoryError", err)
	}
	if len(partial.Workers) != 1 || partial.Workers[0] != "node-b" {
		t.Fatalf("unreachable workers = %v, want [node-b]", partial.Workers)
	}
	if len(items) != 1 || items[0].ContainerID != "ca" {
		t.Fatalf("items = %+v, want only node-a's container", items)
	}
	if items[0].WorkerID != "node-a" {
		t.Fatalf("item WorkerID = %q, want node-a (owning worker stamped)", items[0].WorkerID)
	}
}

func TestRemoteRuntime_InventoryContainerStates(t *testing.T) {
	rt := &fakeLister{}
	for _, state := range []string{"running", "exited", "dead", "restarting", "paused"} {
		rt.containers = append(rt.containers, process.ContainerInfo{
			ID: state, State: state, Labels: map[string]string{process.LabelSlug: "app", process.LabelReplicaIndex: "1"},
		})
	}
	srv := NewReplicaServer(ReplicaServerConfig{Runtime: rt, DataDir: t.TempDir(), NodeID: "node-a", Advertise: "worker:8443"})
	if err := srv.RebuildFromContainers(); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	srv.Routes(router)
	ts := httptest.NewServer(router)
	defer ts.Close()
	lookup := newStubLookup(db.Worker{NodeID: "node-a", Tier: "remote", AdvertiseAddr: "worker:8443", Status: "up"})
	rr := newRemoteRuntime(lookup, "remote", &stubDialer{client: ts.Client(), base: ts.URL})
	items, err := rr.InventoryForWorker(t.Context(), "node-a")
	if err != nil || len(items) != len(rt.containers) {
		t.Fatalf("items=%d err=%v", len(items), err)
	}
	for _, it := range items {
		active := it.ContainerID != "exited" && it.ContainerID != "dead"
		if it.Running != active || (it.URL != "") != (it.ContainerID == "running") {
			t.Errorf("%s: running=%v routable=%v", it.ContainerID, it.Running, it.URL != "")
		}
		if _, ok := srv.lookupContainer(it.ContainerID); ok && !active {
			t.Errorf("re-adopted %s container", it.ContainerID)
		}
	}
}

func TestReplicaServer_WaitReleasesOnlyConfirmedExits(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, test := range []struct {
			name string
			err  error
			keep bool
		}{
			{"exit", &process.ProcessExitError{Code: 0}, false},
			{"unconfirmed", errors.New("runtime unavailable"), true},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", test.name, stream), func(t *testing.T) {
				rt := &slowExitRuntime{fakeRuntime: &fakeRuntime{}, waitErr: test.err}
				srv := NewReplicaServer(ReplicaServerConfig{Runtime: rt, DataDir: t.TempDir()})
				record := &replicaRecord{token: "tok", containerID: "c-1"}
				srv.byContainer["c-1"] = record
				srv.byToken["tok"] = record
				req := httptest.NewRequest(http.MethodPost, "/v1/replicas/c-1/wait", nil)
				if stream {
					req.Header.Set("Accept", waitStreamContentType)
				}
				srv.handleWait(httptest.NewRecorder(), withURLParam(req, "container", "c-1"))
				if (srv.byContainer["c-1"] != nil) != test.keep || (srv.byToken["tok"] != nil) != test.keep {
					t.Error("worker tracking does not match exit proof")
				}
			})
		}
	}
}

func TestRemoteRuntime_InventoryRequiresProofOfAbsence(t *testing.T) {
	for _, body := range []string{"[]", "null", "[] []", "[{}]", `[{"container_id":"c-1"}]`} {
		t.Run(body, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer ts.Close()
			lookup := newStubLookup(db.Worker{NodeID: "node-a", Tier: "remote", Status: "up"})
			rr := newRemoteRuntime(lookup, "remote", &stubDialer{client: ts.Client(), base: ts.URL})
			items, err := rr.InventoryForWorker(t.Context(), "node-a")
			if (err == nil) != (body == "[]") || len(items) != 0 {
				t.Fatalf("inventory %q: items=%v err=%v", body, items, err)
			}
		})
	}
}

func TestReplicaServer_InventoryUnavailable(t *testing.T) {
	srv := NewReplicaServer(ReplicaServerConfig{Runtime: &fakeRuntime{}, DataDir: t.TempDir()})
	rec := httptest.NewRecorder()
	srv.handleInventory(rec, httptest.NewRequest(http.MethodGet, "/v1/inventory", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("inventory without enumeration: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// The hub proxies app traffic, with the visitor's identity headers, to the URL
// it holds for a replica. That URL and the replica's owner come from the
// worker's registration; the worker's answer only names a replica on it.
func TestRemoteRuntime_WorkerCannotNameAnotherHost(t *testing.T) {
	const container = "c-1"
	registered := db.Worker{NodeID: "node-a", Tier: "remote", AdvertiseAddr: "a.example:8443", Status: "up"}
	for _, tc := range []struct {
		name, containerID, url, want string
		wantErr                      bool
	}{
		{"own address", container, "https://a.example:8443/v1/data/tok", "https://a.example:8443/v1/data/tok", false},
		{"other host", container, "https://other.example/v1/data/tok", "https://a.example:8443/v1/data/tok", false},
		{"other scheme and user", container, "http://u:p@other.example/v1/data/tok?x=1#y", "https://a.example:8443/v1/data/tok", false},
		{"control API path", container, "https://a.example:8443/v1/inventory", "", true},
		{"escaping path", container, "https://a.example:8443/v1/data/../inventory", "", true},
		{"encoded escape", container, "https://a.example:8443/v1/data/%2e%2e", "", true},
		{"no token", container, "https://a.example:8443/v1/data/", "", true},
		{"container id with a path", "c-1/../../inventory", "https://a.example:8443/v1/data/tok", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/inventory" {
					_ = json.NewEncoder(w).Encode([]api.InventoryItem{{ContainerID: tc.containerID, Running: true, URL: tc.url}})
					return
				}
				data, _ := json.Marshal(api.ReplicaResult{NodeID: "node-b", ContainerID: tc.containerID, URL: tc.url})
				_ = json.NewEncoder(w).Encode(api.Frame{Kind: api.FrameResult, Data: data})
			}))
			defer ts.Close()
			rr := newRemoteRuntime(newStubLookup(registered), "remote", &stubDialer{client: ts.Client(), base: ts.URL})

			ep, err := rr.Start(t.Context(), process.StartParams{Slug: "app", Command: []string{"x"}}, io.Discard)
			if (err != nil) != tc.wantErr || ep.URL != tc.want {
				t.Errorf("start = %q, %v; want %q, error %v", ep.URL, err, tc.want, tc.wantErr)
			}
			if err == nil && (ep.WorkerID != "node-a" || ep.Handle.ContainerID != "node-a/"+container) {
				t.Errorf("replica owned by %q with handle %q, want the dialled worker", ep.WorkerID, ep.Handle.ContainerID)
			}
			items, err := rr.InventoryForWorker(t.Context(), "node-a")
			if (err != nil) != tc.wantErr || (err == nil && items[0].URL != tc.want) {
				t.Errorf("inventory = %+v, %v; want %q, error %v", items, err, tc.want, tc.wantErr)
			}
		})
	}
}
