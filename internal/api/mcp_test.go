package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
)

type mcpAuthTransport struct {
	token string
}

func (a mcpAuthTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	next := r.Clone(r.Context())
	scheme := "Bearer"
	if strings.HasPrefix(a.token, "shk_") {
		scheme = "Token"
	}
	next.Header.Set("Authorization", scheme+" "+a.token)
	return http.DefaultTransport.RoundTrip(next)
}

func TestMCPDiscoveryAndScheduleAccess(t *testing.T) {
	srv, store := newTestServer(t)
	owner, token := mkUser(t, store, "report-owner", "developer")
	otherID, otherToken := mkUser(t, store, "report-viewer", "viewer")
	_, err := store.CreateApp(db.CreateAppParams{Slug: "private-report", Name: "Private report", OwnerID: owner, Access: "private"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.CreateApp(db.CreateAppParams{Slug: "public-report", Name: "Public report", OwnerID: owner, Access: "public"}); err != nil {
		t.Fatal(err)
	}
	private, err := store.GetAppBySlug("private-report")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.CreateSchedule(db.CreateScheduleParams{AppID: private.ID, Name: "daily", CronExpr: "0 6 * * *", CommandJSON: `["true"]`, Enabled: true, TimeoutSeconds: 30, OverlapPolicy: "skip", MissedPolicy: "skip"}); err != nil {
		t.Fatal(err)
	}
	bundle := t.TempDir()
	if err := os.WriteFile(filepath.Join(bundle, "shinyhub.toml"), []byte("[app]\nmcp = true\nmcp_tools = [\"latest_report\"]\nmcp_snapshot_tool = \"latest_report\"\n[app.mcp_tool_descriptions]\nlatest_report = \"Latest latency report\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDeployment(db.CreateDeploymentParams{AppID: private.ID, Version: "live", BundleDir: bundle}); err != nil {
		t.Fatal(err)
	}
	pending := t.TempDir()
	if err := os.WriteFile(filepath.Join(pending, "shinyhub.toml"), []byte("[app]\nmcp = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginDeployment(private.ID, "pending", pending); err != nil {
		t.Fatal(err)
	}
	var appCalls atomic.Int32
	srv.SetAnalyticsHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		appCalls.Add(1)
		user := auth.UserFromContext(r.Context())
		if user == nil || (user.ID != owner && user.ID != otherID) || r.Method != "POST" || r.URL.Path != "/app/private-report/mcp" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("wrong app route, identity or credentials")
		}
		var rpc struct {
			Method string
			Params struct {
				Name      string
				Arguments map[string]json.RawMessage
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if rpc.Method == "tools/list" {
			io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"latest_report","inputSchema":{"type":"object","properties":{"region":{"type":"string"}}}}]}}`)
			return
		}
		if rpc.Method != "tools/call" || rpc.Params.Name != "latest_report" || rpc.Params.Arguments == nil || (len(rpc.Params.Arguments) > 0 && string(rpc.Params.Arguments["region"]) != `"west"`) {
			t.Error("wrong upstream call")
		}
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"value":null,"source":"daily"}}}`)
	}))
	host := httptest.NewServer(srv.Router())
	defer host.Close()
	connect := func(token string) *mcp.ClientSession {
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: host.URL + "/api/mcp", HTTPClient: &http.Client{Transport: mcpAuthTransport{token}}, DisableStandaloneSSE: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { session.Close() })
		return session
	}
	call := func(session *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	own := connect(token)
	tools, err := own.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != 7 {
		t.Fatalf("tools: %v %v", tools, err)
	}
	for _, tool := range tools.Tools {
		if !tool.Annotations.ReadOnlyHint {
			t.Fatalf("not read only: %s", tool.Name)
		}
		// A client model chooses arguments from these descriptions alone.
		raw, _ := json.Marshal(tool.InputSchema)
		var schema struct {
			Properties map[string]struct{ Description string }
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatalf("%s input schema: %v", tool.Name, err)
		}
		for name, property := range schema.Properties {
			if property.Description == "" {
				t.Errorf("%s: input %q has no description", tool.Name, name)
			}
		}
	}
	args := map[string]any{"slug": private.Slug, "tool": "latest_report", "arguments": map[string]string{"region": "west"}}
	report := call(own, "call_analytics", args)
	payload, _ := json.Marshal(report.StructuredContent)
	if report.IsError || string(payload) != `{"source":"daily","value":null}` {
		t.Fatalf("analytical result: %s %v", payload, report.Content)
	}
	schema := call(own, "describe_analytics", map[string]any{"slug": private.Slug, "tool": "latest_report"})
	payload, _ = json.Marshal(schema.StructuredContent)
	if schema.IsError || !bytes.Contains(payload, []byte(`"region"`)) {
		t.Fatalf("input schema: %s", payload)
	}
	if !call(own, "call_analytics", map[string]any{"slug": private.Slug, "tool": "unregistered"}).IsError {
		t.Fatal("unregistered tool accepted")
	}
	list := call(own, "list_apps", map[string]any{"limit": 1})
	if list.IsError {
		t.Fatal(list)
	}
	raw, _ := json.Marshal(list.StructuredContent)
	if !bytes.Contains(raw, []byte(`"total":2`)) {
		t.Fatalf("page: %s", raw)
	}
	status := call(own, "schedule_status", map[string]any{"slug": private.Slug})
	raw, _ = json.Marshal(status.StructuredContent)
	if status.IsError || !bytes.Contains(raw, []byte(`"last_success_at":null`)) || !bytes.Contains(raw, []byte(`"name":"daily"`)) {
		t.Fatalf("status: %s %v", raw, status)
	}
	endpoint := call(own, "app_mcp_endpoint", map[string]any{"slug": private.Slug})
	raw, _ = json.Marshal(endpoint.StructuredContent)
	if endpoint.IsError || !bytes.Contains(raw, []byte(`"endpoint":"/app/private-report/mcp"`)) || !bytes.Contains(raw, []byte(`"tools":["latest_report"]`)) {
		t.Fatalf("published endpoint: %s", raw)
	}
	catalog := call(own, "list_analytics", map[string]any{})
	raw, _ = json.Marshal(catalog.StructuredContent)
	if catalog.IsError || !bytes.Contains(raw, []byte(`"has_report_snapshot":true`)) || !bytes.Contains(raw, []byte(`"descriptions":{"latest_report":"Latest latency report"}`)) || !bytes.Contains(raw, []byte(`"tools":["latest_report"]`)) || !bytes.Contains(raw, []byte(`"next_offset":null`)) {
		t.Fatalf("analytics catalog: %s", raw)
	}
	pageOne := call(own, "list_analytics", map[string]any{"limit": 1})
	raw, _ = json.Marshal(pageOne.StructuredContent)
	if pageOne.IsError || !bytes.Contains(raw, []byte(`"next_offset":1`)) {
		t.Fatalf("first analytics page: %s", raw)
	}
	pageTwo := call(own, "list_analytics", map[string]any{"limit": 1, "offset": 1})
	raw, _ = json.Marshal(pageTwo.StructuredContent)
	if pageTwo.IsError || !bytes.Contains(raw, []byte(`"next_offset":null`)) {
		t.Fatalf("second analytics page: %s", raw)
	}
	if !call(own, "list_analytics", map[string]any{"limit": 101}).IsError {
		t.Fatal("invalid catalog page size accepted")
	}
	other := connect(otherToken)
	if !call(other, "call_analytics", args).IsError || appCalls.Load() != 2 {
		t.Fatal("denied or undeclared call reached app")
	}
	catalog = call(other, "list_analytics", map[string]any{})
	raw, _ = json.Marshal(catalog.StructuredContent)
	if catalog.IsError || !bytes.Contains(raw, []byte(`"apps":[]`)) {
		t.Fatalf("unprivileged catalog: %s", raw)
	}
	list = call(other, "list_apps", map[string]any{})
	raw, _ = json.Marshal(list.StructuredContent)
	if list.IsError || bytes.Contains(raw, []byte("private-report")) || !bytes.Contains(raw, []byte("public-report")) {
		t.Fatalf("visibility: %s", raw)
	}
	if !call(other, "app_mcp_endpoint", map[string]any{"slug": private.Slug}).IsError {
		t.Fatal("private endpoint disclosed")
	}
	endpoint = call(other, "app_mcp_endpoint", map[string]any{"slug": "public-report"})
	raw, _ = json.Marshal(endpoint.StructuredContent)
	if endpoint.IsError || !bytes.Contains(raw, []byte(`"status":"unavailable"`)) {
		t.Fatalf("unpublished endpoint: %s", raw)
	}
	publicApp, err := store.GetAppBySlug("public-report")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDeployment(db.CreateDeploymentParams{AppID: publicApp.ID, Version: "live", BundleDir: bundle}); err != nil {
		t.Fatal(err)
	}
	endpoint = call(other, "app_mcp_endpoint", map[string]any{"slug": "public-report"})
	raw, _ = json.Marshal(endpoint.StructuredContent)
	if endpoint.IsError || !bytes.Contains(raw, []byte(`"status":"declared"`)) || !bytes.Contains(raw, []byte(`"tools":null`)) || bytes.Contains(raw, []byte("Latest latency report")) {
		t.Fatalf("public endpoint disclosed explicit-only tools: %s", raw)
	}
	for _, slug := range []string{"private-report", "public-report", "not-found"} {
		if !call(other, "schedule_status", map[string]any{"slug": slug}).IsError {
			t.Fatalf("unexpected schedule access: %s", slug)
		}
	}
	// Personal API tokens are external client credentials, not an MCP-specific
	// privilege. Revocation must be checked on every call, including a connected client.
	created := do(t, srv, "POST", "/api/tokens", otherToken, []byte(`{"name":"mcp-reader"}`))
	if created.Code != http.StatusCreated {
		t.Fatalf("token: %d %s", created.Code, created.Body)
	}
	var key struct {
		ID    int64  `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &key); err != nil {
		t.Fatal(err)
	}
	keySession := connect(key.Token)
	list = call(keySession, "list_apps", map[string]any{})
	raw, _ = json.Marshal(list.StructuredContent)
	if list.IsError || bytes.Contains(raw, []byte("private-report")) || !bytes.Contains(raw, []byte("public-report")) {
		t.Fatalf("token visibility: %s", raw)
	}
	deleted := do(t, srv, "DELETE", fmt.Sprintf("/api/tokens/%d", key.ID), otherToken, nil)
	if deleted.Code != http.StatusNoContent && deleted.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", deleted.Code, deleted.Body)
	}
	if _, err := keySession.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_apps", Arguments: map[string]any{}}); err == nil {
		t.Fatal("revoked token still authorized")
	}
	// App membership changes take effect without reconnecting.
	if err := store.GrantAppAccessWithRole(private.Slug, otherID, "viewer"); err != nil {
		t.Fatal(err)
	}
	if call(other, "schedule_status", map[string]any{"slug": private.Slug}).IsError {
		t.Fatal("explicit viewer denied")
	}
	if call(other, "app_mcp_endpoint", map[string]any{"slug": private.Slug}).IsError {
		t.Fatal("explicit viewer denied endpoint")
	}
	if call(other, "call_analytics", args).IsError {
		t.Fatal("granted viewer denied analytical call")
	}
	if err := store.RevokeAppAccess(private.Slug, otherID); err != nil {
		t.Fatal(err)
	}
	if !call(other, "schedule_status", map[string]any{"slug": private.Slug}).IsError {
		t.Fatal("revoked membership still authorized")
	}
	if !call(other, "call_analytics", args).IsError || appCalls.Load() != 3 {
		t.Fatal("revoked viewer reached app")
	}
	scopedApp := connect(scopedDeployToken(t, srv, store, "viewer", []string{private.Slug}))
	list = call(scopedApp, "list_apps", map[string]any{})
	raw, _ = json.Marshal(list.StructuredContent)
	if list.IsError || bytes.Contains(raw, []byte("public-report")) || !bytes.Contains(raw, []byte("private-report")) {
		t.Fatalf("scope intersection: %s", raw)
	}
	if !call(scopedApp, "app_mcp_endpoint", map[string]any{"slug": "public-report"}).IsError {
		t.Fatal("out-of-scope endpoint disclosed")
	}
	snapshot := func(session *mcp.ClientSession, slug string) *mcp.CallToolResult {
		return call(session, "get_report_snapshot", map[string]any{"slug": slug})
	}
	unavailable := func(session *mcp.ClientSession, slug string) {
		t.Helper()
		before := appCalls.Load()
		result := snapshot(session, slug)
		body, _ := json.Marshal(result.StructuredContent)
		if !result.IsError || string(body) != `{"retryable":false,"status":"unavailable"}` || appCalls.Load() != before {
			t.Fatalf("expected terminal result without an upstream call, got %s", body)
		}
	}
	before := appCalls.Load()
	snap := snapshot(own, private.Slug)
	body, _ := json.Marshal(snap.StructuredContent)
	if snap.IsError || string(body) != `{"source":"daily","value":null}` || appCalls.Load() != before+1 {
		t.Fatalf("expected a single snapshot call, got %s", body)
	}
	unavailable(other, private.Slug)
	unavailable(other, "missing")
	unavailable(other, "public-report")
	unavailable(scopedApp, "public-report")
	if _, err := store.CreateDeployment(db.CreateDeploymentParams{AppID: private.ID, Version: "next", BundleDir: pending}); err != nil {
		t.Fatal(err)
	}
	endpoint = call(own, "app_mcp_endpoint", map[string]any{"slug": private.Slug})
	raw, _ = json.Marshal(endpoint.StructuredContent)
	if endpoint.IsError || !bytes.Contains(raw, []byte(`"status":"not_declared"`)) {
		t.Fatalf("new declaration: %s", raw)
	}
	unavailable(own, private.Slug)
	// Use a scoped deployment credential with an explicitly empty allowlist.
	scoped := connect(restrictedEmptyScopeToken(t, srv, store, "admin"))
	list = call(scoped, "list_apps", map[string]any{})
	raw, _ = json.Marshal(list.StructuredContent)
	if list.IsError || !bytes.Contains(raw, []byte(`"total":0`)) {
		t.Fatalf("scope: %s", raw)
	}
	if !call(scoped, "schedule_status", map[string]any{"slug": private.Slug}).IsError {
		t.Fatal("scope denied")
	}
	req, _ := http.NewRequest("POST", host.URL+"/api/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", resp.StatusCode)
	}
	crossOrigin := httptest.NewRequest("POST", "http://shinyhub.example.test/api/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	crossOrigin.Header.Set("Authorization", "Bearer "+token)
	crossOrigin.Header.Set("Origin", "https://other.example.test")
	crossOrigin.Header.Set("Content-Type", "application/json")
	crossOrigin.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, crossOrigin)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin: %d", w.Code)
	}
}
