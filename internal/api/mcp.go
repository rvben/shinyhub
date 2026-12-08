package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/deploy"
)

type mcpApp struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Path        string `json:"path"`
}

type mcpAppPage struct {
	Items  []mcpApp `json:"items"`
	Total  int      `json:"total"`
	Limit  int      `json:"limit"`
	Offset int      `json:"offset"`
}

type mcpAppQuery struct {
	Limit  int `json:"limit,omitempty" jsonschema:"Maximum apps to return (default 25, maximum 100)"`
	Offset int `json:"offset,omitempty" jsonschema:"Number of apps to skip"`
}

type mcpAnalyticsApp struct {
	HasReportSnapshot bool              `json:"has_report_snapshot,omitempty"`
	Slug              string            `json:"slug"`
	Name              string            `json:"name"`
	Tools             []string          `json:"tools"`
	Descriptions      map[string]string `json:"descriptions,omitempty"`
}

type mcpAnalyticsPage struct {
	Apps       []mcpAnalyticsApp `json:"apps"`
	NextOffset *int              `json:"next_offset"`
}

type mcpSlugQuery struct {
	Slug string `json:"slug" jsonschema:"Application slug"`
}

type mcpSchedule struct {
	Name          string     `json:"name"`
	Enabled       bool       `json:"enabled"`
	LastRunStatus *string    `json:"last_run_status"`
	LastRunAt     *time.Time `json:"last_run_at"`
	LastSuccessAt *time.Time `json:"last_success_at"`
}

type mcpSchedulePage struct {
	Schedules []mcpSchedule `json:"schedules"`
}

type mcpEndpoint struct {
	deploymentID int64
	snapshotTool string
	Status       string            `json:"status"`
	Endpoint     *string           `json:"endpoint"`
	Tools        []string          `json:"tools"`
	Descriptions map[string]string `json:"descriptions,omitempty"`
}

// servingManifest reads the manifest of a deployment's bundle. ok is false
// when the bundle or its manifest cannot be read, which establishes nothing
// about the app; a nil manifest with ok true means the bundle has none.
func servingManifest(dep *db.Deployment) (manifest *deploy.Manifest, ok bool) {
	root, err := os.OpenRoot(dep.BundleDir)
	if err != nil {
		return nil, false
	}
	defer root.Close()
	info, err := root.Lstat(deploy.ManifestFilename)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, false
	}
	f, err := root.Open(deploy.ManifestFilename)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return nil, false
	}
	manifest, err = deploy.ParseManifest(data)
	if err != nil {
		return nil, false
	}
	return manifest, true
}

// manifestGovernsMCP reports whether the manifest alone decides what the app
// publishes: it wrote an mcp_tools list (an empty one publishes nothing), or
// it wrote mcp = false. Automatic publication never adds to or overrides
// either.
func manifestGovernsMCP(manifest *deploy.Manifest) bool {
	return manifest != nil && (manifest.App.MCPOptOut || manifest.App.MCPToolsListed)
}

// appMCPEndpoint reports what the serving deployment publishes, from its
// bundle and the stored answer of its MCP route. It never contacts the app.
// A missing or unreadable bundle cannot establish that an app has opted out.
func (s *Server) appMCPEndpoint(app *db.App) (mcpEndpoint, error) {
	unavailable := mcpEndpoint{Status: "unavailable"}
	dep, err := s.store.GetServingDeployment(app.ID)
	if errors.Is(err, db.ErrNotFound) {
		return unavailable, nil
	}
	if err != nil {
		return unavailable, err
	}
	if dep.Status != db.DeploymentSucceeded {
		return unavailable, nil
	}
	manifest, ok := servingManifest(dep)
	if !ok {
		return unavailable, nil
	}
	endpoint := s.cfg.Server.AppOrigin + "/app/" + app.Slug + "/mcp"
	if s.cfg.Server.MCPAutoPublish && !manifestGovernsMCP(manifest) {
		found, err := s.store.GetMCPDiscovery(dep.ID)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return unavailable, err
		}
		if err == nil && len(found.Tools) > 0 {
			out := mcpEndpoint{deploymentID: dep.ID, Status: "discovered", Endpoint: &endpoint, Tools: make([]string, 0, len(found.Tools))}
			for _, tool := range found.Tools {
				out.Tools = append(out.Tools, tool.Name)
				if tool.Description != "" {
					if out.Descriptions == nil {
						out.Descriptions = make(map[string]string)
					}
					out.Descriptions[tool.Name] = tool.Description
				}
			}
			return out, nil
		}
	}
	if manifest == nil || !manifest.App.MCP {
		return mcpEndpoint{Status: "not_declared"}, nil
	}
	return mcpEndpoint{
		deploymentID: dep.ID,
		snapshotTool: manifest.App.MCPSnapshotTool,
		Status:       "declared",
		Endpoint:     &endpoint,
		Tools:        append([]string{}, manifest.App.MCPTools...),
		Descriptions: manifest.App.MCPToolDescriptions,
	}, nil
}

func (s *Server) mcpHandler() http.Handler {
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		// The authenticated caller is bound to this request, never a retained
		// MCP session. Every call passes the platform authentication middleware.
		u := auth.UserFromContext(r.Context())
		server := mcp.NewServer(&mcp.Implementation{Name: "shinyhub", Version: "1"}, nil)
		closed := false
		annotations := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &closed, DestructiveHint: &closed, IdempotentHint: true}
		mcp.AddTool(server, &mcp.Tool{Name: "list_apps", Description: "List applications visible to the authenticated caller. Paths are relative to the application origin unless an explicit application origin is configured.", Annotations: annotations},
			func(ctx context.Context, _ *mcp.CallToolRequest, in mcpAppQuery) (*mcp.CallToolResult, mcpAppPage, error) {
				limit := in.Limit
				if limit == 0 {
					limit = 25
				}
				if limit < 1 || limit > 100 || in.Offset < 0 {
					return nil, mcpAppPage{}, errors.New("limit must be 1 to 100 and offset nonnegative")
				}
				apps, total, err := s.listVisibleApps(u, limit, in.Offset)
				if err != nil {
					slog.ErrorContext(ctx, "MCP app listing failed", "error", err)
					return nil, mcpAppPage{}, errors.New("could not list apps")
				}
				page := mcpAppPage{Items: make([]mcpApp, 0, len(apps)), Total: total, Limit: limit, Offset: in.Offset}
				for _, app := range apps {
					page.Items = append(page.Items, mcpApp{Slug: app.Slug, Name: app.Name, Description: app.Description, Path: s.cfg.Server.AppOrigin + "/app/" + app.Slug + "/"})
				}
				return nil, page, nil
			})
		mcp.AddTool(server, &mcp.Tool{Name: "list_app_tools", Description: "Discover analytical tools published by apps you have access to. Follow next_offset until null, even if apps is empty.", Annotations: annotations},
			func(ctx context.Context, _ *mcp.CallToolRequest, in mcpAppQuery) (*mcp.CallToolResult, mcpAnalyticsPage, error) {
				limit := in.Limit
				if limit == 0 {
					limit = 25
				}
				if limit < 1 || limit > 100 || in.Offset < 0 {
					return nil, mcpAnalyticsPage{}, errors.New("limit must be 1 to 100 and offset nonnegative")
				}
				apps, total, err := s.listVisibleApps(u, limit, in.Offset)
				if err != nil {
					return nil, mcpAnalyticsPage{}, errors.New("could not list apps")
				}
				page := mcpAnalyticsPage{Apps: make([]mcpAnalyticsApp, 0, len(apps))}
				for _, app := range apps {
					explicit, err := s.hasExplicitAccess(u, app)
					if err != nil {
						return nil, mcpAnalyticsPage{}, errors.New("could not check analytical tool access")
					}
					if !explicit {
						continue
					}
					entry, err := s.appMCPEndpoint(app)
					if err != nil {
						return nil, mcpAnalyticsPage{}, errors.New("could not inspect serving bundle")
					}
					if len(entry.Tools) == 0 {
						continue
					}
					page.Apps = append(page.Apps, mcpAnalyticsApp{
						Slug: app.Slug, Name: app.Name,
						Tools: entry.Tools, Descriptions: entry.Descriptions,
						HasReportSnapshot: entry.snapshotTool != "",
					})
				}
				if len(apps) > 0 && in.Offset < total-len(apps) {
					next := in.Offset + len(apps)
					page.NextOffset = &next
				}
				return nil, page, nil
			})
		mcp.AddTool(server, &mcp.Tool{Name: "schedule_status", Description: "Read schedule execution timestamps and status for an app with explicit access. Job success is not evidence of fresh source data.", Annotations: annotations},
			func(ctx context.Context, _ *mcp.CallToolRequest, in mcpSlugQuery) (*mcp.CallToolResult, mcpSchedulePage, error) {
				app, err := s.loadApp(in.Slug)
				if errors.Is(err, db.ErrNotFound) {
					return nil, mcpSchedulePage{}, errors.New("app not found")
				}
				if err != nil {
					return nil, mcpSchedulePage{}, errors.New("could not load app")
				}
				ok, err := s.hasExplicitAccess(u, app)
				if err != nil {
					return nil, mcpSchedulePage{}, errors.New("could not check app access")
				}
				if !ok {
					return nil, mcpSchedulePage{}, errors.New("app not found")
				}
				rows, err := s.store.ScheduleFreshnessByApp(app.ID)
				if err != nil {
					return nil, mcpSchedulePage{}, errors.New("could not load schedules")
				}
				out := mcpSchedulePage{Schedules: make([]mcpSchedule, 0, len(rows))}
				for _, row := range rows {
					var status *string
					if row.LastRunStatus != "" {
						status = &row.LastRunStatus
					}
					out.Schedules = append(out.Schedules, mcpSchedule{Name: row.Name, Enabled: row.Enabled, LastRunStatus: status, LastRunAt: row.LastRunAt, LastSuccessAt: row.LastSuccessAt})
				}
				return nil, out, nil
			})
		mcp.AddTool(server, &mcp.Tool{Name: "app_mcp_endpoint", Description: "Discover the MCP endpoint an app serves and the tools it publishes. Endpoint availability and tool permissions are controlled by the app.", Annotations: annotations},
			func(ctx context.Context, _ *mcp.CallToolRequest, in mcpSlugQuery) (*mcp.CallToolResult, mcpEndpoint, error) {
				app, err := s.loadApp(in.Slug)
				if errors.Is(err, db.ErrNotFound) {
					return nil, mcpEndpoint{}, errors.New("app not found")
				}
				if err != nil {
					return nil, mcpEndpoint{}, errors.New("could not load app")
				}
				ok, err := s.canViewApp(u, app)
				if err != nil {
					return nil, mcpEndpoint{}, errors.New("could not check app access")
				}
				if !ok {
					return nil, mcpEndpoint{}, errors.New("app not found")
				}
				out, err := s.appMCPEndpoint(app)
				if err != nil {
					return nil, mcpEndpoint{}, errors.New("could not inspect serving bundle")
				}
				explicit, err := s.hasExplicitAccess(u, app)
				if err != nil {
					return nil, mcpEndpoint{}, errors.New("could not check analytical tool access")
				}
				if !explicit {
					out.Tools = nil
					out.Descriptions = nil
				}
				return nil, out, nil
			})
		s.registerAnalyticsCalls(server, u, annotations)
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	protected := http.NewCrossOriginProtection().Handler(h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth.UserFromContext(r.Context()) == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16384)
		protected.ServeHTTP(w, r)
	})
}
