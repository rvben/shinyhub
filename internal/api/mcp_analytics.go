package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/proxy"
)

// SetAnalyticsHandler connects MCP to the same access and routing chain as app traffic.
func (s *Server) SetAnalyticsHandler(h http.Handler) { s.analyticsHandler.Store(&h) }

// appHandler returns the app traffic chain, or nil before it is installed.
func (s *Server) appHandler() http.Handler {
	if h := s.analyticsHandler.Load(); h != nil {
		return *h
	}
	return nil
}

type analyticsTool struct {
	Slug string `json:"slug" jsonschema:"Application slug from list_app_tools"`
	Tool string `json:"tool" jsonschema:"Analytical tool name from list_app_tools"`
}

type analyticsCall struct {
	Slug      string                     `json:"slug"`
	Tool      string                     `json:"tool"`
	Arguments map[string]json.RawMessage `json:"arguments,omitempty"`
}

func (s *Server) registerAnalyticsCalls(server *mcp.Server, u *auth.ContextUser, annotations *mcp.ToolAnnotations) {
	describe := &mcp.Tool{
		Name:        "describe_app_tool",
		Description: "Read the input schema for one registered analytical tool from list_app_tools.",
		Annotations: annotations,
	}
	mcp.AddTool(server, describe, func(ctx context.Context, _ *mcp.CallToolRequest, in analyticsTool) (*mcp.CallToolResult, any, error) {
		target, err := s.authorizedAnalyticsTarget(u, in.Slug)
		if err != nil {
			return nil, nil, err
		}
		schema, err := target.inputSchema(ctx, u, in.Tool)
		return nil, schema, err
	})
	call := &mcp.Tool{
		Name:        "call_app_tool",
		Description: "Run one published analytical tool from list_app_tools. Use describe_app_tool for its arguments. Returns the app's structured data.",
		Annotations: annotations,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"slug":      map[string]string{"type": "string", "description": "Application slug from list_app_tools"},
				"tool":      map[string]string{"type": "string", "description": "Analytical tool name from list_app_tools"},
				"arguments": map[string]string{"type": "object", "description": "Arguments for the tool, shaped by the schema describe_app_tool returns. Omit when the tool takes none."},
			},
			"required":             []string{"slug", "tool"},
			"additionalProperties": false,
		},
	}
	mcp.AddTool(server, call, func(ctx context.Context, _ *mcp.CallToolRequest, in analyticsCall) (*mcp.CallToolResult, any, error) {
		target, err := s.authorizedAnalyticsTarget(u, in.Slug)
		if err != nil {
			return nil, nil, err
		}
		result, err := target.call(ctx, u, in.Tool, in.Arguments)
		return nil, result, err
	})
	snapshot := &mcp.Tool{
		Name:        "get_report_snapshot",
		Description: "Read a dashboard's published report export in one call. Use the slug from its /app/<slug>/ link. A terminal unavailable result means stop and tell the user the report is unavailable.",
		Annotations: annotations,
	}
	mcp.AddTool(server, snapshot, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpSlugQuery) (*mcp.CallToolResult, any, error) {
		target, err := s.authorizedAnalyticsTarget(u, in.Slug)
		if errors.Is(err, errToolUnavailable) || (err == nil && target.snapshotTool == "") {
			return &mcp.CallToolResult{
				IsError:           true,
				StructuredContent: map[string]any{"status": "unavailable", "retryable": false},
				Content:           []mcp.Content{&mcp.TextContent{Text: "Report unavailable. Stop this lookup and tell the user the report is unavailable."}},
			}, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		result, err := target.call(ctx, u, target.snapshotTool, nil)
		return nil, result, err
	})
}

var errToolUnavailable = errors.New("analytical tool unavailable")

type analyticsTarget struct {
	mcpEndpoint
	app     *db.App
	handler http.Handler
}

// Read permissions and the serving manifest together for each client request.
// The proxy checks the manifest's deployment ID when it selects a worker.
func (s *Server) authorizedAnalyticsTarget(u *auth.ContextUser, slug string) (analyticsTarget, error) {
	app, err := s.loadApp(slug)
	if errors.Is(err, db.ErrNotFound) {
		return analyticsTarget{}, errToolUnavailable
	}
	if err != nil {
		return analyticsTarget{}, errors.New("could not load analytical app")
	}
	ok, err := s.hasExplicitAccess(u, app)
	if err != nil {
		return analyticsTarget{}, errors.New("could not check analytical access")
	}
	if !ok {
		return analyticsTarget{}, errToolUnavailable
	}
	entry, err := s.appMCPEndpoint(app)
	handler := s.appHandler()
	if err != nil || entry.Status == "unavailable" || handler == nil {
		return analyticsTarget{}, errors.New("analytical endpoint temporarily unavailable")
	}
	return analyticsTarget{entry, app, handler}, nil
}

func (t analyticsTarget) call(ctx context.Context, u *auth.ContextUser, name string, args map[string]json.RawMessage) (json.RawMessage, error) {
	if args == nil {
		args = map[string]json.RawMessage{}
	}
	raw, err := t.rpc(ctx, u, name, "tools/call", args)
	if err != nil {
		return nil, err
	}
	var result struct {
		IsError           bool
		StructuredContent json.RawMessage
	}
	if json.Unmarshal(raw, &result) != nil || result.IsError || !isJSONObject(result.StructuredContent) {
		return nil, errors.New("analytical tool failed or returned no structured object")
	}
	return result.StructuredContent, nil
}

func isJSONObject(raw json.RawMessage) bool { return len(raw) > 0 && raw[0] == '{' }

func (t analyticsTarget) rpc(ctx context.Context, u *auth.ContextUser, name, method string, args map[string]json.RawMessage) (json.RawMessage, error) {
	params := map[string]any{}
	if method == "tools/call" {
		params["name"] = name
		params["arguments"] = args
	}
	return t.request(ctx, u, name, method, params)
}

// mcpAppCallTimeout bounds one instance tool call into an app.
const mcpAppCallTimeout = 30 * time.Second

// request sends one JSON-RPC request on behalf of the published tool name.
func (t analyticsTarget) request(ctx context.Context, u *auth.ContextUser, name, method string, params map[string]any) (json.RawMessage, error) {
	if !slices.Contains(t.Tools, name) {
		return nil, errToolUnavailable
	}
	reply, err := appRPC(ctx, t.handler, u, t.app, t.deploymentID, method, params, mcpAppCallTimeout)
	if err != nil {
		return nil, err
	}
	if reply.failed || reply.code != 200 || reply.media != "application/json" {
		return nil, errors.New("analytical endpoint unavailable or response too large")
	}
	result, ok := reply.result()
	if !ok {
		return nil, errors.New("invalid analytical endpoint response")
	}
	return result, nil
}

// inputSchema reads one published tool's input schema from the app's tool
// catalog. The tool can sit on any page that discovery reads.
func (t analyticsTarget) inputSchema(ctx context.Context, u *auth.ContextUser, tool string) (json.RawMessage, error) {
	// One call, one time limit, however many pages it reads.
	ctx, cancel := context.WithTimeout(ctx, mcpAppCallTimeout)
	defer cancel()
	cursor := ""
	for range mcpDiscoveryMaxPages {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := t.request(ctx, u, tool, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var page struct {
			Tools []struct {
				Name        string
				InputSchema json.RawMessage
			}
			NextCursor string
		}
		if json.Unmarshal(raw, &page) != nil {
			break
		}
		for _, listed := range page.Tools {
			if listed.Name == tool && isJSONObject(listed.InputSchema) {
				return listed.InputSchema, nil
			}
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	return nil, errors.New("analytical tool schema unavailable")
}

// appRPCReply is what an app's MCP route answered to one JSON-RPC request.
type appRPCReply struct {
	code   int
	media  string
	header http.Header
	body   []byte
	// failed covers a timeout, an aborted stream and an oversized response.
	failed bool
}

// result returns the JSON-RPC result object of a well-formed success reply.
func (r appRPCReply) result() (json.RawMessage, bool) {
	var msg struct {
		JSONRPC string
		ID      int
		Result  json.RawMessage
		Error   json.RawMessage
	}
	if json.Unmarshal(r.body, &msg) != nil || msg.JSONRPC != "2.0" || msg.ID != 1 || msg.Error != nil || !isJSONObject(msg.Result) {
		return nil, false
	}
	return msg.Result, true
}

// appRPC sends one JSON-RPC request to an app's /mcp route through the same
// access and routing chain as app traffic, pinned to deploymentID so a
// deployment that stopped serving answers 409 instead of another bundle's code.
func appRPC(ctx context.Context, handler http.Handler, u *auth.ContextUser, app *db.App, deploymentID int64, method string, params map[string]any, timeout time.Duration) (appRPCReply, error) {
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil || len(data) > 16384 {
		return appRPCReply{}, errors.New("invalid or oversized analytical request")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ctx = proxy.WithExpectedDeployment(auth.WithUser(ctx, u), app.ID, deploymentID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/app/"+app.Slug+"/mcp", bytes.NewReader(data))
	if err != nil {
		return appRPCReply{}, errors.New("invalid analytical endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	w := &analyticsResponse{header: make(http.Header)}
	// ReverseProxy aborts the HTTP stream on upstream read and downstream write errors.
	func() {
		defer func() {
			if p := recover(); p != nil {
				if p != http.ErrAbortHandler {
					panic(p)
				}
				w.failed = true
			}
		}()
		handler.ServeHTTP(w, req)
	}()
	media, _, _ := mime.ParseMediaType(w.header.Get("Content-Type"))
	return appRPCReply{
		code: w.code, media: media, header: w.header, body: w.body.Bytes(),
		failed: w.failed || ctx.Err() != nil,
	}, nil
}

type analyticsResponse struct {
	header http.Header
	body   bytes.Buffer
	code   int
	failed bool
}

func (w *analyticsResponse) Header() http.Header { return w.header }
func (w *analyticsResponse) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}
func (w *analyticsResponse) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if w.failed || len(p) > (1<<20)-w.body.Len() {
		w.failed = true
		return 0, io.ErrShortBuffer
	}
	return w.body.Write(p)
}
