package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/proxy"
)

const readOnlyToolList = `{"jsonrpc":"2.0","id":1,"result":{"tools":[
	{"name":"summary","description":"Totals by region","annotations":{"readOnlyHint":true}},
	{"name":"refresh_cache","description":"Rebuild the cache","annotations":{"readOnlyHint":false}},
	{"name":"unannotated","description":"No annotations at all"}
]}}`

// mcpDiscoveryFixture is one app whose MCP route is played by a handler that
// counts what it is asked.
type mcpDiscoveryFixture struct {
	t       *testing.T
	store   *db.Store
	srv     *Server
	app     *db.App
	owner   *auth.ContextUser
	d       *mcpDiscoverer
	running bool
	calls   int
	respond func(w http.ResponseWriter, r *http.Request)
}

func newMCPDiscoveryFixture(t *testing.T) *mcpDiscoveryFixture {
	t.Helper()
	store := dbtest.New(t)
	if err := store.CreateUser(db.CreateUserParams{Username: "mcp-owner", Role: "developer"}); err != nil {
		t.Fatal(err)
	}
	owner, err := store.GetUserByUsername("mcp-owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "metrics", Name: "Metrics", OwnerID: owner.ID, Access: "private"}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug("metrics")
	if err != nil {
		t.Fatal(err)
	}
	f := &mcpDiscoveryFixture{t: t, store: store, app: app, running: true,
		owner: &auth.ContextUser{ID: owner.ID, Role: "developer"}}
	f.respond = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, readOnlyToolList)
	}
	cfg := &config.Config{}
	cfg.Server.MCPAutoPublish = true
	f.srv = &Server{cfg: cfg, store: store}
	f.srv.SetAnalyticsHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls++
		f.respond(w, r)
	}))
	f.d = &mcpDiscoverer{running: func(string) bool { return f.running }, states: map[int64]*mcpProbeState{}}
	return f
}

// deploy makes a new serving deployment. An empty manifest means the bundle
// has no shinyhub.toml at all.
func (f *mcpDiscoveryFixture) deploy(version, manifest string) *db.Deployment {
	f.t.Helper()
	dir := f.t.TempDir()
	if manifest != "" {
		if err := os.WriteFile(filepath.Join(dir, "shinyhub.toml"), []byte(manifest), 0600); err != nil {
			f.t.Fatal(err)
		}
	}
	dep, err := f.store.CreateDeployment(db.CreateDeploymentParams{AppID: f.app.ID, Version: version, BundleDir: dir})
	if err != nil {
		f.t.Fatal(err)
	}
	return dep
}

func (f *mcpDiscoveryFixture) tick(now time.Time) {
	f.t.Helper()
	f.srv.discoverMCPTools(context.Background(), f.d, time.Second, now)
}

func (f *mcpDiscoveryFixture) endpoint() mcpEndpoint {
	f.t.Helper()
	out, err := f.srv.appMCPEndpoint(f.app)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *mcpDiscoveryFixture) stored(dep *db.Deployment) *db.MCPDiscovery {
	f.t.Helper()
	found, err := f.store.GetMCPDiscovery(dep.ID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return found
}

func TestMCPDiscovery_PublishesOnlyReadOnlyToolsOfARunningApp(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	dep := f.deploy("v1", "")
	var method string
	var asked *auth.ContextUser
	respond := f.respond
	f.respond = func(w http.ResponseWriter, r *http.Request) {
		var msg struct{ Method string }
		_ = json.NewDecoder(r.Body).Decode(&msg)
		method, asked = msg.Method, auth.UserFromContext(r.Context())
		if r.Method != http.MethodPost || r.URL.Path != "/app/metrics/mcp" {
			t.Errorf("probe went to %s %s", r.Method, r.URL.Path)
		}
		respond(w, r)
	}
	now := time.Now()
	f.tick(now)
	f.tick(now.Add(time.Hour))

	if f.calls != 1 {
		t.Fatalf("the app was asked %d times, want once per deployment", f.calls)
	}
	if method != "tools/list" || asked == nil || asked.Role != "admin" {
		t.Fatalf("probe method = %q as %+v", method, asked)
	}
	got := f.endpoint()
	if got.Status != "discovered" || !reflect.DeepEqual(got.Tools, []string{"summary"}) || got.Endpoint == nil {
		t.Fatalf("endpoint = %+v, want only the read-only tool", got)
	}
	if got.Descriptions["summary"] != "Totals by region" {
		t.Fatalf("descriptions = %v", got.Descriptions)
	}
	if got.deploymentID != dep.ID {
		t.Fatalf("calls would be pinned to deployment %d, want %d", got.deploymentID, dep.ID)
	}
}

func TestMCPDiscovery_NeverContactsAnAppThatIsNotRunning(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	dep := f.deploy("v1", "")
	f.running = false

	f.tick(time.Now())

	if f.calls != 0 {
		t.Fatalf("a stopped app was contacted %d times; discovery must not wake apps", f.calls)
	}
	if f.stored(dep) != nil || f.endpoint().Status != "not_declared" {
		t.Fatalf("a stopped app got an answer: %+v", f.endpoint())
	}

	f.running = true
	f.tick(time.Now())
	if f.calls != 1 || f.endpoint().Status != "discovered" {
		t.Fatalf("calls = %d, endpoint = %+v after the app started", f.calls, f.endpoint())
	}
}

func TestMCPDiscovery_ManifestDecidesWhenItSpeaks(t *testing.T) {
	for _, tc := range []struct {
		name, manifest, status string
		tools                  []string
	}{
		{"listed tools win", "[app]\nmcp=true\nmcp_tools=['refresh_cache']\n", "declared", []string{"refresh_cache"}},
		{"written false opts out", "[app]\nmcp=false\n", "not_declared", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMCPDiscoveryFixture(t)
			dep := f.deploy("v1", tc.manifest)
			f.tick(time.Now())
			if f.calls != 0 || f.stored(dep) != nil {
				t.Fatalf("calls = %d, stored = %+v: a manifest that decides must not be probed", f.calls, f.stored(dep))
			}
			// Even an answer already on record must not override the manifest.
			if err := f.store.RecordMCPDiscovery(dep.ID, db.MCPDiscoveryDiscovered, []db.MCPDiscoveredTool{{Name: "summary"}}); err != nil {
				t.Fatal(err)
			}
			got := f.endpoint()
			if got.Status != tc.status || !reflect.DeepEqual(append([]string(nil), got.Tools...), tc.tools) {
				t.Fatalf("endpoint = %+v, want %s %v", got, tc.status, tc.tools)
			}
		})
	}
}

func TestMCPDiscovery_DeclaredRouteWithoutToolsIsDiscovered(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	f.deploy("v1", "[app]\nmcp=true\n")

	f.tick(time.Now())

	if got := f.endpoint(); got.Status != "discovered" || !reflect.DeepEqual(got.Tools, []string{"summary"}) {
		t.Fatalf("endpoint = %+v", got)
	}
}

func TestMCPDiscovery_SettingOffPublishesNothingDiscovered(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	dep := f.deploy("v1", "")
	f.tick(time.Now())
	if f.stored(dep) == nil {
		t.Fatal("fixture: nothing was discovered")
	}

	f.srv.cfg.Server.MCPAutoPublish = false

	if got := f.endpoint(); got.Status != "not_declared" || len(got.Tools) != 0 {
		t.Fatalf("endpoint = %+v with the setting off", got)
	}
	target, err := f.srv.authorizedAnalyticsTarget(f.owner, "metrics")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.call(context.Background(), f.owner, "summary", nil); !errors.Is(err, errToolUnavailable) {
		t.Fatalf("call err = %v, want the tool to be unavailable with the setting off", err)
	}
}

func TestMCPDiscovery_RunLoopIsInertUnlessEnabled(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	f.deploy("v1", "")
	f.srv.cfg.Server.MCPAutoPublish = false
	done := make(chan struct{})
	go func() {
		// Returns at once: with a live context a started loop would block.
		f.srv.RunMCPToolDiscovery(context.Background(), time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the discovery loop runs with mcp_auto_publish off")
	}
	if f.calls != 0 {
		t.Fatalf("the app was contacted %d times with the setting off", f.calls)
	}
}

func TestMCPDiscovery_EachDeploymentAnswersForItself(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	f.deploy("v1", "")
	f.tick(time.Now())

	f.respond = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"forecast","annotations":{"readOnlyHint":true}}]}}`)
	}
	f.deploy("v2", "")
	if got := f.endpoint(); len(got.Tools) != 0 {
		t.Fatalf("the new deployment publishes the old one's tools before it was asked: %+v", got)
	}
	f.tick(time.Now())

	if got := f.endpoint(); !reflect.DeepEqual(got.Tools, []string{"forecast"}) {
		t.Fatalf("endpoint = %+v, want the new deployment's own tools", got)
	}
}

func TestMCPDiscovery_AppWithoutRouteIsAskedOnce(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	dep := f.deploy("v1", "")
	f.respond = func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) }

	now := time.Now()
	f.tick(now)
	f.tick(now.Add(time.Hour))
	// A restarted server starts with empty memory and must still not ask again.
	f.d.states = map[int64]*mcpProbeState{}
	f.tick(now.Add(2 * time.Hour))

	if f.calls != 1 {
		t.Fatalf("an app without an MCP route was asked %d times", f.calls)
	}
	if got := f.stored(dep); got == nil || got.Status != db.MCPDiscoveryAbsent {
		t.Fatalf("stored = %+v, want absent", got)
	}
	if got := f.endpoint(); got.Status != "not_declared" {
		t.Fatalf("endpoint = %+v", got)
	}
}

func TestMCPDiscovery_IndefiniteAnswersBackOffAndStop(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	dep := f.deploy("v1", "")
	f.respond = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }

	now := time.Now()
	f.tick(now)
	f.tick(now.Add(time.Second))
	if f.calls != 1 {
		t.Fatalf("calls = %d after two adjacent ticks; a retry must wait out its backoff", f.calls)
	}
	// Far more ticks than the cap, each well past any backoff.
	for i := 1; i <= 4*mcpDiscoveryAttempts; i++ {
		f.tick(now.Add(time.Duration(i) * time.Hour))
	}
	if f.calls != mcpDiscoveryAttempts {
		t.Fatalf("calls = %d, want the cap of %d: probing must not hold an app awake", f.calls, mcpDiscoveryAttempts)
	}
	if f.stored(dep) != nil {
		t.Fatalf("an indefinite answer was stored as %+v", f.stored(dep))
	}

	// The route recovers: a later attempt (here after a restart) publishes it.
	f.respond = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, readOnlyToolList)
	}
	f.d.states = map[int64]*mcpProbeState{}
	f.tick(now.Add(100 * time.Hour))
	if got := f.endpoint(); got.Status != "discovered" {
		t.Fatalf("endpoint = %+v after the route recovered", got)
	}
}

func TestMCPDiscovery_DiscoveredToolsAreCallableAndOthersAreNot(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	f.deploy("v1", "")
	f.tick(time.Now())
	f.respond = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"value":7}}}`)
	}
	target, err := f.srv.authorizedAnalyticsTarget(f.owner, "metrics")
	if err != nil {
		t.Fatal(err)
	}
	before := f.calls

	got, err := target.call(context.Background(), f.owner, "summary", nil)
	if err != nil || string(got) != `{"value":7}` {
		t.Fatalf("call = %s, %v", got, err)
	}
	if _, err := target.call(context.Background(), f.owner, "refresh_cache", nil); !errors.Is(err, errToolUnavailable) {
		t.Fatalf("a tool that is not read-only was callable: %v", err)
	}
	if f.calls != before+1 {
		t.Fatalf("the refused call reached the app (%d requests)", f.calls-before)
	}
}

func TestClassifyMCPDiscovery(t *testing.T) {
	reply := func(code int, media, body string) appRPCReply {
		return appRPCReply{code: code, media: media, header: http.Header{}, body: []byte(body)}
	}
	rejected := reply(404, "application/json", `{"error":"unknown app"}`)
	rejected.header.Set("X-Shinyhub-Reject", "unknown-slug")
	timedOut := reply(200, "application/json", readOnlyToolList)
	timedOut.failed = true

	var many []string
	for i := 40; i > 0; i-- {
		many = append(many, fmt.Sprintf(`{"name":"tool_%02d","annotations":{"readOnlyHint":true}}`, i))
	}
	list := func(tools string) string { return `{"jsonrpc":"2.0","id":1,"result":{"tools":[` + tools + `]}}` }
	names := func(tools []db.MCPDiscoveredTool) []string {
		out := []string{}
		for _, tool := range tools {
			out = append(out, tool.Name)
		}
		return out
	}

	for _, tc := range []struct {
		name  string
		reply appRPCReply
		want  mcpProbeOutcome
		tools []string
	}{
		{"read-only tools", reply(200, "application/json", readOnlyToolList), mcpProbeDiscovered, []string{"summary"}},
		{"route with no tools", reply(200, "application/json", list("")), mcpProbeDiscovered, []string{}},
		{"names a manifest would reject", reply(200, "application/json", list(
			`{"name":"Upper","annotations":{"readOnlyHint":true}},{"name":"has-dash","annotations":{"readOnlyHint":true}},{"name":"ok","annotations":{"readOnlyHint":true}},{"name":"ok","annotations":{"readOnlyHint":true}}`)),
			mcpProbeDiscovered, []string{"ok"}},
		{"no route", reply(404, "text/plain", "Not Found"), mcpProbeAbsent, nil},
		{"method not allowed", reply(405, "text/plain", ""), mcpProbeAbsent, nil},
		{"a page instead of JSON-RPC", reply(200, "text/html", "<html>"), mcpProbeAbsent, nil},
		{"method not found", reply(200, "application/json", `{"jsonrpc":"2.0","id":1,"error":{"code":-32601}}`), mcpProbeAbsent, nil},
		{"an error the app may not repeat", reply(200, "application/json", `{"jsonrpc":"2.0","id":1,"error":{"code":-32603}}`), mcpProbeRetry, nil},
		{"a second result under another spelling", reply(200, "application/json",
			`{"jsonrpc":"2.0","id":1,"result":{"tools":[]},"Result":{"tools":[{"name":"smuggled","annotations":{"readOnlyHint":true}}]}}`),
			mcpProbeDiscovered, nil},
		{"a version written with an escape", reply(200, "application/json", `{"jsonrpc":"2\u002e0","id":1,"result":{"tools":[{"name":"summary","annotations":{"readOnlyHint":true}}]}}`),
			mcpProbeDiscovered, []string{"summary"}},
		{"method not found written as a decimal", reply(200, "application/json", `{"jsonrpc":"2.0","id":1,"error":{"code":-32601.0,"message":"no"}}`), mcpProbeAbsent, nil},
		{"a reply cut short", reply(200, "application/json", `{"jsonrpc":"2.0","id":1,"result":{"tools":[`), mcpProbeRetry, nil},
		{"one name listed as a write and as a read", reply(200, "application/json", list(
			`{"name":"refresh","annotations":{"readOnlyHint":false}},{"name":"refresh","annotations":{"readOnlyHint":true}},{"name":"summary","annotations":{"readOnlyHint":true}},{"name":"summary","annotations":{"readOnlyHint":true}}`)),
			mcpProbeDiscovered, []string{"summary"}},
		{"a result that is not a tool list", reply(200, "application/json", `{"jsonrpc":"2.0","id":1,"result":{}}`), mcpProbeRetry, nil},
		{"tools that are not a list", reply(200, "application/json", `{"jsonrpc":"2.0","id":1,"result":{"tools":null}}`), mcpProbeRetry, nil},
		{"annotations under another spelling", reply(200, "application/json", list(
			`{"name":"capital","Annotations":{"readOnlyHint":true}},{"Name":"renamed","name":"renamed","ANNOTATIONS":{"readOnlyHint":true}},{"name":"exact","annotations":{"readOnlyHint":true}}`)),
			mcpProbeDiscovered, []string{"exact"}},
		{"annotation under another spelling", reply(200, "application/json", list(
			`{"name":"lower","annotations":{"readonlyhint":true}},{"name":"upper","annotations":{"READONLYHINT":true}},{"name":"text","annotations":{"readOnlyHint":"true"}},{"name":"exact","annotations":{"readOnlyHint":true}}`)),
			mcpProbeDiscovered, []string{"exact"}},
		{"platform 404 is not the app's answer", rejected, mcpProbeRetry, nil},
		{"starting or saturated", reply(503, "text/plain", ""), mcpProbeRetry, nil},
		{"deployment changed", reply(409, "text/plain", ""), mcpProbeRetry, nil},
		{"app error", reply(500, "text/plain", ""), mcpProbeRetry, nil},
		{"timed out", timedOut, mcpProbeRetry, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, tools := classifyMCPDiscovery(tc.reply)
			if got != tc.want {
				t.Fatalf("outcome = %d, want %d", got, tc.want)
			}
			if tc.tools != nil && !reflect.DeepEqual(names(tools), tc.tools) {
				t.Fatalf("tools = %v, want %v", names(tools), tc.tools)
			}
			if tc.tools == nil && len(tools) != 0 {
				t.Fatalf("tools = %v with no definite list", tools)
			}
		})
	}

	t.Run("capped at the manifest limit in name order", func(t *testing.T) {
		_, tools := classifyMCPDiscovery(reply(200, "application/json", list(strings.Join(many, ","))))
		if len(tools) != mcpDiscoveryMaxTools || tools[0].Name != "tool_01" || tools[len(tools)-1].Name != "tool_32" {
			t.Fatalf("got %d tools, %v", len(tools), names(tools))
		}
	})
	t.Run("an overlong description is dropped, the tool kept", func(t *testing.T) {
		long := strings.Repeat("x", mcpDiscoveryMaxDescription+1)
		_, tools := classifyMCPDiscovery(reply(200, "application/json", list(`{"name":"big","description":"`+long+`","annotations":{"readOnlyHint":true}}`)))
		if len(tools) != 1 || tools[0].Description != "" {
			t.Fatalf("tools = %+v", tools)
		}
	})
}

func TestMCPDiscovery_WrittenToolListIsExactEvenWhenEmpty(t *testing.T) {
	for _, manifest := range []string{
		"[app]\nmcp = true\nmcp_tools = []\n",
		"[app]\nMCP = false\n",
	} {
		f := newMCPDiscoveryFixture(t)
		dep := f.deploy("v1", manifest)
		f.tick(time.Now())
		if f.calls != 0 || f.stored(dep) != nil {
			t.Fatalf("%q: the app was asked %d times and stored %+v; the manifest decides", manifest, f.calls, f.stored(dep))
		}
		if got := f.endpoint(); got.Status == "discovered" || len(got.Tools) != 0 {
			t.Fatalf("%q: endpoint = %+v", manifest, got)
		}
	}
}

func TestMCPDiscovery_ProbeIsAPlatformProbe(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	f.deploy("v1", "")
	marked := false
	f.respond = func(w http.ResponseWriter, r *http.Request) {
		marked = proxy.IsPlatformProbe(r.Context())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, readOnlyToolList)
	}
	f.tick(time.Now())
	if f.calls != 1 || !marked {
		t.Fatalf("calls = %d, marked = %v: discovery must ask as a platform probe, which carries no identity and wakes nothing", f.calls, marked)
	}
}

// pagedCatalog serves pages keyed by the cursor that asks for them; each entry
// is the tools JSON and the cursor of the page after it.
func pagedCatalog(t *testing.T, pages map[string][2]string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params struct{ Cursor string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("probe body: %v", err)
		}
		page, ok := pages[req.Params.Cursor]
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		next := ""
		if page[1] != "" {
			next = `,"nextCursor":"` + page[1] + `"`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[`+page[0]+`]`+next+`}}`)
	}
}

func TestMCPDiscovery_FollowsCatalogPages(t *testing.T) {
	const private = `{"name":"refresh_cache"}`
	const readOnly = `{"name":"summary","annotations":{"readOnlyHint":true}}`

	t.Run("a read-only tool on a later page is published", func(t *testing.T) {
		f := newMCPDiscoveryFixture(t)
		f.deploy("v1", "")
		f.respond = pagedCatalog(t, map[string][2]string{"": {private, "p2"}, "p2": {readOnly, ""}})
		f.tick(time.Now())
		if got := f.endpoint(); got.Status != "discovered" || !reflect.DeepEqual(got.Tools, []string{"summary"}) {
			t.Fatalf("endpoint = %+v after %d requests", got, f.calls)
		}
		if f.calls != 2 {
			t.Fatalf("requests = %d, want one per page", f.calls)
		}
	})

	t.Run("a failing later page stores nothing and is retried", func(t *testing.T) {
		f := newMCPDiscoveryFixture(t)
		dep := f.deploy("v1", "")
		f.respond = pagedCatalog(t, map[string][2]string{"": {readOnly, "p2"}})
		now := time.Now()
		f.tick(now)
		if f.stored(dep) != nil {
			t.Fatalf("half a catalog was stored as the answer: %+v", f.stored(dep))
		}
		f.respond = pagedCatalog(t, map[string][2]string{"": {readOnly, "p2"}, "p2": {private, ""}})
		f.tick(now.Add(time.Hour))
		if got := f.endpoint(); got.Status != "discovered" || !reflect.DeepEqual(got.Tools, []string{"summary"}) {
			t.Fatalf("endpoint = %+v after the catalog recovered", got)
		}
	})

	t.Run("a catalog that never ends is cut off", func(t *testing.T) {
		f := newMCPDiscoveryFixture(t)
		f.deploy("v1", "")
		f.respond = pagedCatalog(t, map[string][2]string{"": {readOnly, "again"}, "again": {private, "again"}})
		f.tick(time.Now())
		if f.calls != mcpDiscoveryMaxPages {
			t.Fatalf("requests = %d, want the page limit of %d", f.calls, mcpDiscoveryMaxPages)
		}
		if got := f.endpoint(); got.Status != "discovered" || !reflect.DeepEqual(got.Tools, []string{"summary"}) {
			t.Fatalf("endpoint = %+v", got)
		}
	})
}

func TestMCPDiscovery_AttemptCapSurvivesHibernation(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	first := f.deploy("v1", "")
	f.respond = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }

	now := time.Now()
	hour := 0
	tick := func() { hour++; f.tick(now.Add(time.Duration(hour) * time.Hour)) }
	for i := 0; i < 2*mcpDiscoveryAttempts; i++ {
		tick()
	}
	// The app sleeps and is visited again, many times over.
	for visit := 0; visit < 3; visit++ {
		f.running = false
		tick()
		f.running = true
		for i := 0; i < 2*mcpDiscoveryAttempts; i++ {
			tick()
		}
	}
	if f.calls != mcpDiscoveryAttempts {
		t.Fatalf("calls = %d, want the cap of %d: a visit to a sleeping app must not renew the attempts", f.calls, mcpDiscoveryAttempts)
	}

	// A new deployment is a new question, and the old one is forgotten.
	second := f.deploy("v2", "")
	tick()
	if f.calls != mcpDiscoveryAttempts+1 {
		t.Fatalf("calls = %d: a new deployment was not asked", f.calls)
	}
	if f.d.states[first.ID] != nil || f.d.states[second.ID] == nil {
		t.Fatalf("states = %v, want only deployment %d", f.d.states, second.ID)
	}
}

func TestMCPDiscovery_WaitsForTheAppHandler(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	f.deploy("v1", "")
	handler := f.srv.appHandler()
	f.srv = &Server{cfg: f.srv.cfg, store: f.store}

	now := time.Now()
	f.tick(now)
	if len(f.d.states) != 0 {
		t.Fatalf("an attempt was spent before the app handler existed: %v", f.d.states)
	}
	f.srv.SetAnalyticsHandler(handler)
	f.tick(now.Add(time.Second))
	if got := f.endpoint(); got.Status != "discovered" {
		t.Fatalf("endpoint = %+v once the handler was installed", got)
	}
}

func TestMCPDiscovery_ToolOnALaterPageCanBeDescribed(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	f.deploy("v1", "")
	f.respond = pagedCatalog(t, map[string][2]string{
		"":   {`{"name":"refresh_cache","inputSchema":{"type":"object"}}`, "p2"},
		"p2": {`{"name":"summary","annotations":{"readOnlyHint":true},"inputSchema":{"type":"object","properties":{"region":{"type":"string"}}}}`, ""},
	})
	f.tick(time.Now())
	target, err := f.srv.authorizedAnalyticsTarget(f.owner, "metrics")
	if err != nil {
		t.Fatal(err)
	}
	schema, err := target.inputSchema(context.Background(), f.owner, "summary")
	if err != nil || !strings.Contains(string(schema), `"region"`) {
		t.Fatalf("schema = %s, %v; a tool that is listed must be describable", schema, err)
	}
	if _, err := target.inputSchema(context.Background(), f.owner, "refresh_cache"); !errors.Is(err, errToolUnavailable) {
		t.Fatalf("an unpublished tool was described: %v", err)
	}
}

func TestMCPDiscovery_StateOutlivesAnOwnershipTerm(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	f.srv.proxy = proxy.New()
	for term := 0; term < 2; term++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		f.srv.RunMCPToolDiscovery(ctx, time.Hour)
		if term == 0 {
			f.srv.mcpDiscovery.states[-1] = &mcpProbeState{slug: "metrics", done: true}
		}
	}
	if f.srv.mcpDiscovery.states[-1] == nil {
		t.Fatal("a new ownership term forgot which routes had used up their attempts")
	}
}

func TestMCPDiscovery_DescribingAcrossPagesKeepsOneTimeLimit(t *testing.T) {
	f := newMCPDiscoveryFixture(t)
	f.deploy("v1", "")
	catalog := pagedCatalog(t, map[string][2]string{
		"":   {`{"name":"first","annotations":{"readOnlyHint":true},"inputSchema":{"type":"object"}}`, "p2"},
		"p2": {`{"name":"summary","annotations":{"readOnlyHint":true},"inputSchema":{"type":"object"}}`, ""},
	})
	f.respond = catalog
	f.tick(time.Now())

	var deadlines []time.Time
	f.respond = func(w http.ResponseWriter, r *http.Request) {
		deadline, _ := r.Context().Deadline()
		deadlines = append(deadlines, deadline)
		time.Sleep(5 * time.Millisecond)
		catalog(w, r)
	}
	target, err := f.srv.authorizedAnalyticsTarget(f.owner, "metrics")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.inputSchema(context.Background(), f.owner, "summary"); err != nil {
		t.Fatal(err)
	}
	if len(deadlines) != 2 || deadlines[0].IsZero() || !deadlines[0].Equal(deadlines[1]) {
		t.Fatalf("page deadlines = %v; every page of one call shares its time limit", deadlines)
	}
}
