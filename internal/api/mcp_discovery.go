package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/proxy"
)

const (
	mcpDiscoveryInterval = 30 * time.Second
	mcpDiscoveryTimeout  = 10 * time.Second
	// A probe is app traffic: it resets the app's idle timer. The cap keeps a
	// route that never gives a definite answer from holding its app awake.
	mcpDiscoveryAttempts = 5
	// The limits a manifest's mcp_tools and mcp_tool_descriptions obey.
	mcpDiscoveryMaxTools       = 32
	mcpDiscoveryMaxPages       = 8
	mcpDiscoveryMaxDescription = 2000
)

var mcpDiscoveredToolName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// mcpDiscoveryUser passes the probe through the app access chain. It exists
// only in the request context and can never sign in. The app never sees it:
// the probe is a platform probe, which carries no identity headers, so an app
// whose catalog depends on who asks is not published automatically.
var mcpDiscoveryUser = &auth.ContextUser{Username: "__mcp_discovery__", Role: string(auth.RoleAdmin)}

type mcpProbeOutcome int

const (
	// mcpProbeRetry: no definite answer yet (starting, saturated, timed out,
	// rejected by the platform before reaching the app, or an error the app
	// may not repeat).
	mcpProbeRetry mcpProbeOutcome = iota
	mcpProbeAbsent
	mcpProbeDiscovered
)

// mcpListedTool is one entry of a tools/list page, before selection.
type mcpListedTool struct {
	Name        string
	Description string
	ReadOnly    bool
}

// UnmarshalJSON reads the members by their exact protocol names. Struct
// decoding would also accept other spellings, and a tool is published on the
// strength of its readOnlyHint.
func (t *mcpListedTool) UnmarshalJSON(data []byte) error {
	var members, annotations map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	*t = mcpListedTool{}
	// A member of the wrong type leaves its field empty and the tool unpublished.
	_ = json.Unmarshal(members["name"], &t.Name)
	_ = json.Unmarshal(members["description"], &t.Description)
	_ = json.Unmarshal(members["annotations"], &annotations)
	t.ReadOnly = string(annotations["readOnlyHint"]) == "true"
	return nil
}

// readMCPToolsPage reads one tools/list reply. Absent means the app
// definitely serves no MCP tool catalog at this route.
func readMCPToolsPage(reply appRPCReply) (outcome mcpProbeOutcome, tools []mcpListedTool, nextCursor string) {
	// A platform rejection (unknown slug, not ready, at capacity) never
	// reached the app, whatever its status code.
	if reply.failed || reply.header.Get("X-Shinyhub-Reject") != "" {
		return mcpProbeRetry, nil, ""
	}
	switch {
	case reply.code == http.StatusNotFound || reply.code == http.StatusMethodNotAllowed:
		return mcpProbeAbsent, nil, ""
	case reply.code != http.StatusOK:
		return mcpProbeRetry, nil, ""
	case reply.media != "application/json":
		return mcpProbeAbsent, nil, ""
	}
	// A body that is not JSON at all can be a reply cut short; valid JSON that
	// is no JSON-RPC message is another kind of route. Members are read by
	// their exact names, as in mcpListedTool.
	if !json.Valid(reply.body) {
		return mcpProbeRetry, nil, ""
	}
	// Values are compared once decoded, so an escaped or differently written
	// spelling of the same string or number reads the same.
	var msg map[string]json.RawMessage
	var version string
	if json.Unmarshal(reply.body, &msg) != nil || json.Unmarshal(msg["jsonrpc"], &version) != nil || version != "2.0" {
		return mcpProbeAbsent, nil, ""
	}
	if msg["error"] != nil {
		// Method not found is the route saying it has no catalog. Any other
		// error can be a server that is still starting up.
		var rpcErr map[string]json.RawMessage
		var code float64
		if json.Unmarshal(msg["error"], &rpcErr) == nil && json.Unmarshal(rpcErr["code"], &code) == nil && code == -32601 {
			return mcpProbeAbsent, nil, ""
		}
		return mcpProbeRetry, nil, ""
	}
	// A result without a tools array is not an answer to tools/list, so it
	// settles nothing.
	var page map[string]json.RawMessage
	if json.Unmarshal(msg["result"], &page) != nil || page["tools"] == nil ||
		json.Unmarshal(page["tools"], &tools) != nil || tools == nil {
		return mcpProbeRetry, nil, ""
	}
	if raw := page["nextCursor"]; raw != nil && json.Unmarshal(raw, &nextCursor) != nil {
		return mcpProbeRetry, nil, ""
	}
	return mcpProbeDiscovered, tools, nextCursor
}

// selectMCPTools keeps the tools to publish. Only tools the app itself marks
// read-only are kept: a client is told every published tool is read-only, so
// anything else stays private.
func selectMCPTools(listed []mcpListedTool) []db.MCPDiscoveredTool {
	// A call names a tool and nothing else, so a name that is listed more than
	// once is published only if every entry under it is read-only.
	writes := make(map[string]bool)
	for _, tool := range listed {
		if !tool.ReadOnly {
			writes[tool.Name] = true
		}
	}
	seen := make(map[string]bool, len(listed))
	tools := make([]db.MCPDiscoveredTool, 0, len(listed))
	for _, tool := range listed {
		if writes[tool.Name] || seen[tool.Name] || !mcpDiscoveredToolName.MatchString(tool.Name) {
			continue
		}
		seen[tool.Name] = true
		if len(tool.Description) > mcpDiscoveryMaxDescription {
			tool.Description = ""
		}
		tools = append(tools, db.MCPDiscoveredTool{Name: tool.Name, Description: tool.Description})
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	if len(tools) > mcpDiscoveryMaxTools {
		tools = tools[:mcpDiscoveryMaxTools]
	}
	return tools
}

// classifyMCPDiscovery turns a single-page tools/list reply into the tools to
// publish.
func classifyMCPDiscovery(reply appRPCReply) (mcpProbeOutcome, []db.MCPDiscoveredTool) {
	outcome, listed, _ := readMCPToolsPage(reply)
	if outcome != mcpProbeDiscovered {
		return outcome, nil
	}
	return outcome, selectMCPTools(listed)
}

type mcpProbeState struct {
	slug     string
	attempts int
	next     time.Time
	// done: answered, governed by its manifest, or given up on.
	done bool
}

// mcpDiscoverer remembers, for the life of the process, which serving
// deployments need no further attention and when to retry the others.
type mcpDiscoverer struct {
	// running reports whether an app has backends now. Discovery only ever
	// asks an app that is already up; it never starts one.
	running func(slug string) bool
	// mu serializes sweeps: two ownership terms can overlap for a moment.
	mu     sync.Mutex
	states map[int64]*mcpProbeState
}

// RunMCPToolDiscovery asks each running app, once per deployment, which
// read-only tools its MCP route offers and stores the answer for
// appMCPEndpoint. It returns at once unless server.mcp_auto_publish is on.
func (s *Server) RunMCPToolDiscovery(ctx context.Context, interval time.Duration) {
	if !s.cfg.Server.MCPAutoPublish || !s.cfg.Server.MCPEnabled() || s.proxy == nil {
		return
	}
	if interval <= 0 {
		interval = mcpDiscoveryInterval
	}
	// One discoverer for the life of the process: an ownership term that ends
	// and starts again must not hand a failing route new attempts.
	s.mcpDiscoveryMu.Lock()
	if s.mcpDiscovery == nil {
		s.mcpDiscovery = &mcpDiscoverer{running: s.proxy.HasRunningBackends, states: map[int64]*mcpProbeState{}}
	}
	d := s.mcpDiscovery
	s.mcpDiscoveryMu.Unlock()
	s.discoverMCPTools(ctx, d, interval, time.Now())
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.discoverMCPTools(ctx, d, interval, now)
		}
	}
}

func (s *Server) discoverMCPTools(ctx context.Context, d *mcpDiscoverer, interval time.Duration, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// The app handler is installed after the owner loops start.
	if s.appHandler() == nil {
		return
	}
	apps, err := s.store.ListAppsLean(0, 0)
	if err != nil {
		slog.Warn("mcp discovery: list apps", "err", err)
		return
	}
	exists := make(map[string]bool, len(apps))
	serving := make(map[string]int64)
	for _, app := range apps {
		if ctx.Err() != nil {
			return
		}
		exists[app.Slug] = true
		if !d.running(app.Slug) {
			continue
		}
		dep, err := s.store.GetServingDeployment(app.ID)
		if err != nil || dep.Status != db.DeploymentSucceeded {
			continue
		}
		serving[app.Slug] = dep.ID
		state := d.states[dep.ID]
		if state == nil {
			state = &mcpProbeState{slug: app.Slug}
			d.states[dep.ID] = state
		}
		if state.done || now.Before(state.next) {
			continue
		}
		done, err := s.discoverDeployment(ctx, app, dep)
		if done {
			state.done = true
			continue
		}
		state.attempts++
		if state.attempts >= mcpDiscoveryAttempts {
			slog.Warn("mcp discovery: no definite answer; the app's tools stay unpublished until it is redeployed or the server restarts",
				"slug", app.Slug, "deployment_id", dep.ID, "attempts", state.attempts, "err", err)
			state.done = true
			continue
		}
		state.next = now.Add(interval << state.attempts)
	}
	// Forget a deployment once its app is gone or serves another one, so the
	// map does not grow with every deploy. An app that merely stopped running
	// keeps its state: hibernating must not hand a failing route new attempts.
	for id, state := range d.states {
		if current, running := serving[state.slug]; !exists[state.slug] || (running && current != id) {
			delete(d.states, id)
		}
	}
}

// discoverDeployment reports whether the deployment needs no further probing:
// its answer is stored, or its manifest decides on its own. The error only
// explains a false result.
func (s *Server) discoverDeployment(ctx context.Context, app *db.App, dep *db.Deployment) (bool, error) {
	if _, err := s.store.GetMCPDiscovery(dep.ID); err == nil {
		return true, nil
	} else if !errors.Is(err, db.ErrNotFound) {
		return false, err
	}
	manifest, ok := servingManifest(dep)
	if !ok {
		return false, errors.New("serving bundle manifest unreadable")
	}
	if manifestGovernsMCP(manifest) {
		return true, nil
	}
	// Follow the catalog's pages; one that never ends is cut off, and what
	// was read up to there is published.
	var listed []mcpListedTool
	status, cursor := db.MCPDiscoveryDiscovered, ""
	for page := 0; page < mcpDiscoveryMaxPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		reply, err := appRPC(proxy.WithPlatformProbe(ctx), s.appHandler(), mcpDiscoveryUser, app, dep.ID, "tools/list", params, mcpDiscoveryTimeout)
		if err != nil {
			return false, err
		}
		outcome, tools, next := readMCPToolsPage(reply)
		if outcome == mcpProbeRetry || (outcome == mcpProbeAbsent && page > 0) {
			return false, errors.New("no definite answer from the app's MCP route")
		}
		if outcome == mcpProbeAbsent {
			status = db.MCPDiscoveryAbsent
			break
		}
		listed = append(listed, tools...)
		if cursor = next; cursor == "" {
			break
		}
	}
	if cursor != "" {
		slog.Warn("mcp discovery: tool catalog has more pages than are read; later tools are not published",
			"slug", app.Slug, "deployment_id", dep.ID, "pages", mcpDiscoveryMaxPages)
	}
	tools := selectMCPTools(listed)
	if err := s.store.RecordMCPDiscovery(dep.ID, status, tools); err != nil {
		return false, err
	}
	if len(tools) > 0 {
		names := make([]string, len(tools))
		for i, tool := range tools {
			names[i] = tool.Name
		}
		slog.Info("mcp discovery: publishing tools the app registered", "slug", app.Slug, "deployment_id", dep.ID, "tools", names)
	}
	return true, nil
}
