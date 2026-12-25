package cli

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/rvben/shinyhub/internal/bundle"
)

// fakeApp is the server's view of one app.
type fakeApp struct {
	ID            int64   `json:"id"`
	Slug          string  `json:"slug"`
	Name          string  `json:"name"`
	Access        string  `json:"access"`
	ContentDigest string  `json:"content_digest"`
	ManagedBy     *string `json:"managed_by"`
	Replicas      int     `json:"replicas"`
	status        string
	// settings holds every other stored PATCH key under its GET /api/apps
	// field name, so a read after a PATCH reflects it as the real server does.
	settings map[string]any
}

// view renders the app as GET /api/apps and GET /api/apps/{slug} report it.
func (a *fakeApp) view() map[string]any {
	m := map[string]any{}
	for k, v := range a.settings {
		m[k] = v
	}
	m["id"] = a.ID
	m["slug"] = a.Slug
	m["name"] = a.Name
	m["access"] = a.Access
	m["content_digest"] = a.ContentDigest
	m["managed_by"] = a.ManagedBy
	m["replicas"] = a.Replicas
	m["status"] = a.status
	return m
}

// store applies PATCH body keys the way the server persists them: the
// autoscale object lands in its four columns and a null clears a key.
func (a *fakeApp) store(body map[string]any) {
	if a.settings == nil {
		a.settings = map[string]any{}
	}
	for k, v := range body {
		switch k {
		case "managed_by":
			if v == nil {
				a.ManagedBy = nil
			} else {
				s := v.(string)
				a.ManagedBy = &s
			}
		case "replicas":
			a.Replicas = int(v.(float64))
		case "name":
			a.Name, _ = v.(string)
		case "autoscale":
			as, _ := v.(map[string]any)
			a.settings["autoscale_enabled"] = as["enabled"]
			a.settings["autoscale_min_replicas"] = as["min_replicas"]
			a.settings["autoscale_max_replicas"] = as["max_replicas"]
			a.settings["autoscale_target"] = as["target"]
		default:
			if v == nil {
				delete(a.settings, k)
			} else {
				a.settings[k] = v
			}
		}
	}
}

// fleetFakeServer is a minimal but contract-accurate ShinyHub server: it
// enforces the X-Shinyhub-If-* preconditions exactly as the real server does
// (empty If-Content-Digest = no assertion; If-Managed-By header present even
// empty activates the check, empty value asserts unmanaged).
type fleetFakeServer struct {
	mu         sync.Mutex
	apps       map[string]*fakeApp
	lastID     int64
	preconds   bool
	nextDigest string // digest a deploy will promote to
	deploys    int
	url        string
	// deployWrites models the bundle's own shinyhub.toml [app] values: every
	// deploy stores them, as the real deploy handler does, before answering.
	deployWrites map[string]any
	// deployPreflight advertises the deploy_preflight capability; every
	// POST .../deploy-preflight then answers preflightReply verbatim and is
	// recorded in preflights (slug -> request body) in arrival order.
	deployPreflight bool
	preflightReply  string
	preflights      []fakePreflight
}

type fakePreflight struct {
	slug string
	body []byte
}

func newFleetFake(preconds bool) *fleetFakeServer {
	return &fleetFakeServer{apps: map[string]*fakeApp{}, preconds: preconds, nextDigest: "sha256:DEPLOYED"}
}

func (s *fleetFakeServer) httptest(t *testing.T) *cliConfig {
	srv := httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return &cliConfig{Host: srv.URL, Token: "shk_test"}
}

func (s *fleetFakeServer) precondFail(r *http.Request, a *fakeApp) bool {
	if want := r.Header.Get("X-Shinyhub-If-App-Id"); want != "" && (a == nil || strconv.FormatInt(a.ID, 10) != want) {
		return true
	}
	if !s.preconds {
		return false
	}
	if d := r.Header.Get("X-Shinyhub-If-Content-Digest"); d != "" {
		if a == nil || a.ContentDigest != d {
			return true
		}
	}
	if v, ok := r.Header["X-Shinyhub-If-Managed-By"]; ok {
		want := ""
		if len(v) > 0 {
			want = v[0]
		}
		cur := ""
		if a != nil && a.ManagedBy != nil {
			cur = *a.ManagedBy
		}
		if want != cur {
			return true
		}
	}
	return false
}

func (s *fleetFakeServer) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case r.URL.Path == "/api/server-info":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"capabilities": map[string]bool{
				"fleet_preconditions": s.preconds, "content_digest": true, "deploy_preflight": s.deployPreflight,
			},
		})

	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/deploy-preflight"):
		slug := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/apps/"), "/deploy-preflight")
		raw, _ := io.ReadAll(r.Body)
		s.preflights = append(s.preflights, fakePreflight{slug: slug, body: raw})
		w.WriteHeader(200)
		_, _ = w.Write([]byte(s.preflightReply))

	case r.Method == "GET" && r.URL.Path == "/api/apps":
		list := make([]map[string]any, 0, len(s.apps))
		for _, a := range s.apps {
			list = append(list, a.view())
		}
		_ = json.NewEncoder(w).Encode(list)

	case r.Method == "POST" && r.URL.Path == "/api/apps":
		var body struct{ Slug, Name, Access string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, ok := s.apps[body.Slug]; ok {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"slug already taken"}`))
			return
		}
		s.lastID++
		created := &fakeApp{ID: s.lastID, Slug: body.Slug, Name: body.Name, Access: body.Access, status: "running"}
		s.apps[body.Slug] = created
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(created.view())

	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/apps/"):
		slug := strings.TrimPrefix(r.URL.Path, "/api/apps/")
		a, ok := s.apps[slug]
		if !ok {
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"app": a.view()})

	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/deploy"):
		s.deploys++
		slug := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/apps/"), "/deploy")
		a := s.apps[slug]
		if s.precondFail(r, a) {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"precondition failed (re-run plan)"}`))
			return
		}
		if a == nil {
			a = &fakeApp{Slug: slug, status: "running"}
			s.apps[slug] = a
		}
		// Compute the real content digest from the uploaded bundle so that a
		// subsequent apply can detect unchanged source correctly.
		digest := s.nextDigest
		if raw, err := io.ReadAll(r.Body); err == nil {
			mr, merr := http.NewRequest(r.Method, r.URL.String(), bytes.NewReader(raw))
			if merr == nil {
				mr.Header = r.Header
				if mf, _, perr := mr.FormFile("bundle"); perr == nil {
					if data, rerr := io.ReadAll(mf); rerr == nil {
						if zr, zerr := zip.NewReader(bytes.NewReader(data), int64(len(data))); zerr == nil {
							if d, derr := bundle.DigestZipReader(zr); derr == nil {
								digest = d
							}
						}
					}
					mf.Close()
				}
			}
		}
		a.ContentDigest = digest
		a.status = "running"
		if len(s.deployWrites) > 0 {
			a.store(s.deployWrites)
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"status":"ok"}`))

	case r.Method == "PATCH" && strings.HasSuffix(r.URL.Path, "/access"):
		slug := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/apps/"), "/access")
		a := s.apps[slug]
		if s.precondFail(r, a) {
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"error":"precondition failed (re-run plan)"}`))
			return
		}
		var b struct{ Access string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		a.Access = b.Access
		w.WriteHeader(200)

	case r.Method == "PATCH" && strings.HasPrefix(r.URL.Path, "/api/apps/"):
		slug := strings.TrimPrefix(r.URL.Path, "/api/apps/")
		a := s.apps[slug]
		if s.precondFail(r, a) {
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"error":"precondition failed (re-run plan)"}`))
			return
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		a.store(b)
		w.WriteHeader(200)

	case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/api/apps/"):
		slug := strings.TrimPrefix(r.URL.Path, "/api/apps/")
		a := s.apps[slug]
		if s.precondFail(r, a) {
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"error":"precondition failed (re-run plan)"}`))
			return
		}
		delete(s.apps, slug)
		w.WriteHeader(200)

	default:
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{}`))
	}
}

func strp(s string) *string { return &s }

// answerCreate answers POST /api/apps as the server does for a free slug, for
// tests whose handler models a single app. It reports whether r was a create.
func answerCreate(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost || r.URL.Path != "/api/apps" {
		return false
	}
	var body struct{ Slug string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "slug": body.Slug})
	return true
}

func writeCLIConfig(t *testing.T, fake *fleetFakeServer) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := json.NewEncoder(f).Encode(cliConfig{Host: fake.url, Token: "shk_test"}); err != nil {
		t.Fatal(err)
	}
	return path
}

// applyManifest writes a manifest+source tree, points the CLI at fake, and
// runs `fleet apply` with extra args, returning combined output + error.
func applyManifest(t *testing.T, fake *fleetFakeServer, manifest string, args ...string) (string, error) {
	cfgFile := writeCLIConfig(t, fake)
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "src", "app.py"), "print(1)\n")
	mustWrite(t, filepath.Join(dir, "shinyhub-fleet.toml"), manifest)
	// Force table mode: execCLI is piped (not a TTY) so the default would be
	// JSON now that fleet apply calls resolveFormat. These acceptance tests
	// verify the human-readable report strings ("1 created", "1 deleted", etc.).
	full := append([]string{"--config", cfgFile, "fleet", "apply",
		"-f", filepath.Join(dir, "shinyhub-fleet.toml"), "-o", "table"}, args...)
	return execCLI(t, full...)
}

// FLT-7: --json must keep stdout a single valid JSON envelope. Per-app deploy
// progress (zip summary, health "still starting"/"healthy" lines) must go to
// stderr so machine consumers can pipe stdout straight into a JSON parser.
func TestFleetApply_JSONStdoutIsPureEnvelope(t *testing.T) {
	fake := newFleetFake(true)
	cfg := fake.httptest(t)
	cfgFile := writeCLIConfig(t, fake)
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "src", "app.py"), "print(1)\n")
	man := "fleet_id=\"eu\"\n\n[[app]]\nslug=\"ops\"\nsource=\"./src\"\nvisibility=\"private\"\n"
	mustWrite(t, filepath.Join(dir, "shinyhub-fleet.toml"), man)
	_ = cfg

	stdout, _, err := execCLISplit(t, "--config", cfgFile, "fleet", "apply",
		"-f", filepath.Join(dir, "shinyhub-fleet.toml"), "--json")
	if err != nil {
		t.Fatalf("apply --json: %v\nstdout=%s", err, stdout)
	}
	var env map[string]any
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &env); jerr != nil {
		t.Fatalf("stdout is not a single JSON document: %v\nstdout=%q", jerr, stdout)
	}
	if _, ok := env["apps"]; !ok {
		t.Fatalf("JSON envelope missing apps key:\n%s", stdout)
	}
}

func TestFleetApply_GitLabCIDefaultsToHumanReport(t *testing.T) {
	t.Setenv("GITLAB_CI", "true")
	fake := newFleetFake(true)
	_ = fake.httptest(t)
	cfgFile := writeCLIConfig(t, fake)
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "src", "app.py"), "print(1)\n")
	manifest := "fleet_id=\"eu\"\n\n[[app]]\nslug=\"ops\"\nsource=\"./src\"\nvisibility=\"private\"\n"
	manifestPath := filepath.Join(dir, "shinyhub-fleet.toml")
	mustWrite(t, manifestPath, manifest)

	stdout, _, err := execCLISplit(t, "--config", cfgFile, "fleet", "apply", "-f", manifestPath)
	if err != nil {
		t.Fatalf("apply in GitLab CI: %v\nstdout=%s", err, stdout)
	}
	if !strings.Contains(stdout, "shinyhub fleet apply") || !strings.Contains(stdout, "1 created") {
		t.Fatalf("GitLab CI output is not the human report:\n%s", stdout)
	}
	if json.Valid([]byte(strings.TrimSpace(stdout))) {
		t.Fatalf("GitLab CI unexpectedly defaulted to JSON:\n%s", stdout)
	}
}

func TestFleetApply_Acceptance_CreateThenIdempotent(t *testing.T) {
	fake := newFleetFake(true)
	_ = fake.httptest(t)
	man := "fleet_id=\"eu\"\n\n[[app]]\nslug=\"ops\"\nsource=\"./src\"\nvisibility=\"private\"\n"

	out, err := applyManifest(t, fake, man)
	if err != nil {
		t.Fatalf("first apply: %v\n%s", err, out)
	}
	if !strings.Contains(out, "1 created") {
		t.Fatalf("want 1 created:\n%s", out)
	}
	if mb := fake.apps["ops"].ManagedBy; mb == nil || *mb != "fleet:eu" {
		t.Fatalf("marker not stamped: %#v", mb)
	}

	out2, err2 := applyManifest(t, fake, man)
	if err2 != nil {
		t.Fatalf("second apply must be clean: %v\n%s", err2, out2)
	}
	if !strings.Contains(out2, "1 unchanged") || strings.Contains(out2, "created") && !strings.Contains(out2, "0 created") {
		t.Fatalf("second apply must be idempotent (all unchanged):\n%s", out2)
	}
}

func TestFleetApply_Acceptance_AdoptMatchingAppWithoutRedeploy(t *testing.T) {
	fake := newFleetFake(true)
	_ = fake.httptest(t)
	man := "fleet_id=\"eu\"\n\n[[app]]\nslug=\"ops\"\nsource=\"./src\"\nvisibility=\"private\"\n"

	if out, err := applyManifest(t, fake, man); err != nil {
		t.Fatalf("seed apply: %v\n%s", err, out)
	}
	fake.mu.Lock()
	fake.apps["ops"].ManagedBy = nil
	seedDeploys := fake.deploys
	fake.mu.Unlock()

	out, err := applyManifest(t, fake, man, "--adopt")
	if err != nil {
		t.Fatalf("adopt matching app: %v\n%s", err, out)
	}
	if !strings.Contains(out, "1 adopted") {
		t.Fatalf("want 1 adopted:\n%s", out)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.deploys != seedDeploys {
		t.Fatalf("matching adoption issued %d new deploys, want 0", fake.deploys-seedDeploys)
	}
	if mb := fake.apps["ops"].ManagedBy; mb == nil || *mb != "fleet:eu" {
		t.Fatalf("marker not stamped: %#v", mb)
	}
}

func TestFleetApply_Acceptance_SharedInputEditRestagesEveryConsumer(t *testing.T) {
	fake := newFleetFake(true)
	_ = fake.httptest(t)
	cfgFile := writeCLIConfig(t, fake)
	root := t.TempDir()
	for _, slug := range []string{"sales", "operations"} {
		mustWrite(t, filepath.Join(root, "apps", slug, "app.py"), "print('app')\n")
	}
	mustWrite(t, filepath.Join(root, "_shared", "theme.py"), "COLOR = 'orange'\n")
	manifestPath := writeFleetManifest(t, root, `fleet_id = "eu"

[[bundle_file]]
from = "_shared/theme.py"
to = "helpers/theme.py"
consumers = ["sales", "operations"]

[[app]]
slug = "sales"
source = "./apps/sales"
visibility = "private"

[[app]]
slug = "operations"
source = "./apps/operations"
visibility = "private"
`)
	run := func(args ...string) (string, error) {
		full := append([]string{"--config", cfgFile}, args...)
		return execCLI(t, full...)
	}

	if out, err := run("fleet", "validate", "-f", manifestPath, "-o", "table"); err != nil {
		t.Fatalf("validate composed fleet: %v\n%s", err, out)
	}
	plan, err := run("fleet", "plan", "-f", manifestPath, "-o", "table", "--no-color")
	if err != nil {
		t.Fatalf("initial plan: %v\n%s", err, plan)
	}
	for _, want := range []string{"_shared/theme.py -> helpers/theme.py", "consumers: 2 (2 have a planned source update)", "2 to create"} {
		if !strings.Contains(plan, want) {
			t.Fatalf("initial plan missing %q:\n%s", want, plan)
		}
	}
	if out, err := run("fleet", "apply", "-f", manifestPath, "-o", "table"); err != nil {
		t.Fatalf("initial apply: %v\n%s", err, out)
	} else if !strings.Contains(out, "2 created") {
		t.Fatalf("initial apply did not create both consumers:\n%s", out)
	}

	cleanPlan, err := run("fleet", "plan", "-f", manifestPath, "-o", "table", "--no-color")
	if err != nil {
		t.Fatalf("clean plan: %v\n%s", err, cleanPlan)
	}
	for _, want := range []string{"consumers: 2 (0 have a planned source update)", "2 unchanged"} {
		if !strings.Contains(cleanPlan, want) {
			t.Fatalf("clean plan missing %q:\n%s", want, cleanPlan)
		}
	}

	mustWrite(t, filepath.Join(root, "_shared", "theme.py"), "COLOR = 'green'\n")
	changedPlan, err := run("fleet", "plan", "-f", manifestPath, "-o", "table", "--no-color")
	if err != nil {
		t.Fatalf("changed plan: %v\n%s", err, changedPlan)
	}
	for _, want := range []string{"consumers: 2 (2 have a planned source update)", "2 to update"} {
		if !strings.Contains(changedPlan, want) {
			t.Fatalf("changed plan missing %q:\n%s", want, changedPlan)
		}
	}
	if out, err := run("fleet", "apply", "-f", manifestPath, "-o", "table"); err != nil {
		t.Fatalf("changed apply: %v\n%s", err, out)
	} else if !strings.Contains(out, "2 updated") {
		t.Fatalf("changed apply did not restage both consumers:\n%s", out)
	}

	finalPlan, err := run("fleet", "plan", "-f", manifestPath, "-o", "table", "--no-color")
	if err != nil {
		t.Fatalf("final plan: %v\n%s", err, finalPlan)
	}
	for _, want := range []string{"consumers: 2 (0 have a planned source update)", "2 unchanged"} {
		if !strings.Contains(finalPlan, want) {
			t.Fatalf("final plan missing %q:\n%s", want, finalPlan)
		}
	}
}

// TestFleetApply_Acceptance_CreateAppliesDeclaredConfig guards that a create
// applies the manifest's [app.config], not just the source bundle. Otherwise a
// freshly applied app runs with server-default config and the very next plan
// reports spurious "update(config)" drift — non-idempotent, and the app is
// silently misconfigured until a second apply.
func TestFleetApply_Acceptance_CreateAppliesDeclaredConfig(t *testing.T) {
	fake := newFleetFake(true)
	_ = fake.httptest(t)
	// replicas=2 differs from the server default, so a create that ignores
	// [app.config] leaves drift the next apply would have to fix.
	man := "fleet_id=\"eu\"\n\n[[app]]\nslug=\"ops\"\nsource=\"./src\"\nvisibility=\"private\"\n\n  [app.config]\n  replicas = 2\n"

	out, err := applyManifest(t, fake, man)
	if err != nil {
		t.Fatalf("first apply: %v\n%s", err, out)
	}
	if !strings.Contains(out, "1 created") {
		t.Fatalf("want 1 created:\n%s", out)
	}
	if got := fake.apps["ops"].Replicas; got != 2 {
		t.Fatalf("create must apply declared config: replicas = %d, want 2", got)
	}

	out2, err2 := applyManifest(t, fake, man)
	if err2 != nil {
		t.Fatalf("second apply: %v\n%s", err2, out2)
	}
	if !strings.Contains(out2, "1 unchanged") {
		t.Fatalf("second apply must be idempotent after a config-bearing create:\n%s", out2)
	}
}

// A source-only update whose bundle declares its own replicas must still end
// with the fleet's value on the server: the plan saw no config drift, the
// deploy then stored the bundle's replicas, and apply converges it back. The
// second apply proves the server really holds the declared value.
func TestFleetApply_Acceptance_SourceUpdateKeepsFleetConfigOverBundle(t *testing.T) {
	fake := newFleetFake(true)
	_ = fake.httptest(t)
	owner := "fleet:eu"
	fake.apps["ops"] = &fakeApp{Slug: "ops", Name: "ops", Access: "private", ContentDigest: "sha256:OLDSOURCE",
		ManagedBy: &owner, Replicas: 3, status: "running"}
	fake.deployWrites = map[string]any{"replicas": 1.0}
	man := "fleet_id=\"eu\"\n\n[[app]]\nslug=\"ops\"\nsource=\"./src\"\nvisibility=\"private\"\n\n  [app.config]\n  replicas = 3\n"

	out, err := applyManifest(t, fake, man)
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	if !strings.Contains(out, "1 updated") {
		t.Fatalf("want 1 updated:\n%s", out)
	}
	if got := fake.apps["ops"].Replicas; got != 3 {
		t.Fatalf("server replicas = %d after apply, want the fleet-declared 3 over the bundle's 1", got)
	}

	fake.deployWrites = nil
	out2, err2 := applyManifest(t, fake, man)
	if err2 != nil {
		t.Fatalf("second apply: %v\n%s", err2, out2)
	}
	if !strings.Contains(out2, "1 unchanged") {
		t.Fatalf("second apply must find nothing to do:\n%s", out2)
	}
}

func TestFleetApply_Acceptance_PruneRemovesAfterConfirm(t *testing.T) {
	fake := newFleetFake(true)
	_ = fake.httptest(t)
	fake.apps["gone"] = &fakeApp{Slug: "gone", Access: "private",
		ContentDigest: "sha256:OLD", ManagedBy: strp("fleet:eu"), status: "running"}
	man := "fleet_id=\"eu\"\n"

	out, err := applyManifest(t, fake, man, "--prune", "--yes")
	if err != nil {
		t.Fatalf("prune apply: %v\n%s", err, out)
	}
	if _, still := fake.apps["gone"]; still {
		t.Fatalf("prune did not delete the app:\n%s", out)
	}
	if !strings.Contains(out, "1 deleted") {
		t.Fatalf("want 1 deleted:\n%s", out)
	}
}

func TestFleetApply_Acceptance_LikelySlugReplacementRequiresPruneBeforeMutation(t *testing.T) {
	fake := newFleetFake(true)
	_ = fake.httptest(t)
	fake.apps["old-dashboard"] = &fakeApp{
		Slug: "old-dashboard", Name: "Operations dashboard", Access: "private",
		ContentDigest: "sha256:OLD", ManagedBy: strp("fleet:eu"), status: "running",
	}
	manifest := `fleet_id="eu"
[[app]]
slug="new-dashboard"
source="./src"
[app.config]
name="Operations dashboard"
`

	out, err := applyManifest(t, fake, manifest)
	if err == nil || exitCode(err) != 1 {
		t.Fatalf("slug replacement without prune error = %v, want exit 1\n%s", err, out)
	}
	if !strings.Contains(out, "old-dashboard") || !strings.Contains(out, "new-dashboard") || !strings.Contains(hintOf(err), "--prune") {
		t.Fatalf("replacement refusal must name both slugs and the recovery command:\nout=%s\nhint=%s", out, hintOf(err))
	}
	if fake.deploys != 0 {
		t.Fatalf("replacement refusal deployed %d time(s); want pre-mutation failure", fake.deploys)
	}
	if _, exists := fake.apps["new-dashboard"]; exists {
		t.Fatal("replacement refusal created the new slug")
	}

	out, err = applyManifest(t, fake, manifest, "--prune", "--yes")
	if err != nil {
		t.Fatalf("explicit replacement apply: %v\n%s", err, out)
	}
	if _, exists := fake.apps["old-dashboard"]; exists {
		t.Fatalf("old slug survived explicit prune:\n%s", out)
	}
	if created := fake.apps["new-dashboard"]; created == nil || created.Name != "Operations dashboard" {
		t.Fatalf("new slug was not created with the friendly name: %+v\n%s", created, out)
	}
}

func TestFleetApply_Acceptance_DegradedPruneRefusedExitsZero(t *testing.T) {
	fake := newFleetFake(false) // server WITHOUT preconditions
	_ = fake.httptest(t)
	fake.apps["gone"] = &fakeApp{Slug: "gone", ManagedBy: strp("fleet:eu"), status: "running"}
	out, err := applyManifest(t, fake, "fleet_id=\"eu\"\n", "--prune", "--yes")
	if err != nil {
		t.Fatalf("degraded prune must exit 0 (skipped, not failed): %v\n%s", err, out)
	}
	if _, still := fake.apps["gone"]; !still {
		t.Fatal("degraded mode must NOT delete the app")
	}
	if !strings.Contains(out, "degraded") {
		t.Fatalf("must explain the degraded refusal:\n%s", out)
	}
}

// frontFake serves fake behind a hook, so a test can act between two requests
// of one apply or answer one itself (hook returns true).
func frontFake(t *testing.T, fake *fleetFakeServer, hook func(w http.ResponseWriter, r *http.Request) bool) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hook(w, r) {
			fake.handle(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	fake.url = srv.URL
}

// An app that somebody else creates between the plan and the create is theirs:
// the apply reports a conflict and leaves its bundle, owner and settings alone.
func TestFleetApply_CreateLeavesAnAppThatAppearedMeanwhile(t *testing.T) {
	for _, preconds := range []bool{true, false} {
		t.Run(fmt.Sprintf("preconditions=%v", preconds), func(t *testing.T) {
			fake := newFleetFake(preconds)
			listed := false
			frontFake(t, fake, func(w http.ResponseWriter, r *http.Request) bool {
				fake.mu.Lock()
				defer fake.mu.Unlock()
				if r.URL.Path == "/api/apps" && r.Method == http.MethodGet {
					listed = true
				} else if listed && strings.HasPrefix(r.URL.Path, "/api/apps") && fake.apps["ops"] == nil {
					fake.apps["ops"] = &fakeApp{ID: 99, Slug: "ops", Name: "Somebody else's app", Access: "private", ContentDigest: "sha256:THEIRS", status: "running"}
				}
				return false
			})
			out, err := applyManifest(t, fake, "fleet_id=\"eu\"\n\n[[app]]\nslug=\"ops\"\nsource=\"./src\"\nvisibility=\"shared\"\n")
			app := fake.apps["ops"]
			if app.ContentDigest != "sha256:THEIRS" || app.ManagedBy != nil || app.Access != "private" || fake.deploys != 0 {
				t.Fatalf("the other app was changed: %+v (deploys %d)\n%s", app, fake.deploys, out)
			}
			if exitCode(err) != 5 {
				t.Fatalf("exit = %d, want 5 (conflict)\n%s", exitCode(err), out)
			}
		})
	}
}

// Every write after the create names the created app, so an app that takes over
// the slug while the bundle is being prepared does not receive it.
func TestFleetApply_CreateStaysWithTheAppItCreated(t *testing.T) {
	fake := newFleetFake(false)
	frontFake(t, fake, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/ops/deploy") {
			fake.mu.Lock()
			fake.apps["ops"] = &fakeApp{ID: 99, Slug: "ops", Access: "private", ContentDigest: "sha256:THEIRS", status: "running"}
			fake.mu.Unlock()
		}
		return false
	})
	out, err := applyManifest(t, fake, "fleet_id=\"eu\"\n\n[[app]]\nslug=\"ops\"\nsource=\"./src\"\n")
	if app := fake.apps["ops"]; app.ContentDigest != "sha256:THEIRS" || app.ManagedBy != nil {
		t.Fatalf("the other app was changed: %+v\n%s", app, out)
	}
	if exitCode(err) != 5 {
		t.Fatalf("exit = %d, want 5 (conflict)\n%s", exitCode(err), out)
	}
}

// A create the server failed is retried like a failed deploy is.
func TestFleetApply_CreateIsRetriedAfterAServerError(t *testing.T) {
	fake := newFleetFake(true)
	creates := 0
	frontFake(t, fake, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.URL.Path != "/api/apps" {
			return false
		}
		creates++
		if creates == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	out, err := applyManifest(t, fake, "fleet_id=\"eu\"\n\n[[app]]\nslug=\"ops\"\nsource=\"./src\"\n", "--retries", "1")
	if err != nil || creates != 2 || fake.deploys != 1 {
		t.Fatalf("err=%v creates=%d deploys=%d, want one retry and one deploy\n%s", err, creates, fake.deploys, out)
	}
}

// A slug replacement deletes the old app and its data. That may only happen once
// the replacement is in place, whatever order the diff lists the two in.
func TestFleetApply_PruneWaitsForTheReplacement(t *testing.T) {
	const manifest = `fleet_id="eu"
[[app]]
slug="new-dashboard"
source="./src"
[app.config]
name="Operations dashboard"
`
	for _, concurrency := range []string{"1", "4"} {
		for _, broken := range []bool{true, false} {
			t.Run(fmt.Sprintf("concurrency=%s/broken=%v", concurrency, broken), func(t *testing.T) {
				fake := newFleetFake(true)
				var order []string
				frontFake(t, fake, func(w http.ResponseWriter, r *http.Request) bool {
					fake.mu.Lock()
					defer fake.mu.Unlock()
					if strings.HasSuffix(r.URL.Path, "/new-dashboard/deploy") {
						if order = append(order, "deploy new"); broken {
							w.WriteHeader(http.StatusUnprocessableEntity)
							_, _ = w.Write([]byte(`{"error":"app failed to start"}`))
							return true
						}
					}
					if r.Method == http.MethodDelete {
						order = append(order, "delete old")
					}
					return false
				})
				fake.apps["old-dashboard"] = &fakeApp{ID: 7, Slug: "old-dashboard", Name: "Operations dashboard", Access: "private",
					ContentDigest: "sha256:OLD", ManagedBy: strp("fleet:eu"), status: "running"}
				out, err := applyManifest(t, fake, manifest, "--prune", "--yes", "--concurrency", concurrency)
				_, kept := fake.apps["old-dashboard"]
				if kept != broken {
					t.Fatalf("old app kept = %v, want %v\n%s", kept, broken, out)
				}
				if broken {
					if exitCode(err) != 4 || !strings.Contains(out, "kept because new-dashboard") {
						t.Fatalf("exit = %d, want 4 and the reason the old app was kept\n%s", exitCode(err), out)
					}
				} else if err != nil || strings.Join(order, ", ") != "deploy new, delete old" {
					t.Fatalf("err=%v order=%v, want the delete after the deploy\n%s", err, order, out)
				}
			})
		}
	}
}

// A replacement whose first deploy failed exists by the next apply, where it is
// an adopt candidate. Repeating the command must not delete the old app either.
func TestFleetApply_PruneStillWaitsWhenTheCommandIsRepeated(t *testing.T) {
	const manifest = "fleet_id=\"eu\"\n[[app]]\nslug=\"new-dashboard\"\nsource=\"./src\"\n"
	fake := newFleetFake(true)
	broken := true
	frontFake(t, fake, func(w http.ResponseWriter, r *http.Request) bool {
		if broken && strings.HasSuffix(r.URL.Path, "/new-dashboard/deploy") {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":"app failed to start"}`))
			return true
		}
		return false
	})
	fake.apps["old-dashboard"] = &fakeApp{ID: 7, Slug: "old-dashboard", Access: "private", ContentDigest: "sha256:OLD", ManagedBy: strp("fleet:eu"), status: "running"}
	for _, args := range [][]string{{"--prune", "--yes"}, {"--prune", "--yes"}, {"--prune", "--yes", "--adopt"}} {
		out, _ := applyManifest(t, fake, manifest, args...)
		if _, kept := fake.apps["old-dashboard"]; !kept || !strings.Contains(out, "kept because new-dashboard") {
			t.Fatalf("apply %v: old app kept = %v, want it kept with the reason\n%s", args, kept, out)
		}
	}
	broken = false
	out, err := applyManifest(t, fake, manifest, "--prune", "--yes", "--adopt")
	if _, kept := fake.apps["old-dashboard"]; err != nil || kept {
		t.Fatalf("err=%v old app kept=%v, want it deleted once the replacement is in place\n%s", err, kept, out)
	}
}

// A run that kept an app it was asked to delete must not report that nobody
// asked.
func TestFleetApply_SaysThatARequestedPruneWaits(t *testing.T) {
	fake := newFleetFake(true)
	frontFake(t, fake, func(http.ResponseWriter, *http.Request) bool { return false })
	fake.apps["unowned"] = &fakeApp{ID: 6, Slug: "unowned", Access: "private", status: "running"}
	fake.apps["old-dashboard"] = &fakeApp{ID: 7, Slug: "old-dashboard", Access: "private", ContentDigest: "sha256:OLD", ManagedBy: strp("fleet:eu"), status: "running"}
	out, err := applyManifest(t, fake, "fleet_id=\"eu\"\n[[app]]\nslug=\"unowned\"\nsource=\"./src\"\n", "--prune", "--yes")
	if _, kept := fake.apps["old-dashboard"]; err != nil || !kept {
		t.Fatalf("err=%v old app kept=%v, want it kept while a declared app is not adopted\n%s", err, kept, out)
	}
	if !strings.Contains(out, "1 requested prune(s) wait") || strings.Contains(out, "convergence not requested") {
		t.Fatalf("the summary hides that the requested prune waits:\n%s", out)
	}
}

func TestPruneHoldReason(t *testing.T) {
	for status, held := range map[applyStatus]bool{
		statusCreated: false, statusUpdated: false, statusAdopted: false, statusUnchanged: false,
		statusFailed: true, statusConflict: true, statusSkipped: true,
	} {
		reason := pruneHoldReason([]applyResult{{slug: "a", status: statusCreated}, {slug: "b", status: status}}, []int{0, 1})
		if (reason != "") != held {
			t.Errorf("%s: reason %q, want held=%v", status, reason, held)
		}
	}
}
