package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/worker"
	workerapi "github.com/rvben/shinyhub/internal/worker/api"
)

// oneWorker is the dialer of a hub whose every worker answers at base.
type oneWorker struct{ base string }

func (d oneWorker) DialWorker(db.Worker) (*http.Client, string, error) {
	return http.DefaultClient, d.base, nil
}
func (d oneWorker) Transport(db.Worker) (http.RoundTripper, error) {
	return http.DefaultTransport, nil
}

func seedBundle(t *testing.T, h *WorkerAPI, slug, digest, content string) {
	t.Helper()
	owner, err := h.store.GetUserByUsername("bundle-owner")
	if err != nil {
		if err := h.store.CreateUser(db.CreateUserParams{Username: "bundle-owner", PasswordHash: "h", Role: "developer"}); err != nil {
			t.Fatal(err)
		}
		if owner, err = h.store.GetUserByUsername("bundle-owner"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: owner.ID, Access: "private"}); err != nil {
		t.Fatal(err)
	}
	app, err := h.store.GetAppBySlug(slug)
	if err != nil {
		t.Fatal(err)
	}
	dep, err := h.store.BeginDeployment(app.ID, "v1", "/bundles")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetDeploymentDigest(dep.ID, digest); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(h.appsDir, slug, "bundles")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "v1.zip"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A worker downloads the bundles it was told to run and no others, whichever
// hub instance it asks.
func TestWorkerFetchesOnlyBundlesItWasToldToRun(t *testing.T) {
	h := newWorkerTestHandler(t, nil)
	h.appsDir = t.TempDir()
	otherReg, err := worker.NewRegistry(h.store)
	if err != nil {
		t.Fatal(err)
	}
	other := NewStandaloneWorkerAPI(h.store, otherReg, h.ca, h.appsDir, h.remoteTiers)
	const started, ran, secret = "sha256:started", "sha256:ran", "sha256:secret"
	seedBundle(t, h, "started", started, "STARTED")
	seedBundle(t, h, "ran", ran, "RAN")
	seedBundle(t, h, "secret", secret, "SECRET")

	enroll := func(tier, addr string) string {
		t.Helper()
		node, err := h.registry.Register(worker.RegisterParams{Tier: tier, AdvertiseAddr: addr})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.registry.Heartbeat(node.NodeID, "f", node.Incarnation); err != nil {
			t.Fatal(err)
		}
		return node.NodeID
	}
	node, stranger := enroll("remote", "192.0.2.1:9443"), enroll("elsewhere", "192.0.2.2:9443")
	fetch := func(from *WorkerAPI, node, digest string) (int, string) {
		req := withURLParam(signedCertReq(t, from, node, http.MethodGet, "/internal/bundles/"+digest), "digest", digest)
		rec := httptest.NewRecorder()
		from.HandleBundleFetch(rec, req)
		return rec.Code, rec.Body.String()
	}

	for _, digest := range []string{started, ran, secret} {
		if code, _ := fetch(h, node, digest); code != http.StatusNotFound {
			t.Errorf("fetch of %s before any start = %d, want 404", digest, code)
		}
	}

	// The worker downloads the bundle while the hub waits for its answer.
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req workerapi.ReplicaStartRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		want := map[string]string{started: "STARTED", ran: "RAN"}[req.ContentDigest]
		for name, instance := range map[string]*WorkerAPI{"this": h, "other": other} {
			if code, body := fetch(instance, node, req.ContentDigest); code != http.StatusOK || body != want {
				t.Errorf("%s: fetch from %s instance while starting = %d %q, want 200 %q", r.URL.Path, name, code, body, want)
			}
		}
		var result any = workerapi.ExitResult{}
		if r.URL.Path == "/v1/replicas" {
			result = workerapi.ReplicaResult{NodeID: node, ContainerID: "c1", URL: "https://192.0.2.1:9443/v1/data/token"}
		}
		data, _ := json.Marshal(result)
		_ = json.NewEncoder(w).Encode(workerapi.Frame{Kind: workerapi.FrameResult, Data: data})
	}))
	defer agent.Close()
	rt := worker.NewRemoteRuntime(h.registry, "remote", oneWorker{agent.URL}, h.store)
	if _, err := rt.Start(context.Background(), process.StartParams{Slug: "started", ContentDigest: started}, io.Discard); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := rt.RunOnce(context.Background(), process.StartParams{Slug: "ran", ContentDigest: ran}, io.Discard); err != nil {
		t.Fatalf("run once: %v", err)
	}

	if code, body := fetch(h, node, secret); code != http.StatusNotFound {
		t.Errorf("fetch of a bundle that never ran on the worker = %d %q, want 404", code, body)
	}
	for _, digest := range []string{started, ran} {
		if code, body := fetch(h, stranger, digest); code != http.StatusNotFound {
			t.Errorf("fetch of %s by another worker = %d %q, want 404", digest, code, body)
		}
	}
	if _, err := h.store.DB().Exec(`UPDATE worker_bundle_grants SET expires_at = '2020-01-01 00:00:00'`); err != nil {
		t.Fatal(err)
	}
	if code, body := fetch(h, node, started); code != http.StatusNotFound {
		t.Errorf("fetch long after the start = %d %q, want 404", code, body)
	}
}
