package main

import (
	"bytes"
	gziplib "compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/api"
	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
	"github.com/rvben/shinyhub/internal/ui"
)

// buildBrandingMux constructs a minimal mux by calling the production
// registerBrandingRoutes function directly. This guarantees the test exercises
// exactly the same route wiring as runServe, not a copy of it.
func buildBrandingMux(t *testing.T, branding config.BrandingConfig) (*http.ServeMux, *db.Store) {
	t.Helper()
	store := dbtest.New(t)

	cfg := &config.Config{
		Auth:     config.AuthConfig{Secret: "test-secret"},
		Storage:  config.StorageConfig{AppsDir: t.TempDir(), AppDataDir: t.TempDir()},
		Branding: branding,
	}
	srv := api.NewStandalone(cfg, store, nil, nil)

	appUserLookup := func(id int64) (*auth.ContextUser, error) {
		u, err := store.GetUserByID(id)
		if err != nil {
			return nil, err
		}
		return &auth.ContextUser{ID: u.ID, Username: u.Username, Role: u.Role}, nil
	}

	mux := http.NewServeMux()
	registerBrandingRoutes(mux, cfg, srv, store, appUserLookup)
	return mux, store
}

// TestBrandingRoutes is the integration test for the branding route wiring.
func TestBrandingRoutes(t *testing.T) {
	// Reference bytes from the real ServeFileFS path, used for byte-identity
	// assertions.
	staticIndex := mustReadStaticIndex(t)

	t.Run("zero_branding_root_byte_identical", func(t *testing.T) {
		mux, _ := buildBrandingMux(t, config.BrandingConfig{})

		// Serve via the mux
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))

		if rr.Code != http.StatusOK {
			t.Fatalf("GET / status = %d, want 200", rr.Code)
		}

		// Byte-identical to the stock shell (ui.ShellHTML): the zero-branding
		// route serves it unchanged and runs it through no branding rewrite.
		body := rr.Body.Bytes()
		if !bytes.Equal(body, staticIndex) {
			t.Errorf("GET / body not byte-identical to ui.ShellHTML() (got %d bytes, want %d bytes)",
				len(body), len(staticIndex))
		}

		if got := rr.Header().Get("Cache-Control"); got != "no-cache" {
			t.Errorf("GET / Cache-Control = %q, want no-cache: the shell names versioned assets and must be revalidated", got)
		}

		// Content-Type must be text/html.
		ct := rr.Header().Get("Content-Type")
		if !strings.HasPrefix(ct, "text/html") {
			t.Errorf("GET / Content-Type = %q, want text/html prefix", ct)
		}

		// Accept-Ranges: bytes is set by http.ServeContent but not by a
		// hand-written w.Write path, so the zero-branding route keeps
		// conditional and range request handling.
		if rr.Header().Get("Accept-Ranges") != "bytes" {
			t.Errorf("GET / missing Accept-Ranges: bytes; ServeContent path may have regressed")
		}
	})

	t.Run("zero_branding_login_serves_spa_shell", func(t *testing.T) {
		mux, _ := buildBrandingMux(t, config.BrandingConfig{})

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", "/login", nil))

		if rr.Code != http.StatusOK {
			t.Fatalf("GET /login status = %d, want 200", rr.Code)
		}

		// The SPA shell must reference the compiled app bundle.
		body := rr.Body.String()
		if !strings.Contains(body, "app.js") {
			t.Error("GET /login body does not contain 'app.js': may not be serving the SPA shell")
		}

		// Accept-Ranges: bytes proves the zero-branding /login route still goes
		// through ServeFileFS, not a hand-written writer.
		if rr.Header().Get("Accept-Ranges") != "bytes" {
			t.Errorf("GET /login missing Accept-Ranges: bytes; ServeFileFS path may have regressed")
		}
	})

	t.Run("favicon_routes_serve_stock_identity", func(t *testing.T) {
		mux, _ := buildBrandingMux(t, config.BrandingConfig{})
		for _, route := range []string{"/favicon.ico", "/app/.shinyhub/favicon.ico"} {
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, route, nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", route, rr.Code)
			}
			if !strings.HasPrefix(rr.Header().Get("Content-Type"), "image/") || rr.Body.Len() == 0 {
				t.Fatalf("GET %s did not serve an image (%q, %d bytes)", route, rr.Header().Get("Content-Type"), rr.Body.Len())
			}
		}
	})

	t.Run("branding_without_favicon_serves_stock_identity", func(t *testing.T) {
		mux, _ := buildBrandingMux(t, config.BrandingConfig{SiteTitle: "Acme Analytics"})
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /favicon.ico status = %d, want 200", rr.Code)
		}
		if !strings.HasPrefix(rr.Header().Get("Content-Type"), "image/") || rr.Body.Len() == 0 {
			t.Fatalf("GET /favicon.ico did not serve the stock image (%q, %d bytes)", rr.Header().Get("Content-Type"), rr.Body.Len())
		}
	})

	t.Run("branding_active_no_landing_root_injects_branding", func(t *testing.T) {
		branding := config.BrandingConfig{SiteTitle: "AcmeCorp"}
		mux, _ := buildBrandingMux(t, branding)

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))

		if rr.Code != http.StatusOK {
			t.Fatalf("GET / status = %d, want 200", rr.Code)
		}

		body := rr.Body.String()
		if !strings.Contains(body, "window.__SHINYHUB_BRANDING__") {
			t.Error("GET / with active branding does not contain window.__SHINYHUB_BRANDING__")
		}
	})

	t.Run("branding_active_with_landing_page_root_returns_landing_bytes", func(t *testing.T) {
		// Create a real landing page file.
		landingContent := []byte("<!DOCTYPE html><html><body>operator landing</body></html>")
		landingPath := filepath.Join(t.TempDir(), "landing.html")
		if err := os.WriteFile(landingPath, landingContent, 0o644); err != nil {
			t.Fatal(err)
		}

		// Since config.Load() resolves LandingPage -> landingFile, we build the
		// config via Load() to get a properly resolved BrandingConfig with a
		// non-empty LandingFile().
		cfg := buildBrandingConfigWithLanding(t, landingPath)
		mux, _ := buildBrandingMux(t, cfg)

		// GET / must return the raw operator file.
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))

		if rr.Code != http.StatusOK {
			t.Fatalf("GET / status = %d, want 200", rr.Code)
		}

		body := rr.Body.Bytes()
		if !bytes.Equal(body, landingContent) {
			t.Errorf("GET / body = %q, want raw landing file bytes %q", body, landingContent)
		}
	})

	t.Run("branding_active_with_landing_page_login_still_spa", func(t *testing.T) {
		landingContent := []byte("<!DOCTYPE html><html><body>operator landing</body></html>")
		landingPath := filepath.Join(t.TempDir(), "landing.html")
		if err := os.WriteFile(landingPath, landingContent, 0o644); err != nil {
			t.Fatal(err)
		}

		cfg := buildBrandingConfigWithLanding(t, landingPath)
		mux, _ := buildBrandingMux(t, cfg)

		// GET /login must still serve the SPA shell, NOT the operator file.
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", "/login", nil))

		if rr.Code != http.StatusOK {
			t.Fatalf("GET /login status = %d, want 200", rr.Code)
		}

		body := rr.Body.Bytes()
		if bytes.Equal(body, landingContent) {
			t.Error("GET /login returned the landing page; it must always serve the SPA shell")
		}
		if !strings.Contains(string(body), "app.js") {
			t.Error("GET /login body does not contain 'app.js': may not be serving the SPA shell")
		}
	})

	t.Run("auto_landing_authenticated_session_serves_shell", func(t *testing.T) {
		landingContent := []byte("<!DOCTYPE html><html><body>operator landing</body></html>")
		landingPath := filepath.Join(t.TempDir(), "landing.html")
		if err := os.WriteFile(landingPath, landingContent, 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := buildBrandingConfigWithLanding(t, landingPath) // default behavior = auto
		mux, store := buildBrandingMux(t, cfg)

		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(brandingSessionCookie(t, store))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("GET / (authed) status = %d, want 200", rr.Code)
		}
		body := rr.Body.Bytes()
		if bytes.Equal(body, landingContent) {
			t.Error("authenticated GET / returned the landing page; auto mode must serve the SPA home to a signed-in user")
		}
		if !strings.Contains(string(body), "app.js") {
			t.Error("authenticated GET / did not serve the SPA shell")
		}
		// An auth-varying root response must never be shared-cached.
		if cc := rr.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
			t.Errorf("Cache-Control = %q, want no-store on the auth-varying root", cc)
		}
		if v := rr.Header().Get("Vary"); !strings.Contains(v, "Cookie") {
			t.Errorf("Vary = %q, want Cookie", v)
		}
	})

	t.Run("auto_landing_anonymous_serves_landing_with_vary", func(t *testing.T) {
		landingContent := []byte("<!DOCTYPE html><html><body>operator landing</body></html>")
		landingPath := filepath.Join(t.TempDir(), "landing.html")
		if err := os.WriteFile(landingPath, landingContent, 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := buildBrandingConfigWithLanding(t, landingPath)
		mux, _ := buildBrandingMux(t, cfg)

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))
		if !bytes.Equal(rr.Body.Bytes(), landingContent) {
			t.Error("anonymous GET / should serve the landing page in auto mode")
		}
		if v := rr.Header().Get("Vary"); !strings.Contains(v, "Cookie") {
			t.Errorf("Vary = %q, want Cookie", v)
		}
	})

	t.Run("landing_behavior_authenticated_still_landing", func(t *testing.T) {
		landingContent := []byte("<!DOCTYPE html><html><body>portal landing</body></html>")
		landingPath := filepath.Join(t.TempDir(), "landing.html")
		if err := os.WriteFile(landingPath, landingContent, 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := buildBrandingConfigWithLandingBehavior(t, landingPath, "landing")
		mux, store := buildBrandingMux(t, cfg)

		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(brandingSessionCookie(t, store))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if !bytes.Equal(rr.Body.Bytes(), landingContent) {
			t.Error("root_behavior=landing must serve the landing page even to a signed-in user")
		}
	})

	t.Run("home_always_serves_spa_shell", func(t *testing.T) {
		landingContent := []byte("<!DOCTYPE html><html><body>operator landing</body></html>")
		landingPath := filepath.Join(t.TempDir(), "landing.html")
		if err := os.WriteFile(landingPath, landingContent, 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := buildBrandingConfigWithLanding(t, landingPath)
		mux, _ := buildBrandingMux(t, cfg)

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", "/home", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /home status = %d, want 200", rr.Code)
		}
		body := rr.Body.Bytes()
		if bytes.Equal(body, landingContent) {
			t.Error("GET /home returned the landing page; it must always serve the SPA shell")
		}
		if !strings.Contains(string(body), "app.js") {
			t.Error("GET /home did not serve the SPA shell")
		}
	})

	t.Run("branding_asset_handler_serves_logo", func(t *testing.T) {
		// Create a logo file in a temp dir.
		assetsDir := t.TempDir()
		logoContent := []byte("<svg>logo</svg>")
		if err := os.WriteFile(filepath.Join(assetsDir, "logo.svg"), logoContent, 0o644); err != nil {
			t.Fatal(err)
		}

		cfg := buildBrandingConfigWithAssets(t, assetsDir)
		mux, _ := buildBrandingMux(t, cfg)

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", "/branding/logo.svg", nil))

		if rr.Code != http.StatusOK {
			t.Fatalf("GET /branding/logo.svg status = %d, want 200", rr.Code)
		}

		body := rr.Body.Bytes()
		if !bytes.Equal(body, logoContent) {
			t.Errorf("GET /branding/logo.svg body = %q, want %q", body, logoContent)
		}
	})

	t.Run("shinyhub_branding_json_returns_200", func(t *testing.T) {
		branding := config.BrandingConfig{SiteTitle: "TestHub"}
		mux, _ := buildBrandingMux(t, branding)

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", "/.shinyhub/branding.json", nil))

		if rr.Code != http.StatusOK {
			t.Fatalf("GET /.shinyhub/branding.json status = %d, want 200", rr.Code)
		}
	})

	t.Run("shinyhub_apps_json_returns_200", func(t *testing.T) {
		mux, _ := buildBrandingMux(t, config.BrandingConfig{})

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", "/.shinyhub/apps.json", nil))

		if rr.Code != http.StatusOK {
			t.Fatalf("GET /.shinyhub/apps.json status = %d, want 200", rr.Code)
		}
	})

	t.Run("spa_ui_routes_serve_shell", func(t *testing.T) {
		mux, _ := buildBrandingMux(t, config.BrandingConfig{})

		paths := []string{
			"/apps/replica-smoke",
			"/apps/replica-smoke/logs",
			"/apps/replica-smoke/settings/general",
			"/apps/replica-smoke/settings/environment",
			"/apps/replica-smoke/settings/resources",
			"/apps/replica-smoke/settings/scaling",
			"/apps/replica-smoke/settings/access",
			"/apps/replica-smoke/settings/privacy",
			"/apps/replica-smoke/schedules/1",
			"/projects/team-dashboards",
			"/projects/team-dashboards/",
			"/identity",
			"/users",
			"/workers",
			"/audit-log",
		}
		for _, path := range paths {
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, httptest.NewRequest("GET", path, nil))

			if rr.Code != http.StatusOK {
				t.Errorf("GET %s status = %d, want 200", path, rr.Code)
				continue
			}
			if !strings.Contains(rr.Body.String(), "app.js") {
				t.Errorf("GET %s body does not contain 'app.js': may not be serving the SPA shell", path)
			}
		}
	})

	t.Run("unknown_paths_404", func(t *testing.T) {
		mux, _ := buildBrandingMux(t, config.BrandingConfig{})

		// /apps (bare, no trailing slash) is excluded: Go's ServeMux issues a
		// 301 redirect to /apps/ when the /apps/ subtree pattern is registered,
		// so it returns 3xx, not 404. The paths below are those that truly reach
		// the catch-all "/" handler (or the spa handler with IsUIPath false) and
		// must return 404.
		paths := []string{
			"/nope",
			"/apps/",
			"/apps/replica-smoke/settings/privacy/extra",
			"/apps/replica-smoke/schedules/not-a-run",
			"/projects/",
			"/projects/INVALID",
			"/projects/team-dashboards/extra",
		}
		for _, path := range paths {
			t.Run(path, func(t *testing.T) {
				rr := httptest.NewRecorder()
				mux.ServeHTTP(rr, httptest.NewRequest("GET", path, nil))

				if rr.Code != http.StatusNotFound {
					t.Errorf("GET %s status = %d, want 404", path, rr.Code)
				}
				// The dashboard serves its own styled not-found page, not Go's
				// plain-text default ("404 page not found").
				ct := rr.Header().Get("Content-Type")
				if !strings.HasPrefix(ct, "text/html") {
					t.Errorf("GET %s Content-Type = %q, want text/html prefix", path, ct)
				}
				body := rr.Body.String()
				if strings.Contains(body, "404 page not found") {
					t.Errorf("GET %s served Go's plain-text 404, want the styled not-found page", path)
				}
				if !strings.Contains(body, "Page not found") {
					t.Errorf("GET %s body does not contain the not-found page heading", path)
				}
			})
		}
	})

	t.Run("dashboard_404_leaves_api_and_app_routes_alone", func(t *testing.T) {
		// registerBrandingRoutes never registers "/api/" or "/app/" itself:
		// those prefixes are registered elsewhere on the same production mux, by
		// runServe. Registering stand-ins here for those two prefixes and
		// confirming they still answer proves that routing unknown dashboard
		// paths to the styled not-found page cannot also intercept them - Go's
		// ServeMux always prefers the more specific "/api/" and "/app/" subtree
		// patterns over the catch-all "/", regardless of what the catch-all does.
		mux, _ := buildBrandingMux(t, config.BrandingConfig{})
		mux.Handle("/api/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTeapot)
			_, _ = w.Write([]byte("api-handler"))
		}))
		mux.Handle("/app/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTeapot)
			_, _ = w.Write([]byte("app-handler"))
		}))

		cases := []struct {
			path string
			body string
		}{
			{"/api/does-not-exist", "api-handler"},
			{"/app/does-not-exist", "app-handler"},
		}
		for _, c := range cases {
			t.Run(c.path, func(t *testing.T) {
				rr := httptest.NewRecorder()
				mux.ServeHTTP(rr, httptest.NewRequest("GET", c.path, nil))
				if rr.Code != http.StatusTeapot {
					t.Fatalf("GET %s status = %d, want %d (the not-found handler intercepted it)", c.path, rr.Code, http.StatusTeapot)
				}
				if rr.Body.String() != c.body {
					t.Errorf("GET %s body = %q, want %q", c.path, rr.Body.String(), c.body)
				}
			})
		}
	})
}

// mustReadStaticIndex returns the stock SPA shell exactly as the zero-branding
// route must serve it: index.html with its assets pointed at the versioned tree
// and its module preloads added (ui.ShellHTML).
func mustReadStaticIndex(t *testing.T) []byte {
	t.Helper()
	shell, err := ui.ShellHTML()
	if err != nil {
		t.Fatalf("mustReadStaticIndex: %v", err)
	}
	return shell
}

// buildBrandingConfigWithLanding creates a BrandingConfig whose LandingFile()
// returns landingPath. Because landingFile is an unexported field populated by
// config.Load(), we use a minimal YAML file and invoke config.Load() to get a
// properly resolved BrandingConfig.
//
// The landing page must be inside assetsDir; config validation requires an
// assets_dir when landing_page is a local file path.
func buildBrandingConfigWithLanding(t *testing.T, landingPath string) config.BrandingConfig {
	t.Helper()
	assetsDir := filepath.Dir(landingPath)
	cfgDir := t.TempDir()
	dbPath := filepath.Join(cfgDir, "shinyhub.db")
	appsDir := filepath.Join(cfgDir, "apps")
	appDataDir := filepath.Join(cfgDir, "appdata")
	// landing_page validation requires assets_dir when the ref is a local path.
	yaml := "auth:\n  secret: test-secret-for-config-load-minimum32\ndatabase:\n  dsn: " + dbPath + "\nstorage:\n  apps_dir: " + appsDir + "\n  app_data_dir: " + appDataDir + "\nbranding:\n  site_title: AcmeCorp\n  assets_dir: " + assetsDir + "\n  landing_page: " + landingPath + "\n"
	cfgPath := filepath.Join(cfgDir, "shinyhub.yaml")
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg.Branding
}

// brandingSessionCookie creates a viewer in store and returns a ShinyHub session
// cookie for it, signed with the secret buildBrandingMux uses ("test-secret").
func brandingSessionCookie(t *testing.T, store *db.Store) *http.Cookie {
	t.Helper()
	if err := store.CreateUser(db.CreateUserParams{Username: "viewer", PasswordHash: "x", Role: "viewer"}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	u, err := store.GetUserByUsername("viewer")
	if err != nil {
		t.Fatalf("get user: %v", err)
	}
	tok, err := auth.IssueJWT(u.ID, u.Username, u.Role, "test-secret")
	if err != nil {
		t.Fatalf("issue jwt: %v", err)
	}
	return &http.Cookie{Name: auth.SessionCookieName, Value: tok}
}

// buildBrandingConfigWithLandingBehavior is buildBrandingConfigWithLanding plus a
// branding.root_behavior value, resolved through config.Load().
func buildBrandingConfigWithLandingBehavior(t *testing.T, landingPath, behavior string) config.BrandingConfig {
	t.Helper()
	assetsDir := filepath.Dir(landingPath)
	cfgDir := t.TempDir()
	dbPath := filepath.Join(cfgDir, "shinyhub.db")
	appsDir := filepath.Join(cfgDir, "apps")
	appDataDir := filepath.Join(cfgDir, "appdata")
	yaml := "auth:\n  secret: test-secret-for-config-load-minimum32\ndatabase:\n  dsn: " + dbPath + "\nstorage:\n  apps_dir: " + appsDir + "\n  app_data_dir: " + appDataDir + "\nbranding:\n  site_title: AcmeCorp\n  assets_dir: " + assetsDir + "\n  landing_page: " + landingPath + "\n  root_behavior: " + behavior + "\n"
	cfgPath := filepath.Join(cfgDir, "shinyhub.yaml")
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg.Branding
}

// buildBrandingConfigWithAssets creates a BrandingConfig with an assets_dir
// pointing to assetsDir, using config.Load() to populate resolvedAssets.
// The logo field is set so that logo.svg gets into the resolved-assets allow-list.
func buildBrandingConfigWithAssets(t *testing.T, assetsDir string) config.BrandingConfig {
	t.Helper()
	cfgDir := t.TempDir()
	dbPath := filepath.Join(cfgDir, "shinyhub.db")
	appsDir := filepath.Join(cfgDir, "apps")
	appDataDir := filepath.Join(cfgDir, "appdata")
	// Set logo to "logo.svg" (relative to assets_dir) so it gets added to
	// resolvedAssets and the /branding/ handler is registered.
	yaml := "auth:\n  secret: test-secret-for-config-load-minimum32\ndatabase:\n  dsn: " + dbPath + "\nstorage:\n  apps_dir: " + appsDir + "\n  app_data_dir: " + appDataDir + "\nbranding:\n  assets_dir: " + assetsDir + "\n  logo: logo.svg\n"
	cfgPath := filepath.Join(cfgDir, "shinyhub.yaml")
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg.Branding
}

// TestShellShareImageFollowsBaseURL drives the production route wiring: a link
// to the dashboard or its login page unfurls with the ShinyHub card at an
// absolute URL once server.base_url names the public address.
func TestShellShareImageFollowsBaseURL(t *testing.T) {
	store := dbtest.New(t)
	cfg := &config.Config{
		Auth:    config.AuthConfig{Secret: "test-secret"},
		Storage: config.StorageConfig{AppsDir: t.TempDir(), AppDataDir: t.TempDir()},
		Server:  config.ServerConfig{BaseURL: "https://apps.example.com/"},
	}
	srv := api.NewStandalone(cfg, store, nil, nil)
	mux := http.NewServeMux()
	registerBrandingRoutes(mux, cfg, srv, store, func(int64) (*auth.ContextUser, error) { return nil, nil })

	want := `<meta property="og:image" content="https://apps.example.com/static/brand/social-card.png" data-stock-share>`
	for _, path := range []string{"/", "/login"} {
		for _, gzip := range []bool{false, true} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if gzip {
				req.Header.Set("Accept-Encoding", "gzip")
			}
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			body := rr.Body.Bytes()
			if gzip {
				zr, err := gziplib.NewReader(bytes.NewReader(body))
				if err != nil {
					t.Fatalf("GET %s (gzip): %v", path, err)
				}
				if body, err = io.ReadAll(zr); err != nil {
					t.Fatal(err)
				}
			}
			if rr.Code != http.StatusOK || !strings.Contains(string(body), want) {
				t.Errorf("GET %s (gzip %t) = %d, want the absolute card URL %s", path, gzip, rr.Code, want)
			}
		}
	}
}
