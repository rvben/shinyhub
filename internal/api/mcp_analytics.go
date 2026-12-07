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
func (s *Server) SetAnalyticsHandler(h http.Handler) { s.analyticsHandler = h }

type analyticsTool struct {
	Slug string `json:"slug" jsonschema:"Application slug from list_analytics"`
	Tool string `json:"tool" jsonschema:"Analytical tool name from list_analytics"`
}

type analyticsCall struct {
	Slug      string                     `json:"slug"`
	Tool      string                     `json:"tool"`
	Arguments map[string]json.RawMessage `json:"arguments,omitempty"`
}

func (s *Server) registerAnalyticsCalls(server *mcp.Server, u *auth.ContextUser, annotations *mcp.ToolAnnotations) {
	describe := &mcp.Tool{
		Name:        "describe_analytics",
		Description: "Read the input schema for one registered analytical tool from list_analytics.",
		Annotations: annotations,
	}
	mcp.AddTool(server, describe, func(ctx context.Context, _ *mcp.CallToolRequest, in analyticsTool) (*mcp.CallToolResult, any, error) {
		target, err := s.authorizedAnalyticsTarget(u, in.Slug)
		if err != nil {
			return nil, nil, err
		}
		raw, err := target.rpc(ctx, u, in.Tool, "tools/list", nil)
		if err != nil {
			return nil, nil, err
		}
		var page struct {
			Tools []struct {
				Name        string
				InputSchema json.RawMessage
			}
		}
		if json.Unmarshal(raw, &page) == nil {
			for _, t := range page.Tools {
				if t.Name == in.Tool && isJSONObject(t.InputSchema) {
					return nil, t.InputSchema, nil
				}
			}
		}
		return nil, nil, errors.New("analytical tool schema unavailable")
	})
	call := &mcp.Tool{
		Name:        "call_analytics",
		Description: "Run one explicitly published analytical tool from list_analytics. Use describe_analytics for its arguments. Returns the app's structured data.",
		Annotations: annotations,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"slug":      map[string]string{"type": "string", "description": "Application slug from list_analytics"},
				"tool":      map[string]string{"type": "string", "description": "Analytical tool name from list_analytics"},
				"arguments": map[string]string{"type": "object", "description": "Arguments for the tool, shaped by the schema describe_analytics returns. Omit when the tool takes none."},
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
	if err != nil || entry.Status == "unavailable" || s.analyticsHandler == nil {
		return analyticsTarget{}, errors.New("analytical endpoint temporarily unavailable")
	}
	return analyticsTarget{entry, app, s.analyticsHandler}, nil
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
	if !slices.Contains(t.Tools, name) {
		return nil, errToolUnavailable
	}
	params := map[string]any{}
	if method == "tools/call" {
		params["name"] = name
		params["arguments"] = args
	}
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil || len(data) > 16384 {
		return nil, errors.New("invalid or oversized analytical request")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ctx = proxy.WithExpectedDeployment(auth.WithUser(ctx, u), t.app.ID, t.deploymentID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/app/"+t.app.Slug+"/mcp", bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("invalid analytical endpoint")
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
		t.handler.ServeHTTP(w, req)
	}()
	media, _, _ := mime.ParseMediaType(w.header.Get("Content-Type"))
	if w.failed || ctx.Err() != nil || w.code != 200 || media != "application/json" {
		return nil, errors.New("analytical endpoint unavailable or response too large")
	}
	var msg struct {
		JSONRPC string
		ID      int
		Result  json.RawMessage
		Error   json.RawMessage
	}
	if json.Unmarshal(w.body.Bytes(), &msg) != nil || msg.JSONRPC != "2.0" || msg.ID != 1 || msg.Error != nil || !isJSONObject(msg.Result) {
		return nil, errors.New("invalid analytical endpoint response")
	}
	return msg.Result, nil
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
