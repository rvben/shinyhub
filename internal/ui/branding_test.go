package ui_test

import (
	"bytes"
	"image/png"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/ui"
)

func TestFaviconHandler(t *testing.T) {
	t.Run("stock", func(t *testing.T) {
		rr := httptest.NewRecorder()
		ui.FaviconHandler(config.BrandingConfig{}).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
		if rr.Code != http.StatusOK || !strings.HasPrefix(rr.Header().Get("Content-Type"), "image/") || rr.Body.Len() == 0 {
			t.Fatalf("stock favicon = %d %q %d bytes", rr.Code, rr.Header().Get("Content-Type"), rr.Body.Len())
		}
	})

	t.Run("remote branding", func(t *testing.T) {
		rr := httptest.NewRecorder()
		ui.FaviconHandler(config.BrandingConfig{Favicon: "https://cdn.example.com/acme.ico"}).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
		if rr.Code != http.StatusTemporaryRedirect || rr.Header().Get("Location") != "https://cdn.example.com/acme.ico" {
			t.Fatalf("remote favicon = %d %q", rr.Code, rr.Header().Get("Location"))
		}
	})

	t.Run("branded identity without override falls back to stock", func(t *testing.T) {
		rr := httptest.NewRecorder()
		ui.FaviconHandler(config.BrandingConfig{SiteTitle: "Acme", Logo: "acme.svg"}).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
		if rr.Code != http.StatusOK || !strings.HasPrefix(rr.Header().Get("Content-Type"), "image/") || rr.Body.Len() == 0 {
			t.Fatalf("stock fallback = %d %q %d bytes", rr.Code, rr.Header().Get("Content-Type"), rr.Body.Len())
		}
	})
}

func TestPublicBrandingMapsResolvedURLs(t *testing.T) {
	b := config.BrandingConfig{
		SiteTitle: "Acme", Logo: "logo.svg",
		Theme:       config.ThemeConfig{PrimaryColor: "#0a7d8c"},
		FooterLinks: []config.FooterLink{{Label: "S", URL: "https://e.com"}},
	}
	p := ui.PublicBranding(b, map[string]string{"logo.svg": "/abs/logo.svg"})
	if p.SiteTitle != "Acme" || p.PrimaryColor != "#0a7d8c" {
		t.Fatalf("scalars wrong: %+v", p)
	}
	if p.Logo != "/branding/logo.svg" {
		t.Fatalf("local logo must map to /branding/<base>, got %q", p.Logo)
	}
	if len(p.FooterLinks) != 1 || p.FooterLinks[0].URL != "https://e.com" {
		t.Fatalf("footer links wrong: %+v", p.FooterLinks)
	}

	pURL := ui.PublicBranding(config.BrandingConfig{Logo: "https://cdn/x.svg"}, nil)
	if pURL.Logo != "https://cdn/x.svg" {
		t.Fatalf("URL logo must pass through, got %q", pURL.Logo)
	}

	pUpper := ui.PublicBranding(config.BrandingConfig{Logo: "HTTPS://cdn/x.svg"}, nil)
	if pUpper.Logo != "HTTPS://cdn/x.svg" {
		t.Fatalf("uppercase-scheme URL must pass through preserving case, got %q", pUpper.Logo)
	}
}

// TestImageSources covers the CSP allowance for remotely-hosted branding
// images. `logo`/`favicon` accept an absolute http(s) URL, but the control-plane
// CSP is `img-src 'self' data:`, so without this the browser blocks the
// operator's logo and the front door renders a broken lockup.
func TestImageSources(t *testing.T) {
	// Local assets are served same-origin from /branding/, already covered by
	// 'self' - no widening at all.
	local := ui.PublicBranding(config.BrandingConfig{Logo: "logo.svg", Favicon: "fav.ico"},
		map[string]string{"logo.svg": "/abs/logo.svg", "fav.ico": "/abs/fav.ico"})
	if got := ui.ImageSources(local); len(got) != 0 {
		t.Fatalf("local assets must not widen img-src, got %v", got)
	}

	// A remote logo contributes its origin, not the full URL: CDNs redirect, and
	// a CSP path source would then fail to match.
	remote := ui.PublicBranding(config.BrandingConfig{Logo: "https://cdn.example.com/a/logo.svg"}, nil)
	if got := ui.ImageSources(remote); len(got) != 1 || got[0] != "https://cdn.example.com" {
		t.Fatalf("remote logo must contribute its origin, got %v", got)
	}

	// Two assets on one host collapse to a single source.
	same := ui.PublicBranding(config.BrandingConfig{
		Logo:    "https://cdn.example.com/logo.svg",
		Favicon: "https://cdn.example.com/fav.ico",
	}, nil)
	if got := ui.ImageSources(same); len(got) != 1 || got[0] != "https://cdn.example.com" {
		t.Fatalf("shared origin must be listed once, got %v", got)
	}

	// Distinct hosts, an explicit port, and an uppercase scheme all normalise.
	multi := ui.PublicBranding(config.BrandingConfig{
		Logo:    "HTTPS://Cdn.Example.com:8443/logo.svg",
		Favicon: "http://assets.example.org/fav.ico",
	}, nil)
	got := ui.ImageSources(multi)
	if len(got) != 2 || got[0] != "https://cdn.example.com:8443" || got[1] != "http://assets.example.org" {
		t.Fatalf("origins must be lowercased, port-preserving and deduped, got %v", got)
	}
}

func TestRenderIndexInjectsHeadAndEscapesScript(t *testing.T) {
	raw := []byte("<html><head><title>ShinyHub</title></head><body>X</body></html>")
	b := config.BrandingConfig{SiteTitle: `Acme</script><script>alert(1)</script>`}
	out, err := ui.RenderIndex(raw, ui.PublicBranding(b, nil))
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "<title>Acme") {
		t.Fatalf("title not injected: %s", s)
	}
	if strings.Contains(s, "<script>alert(1)</script>") {
		t.Fatalf("inline branding JSON not escaped against </script> breakout: %s", s)
	}
	if !strings.Contains(s, "window.__SHINYHUB_BRANDING__") {
		t.Fatalf("inline branding object missing: %s", s)
	}
	// json.Marshal escapes < to <; verify the six-character sequence
	// backslash+u003c appears in the output so </script> cannot break out of
	// the inline JSON block.
	if !strings.Contains(s, "\\u003c") {
		t.Fatalf("inline branding JSON must unicode-escape '<' as \\u003c, got: %s", s)
	}

	// $0-regression: ReplaceAllLiteral must not expand $0 back to the original
	// match, which would leave the old title in place.
	raw2 := []byte("<html><head><title>ShinyHub</title></head><body>X</body></html>")
	out2, err := ui.RenderIndex(raw2, ui.PublicBranding(config.BrandingConfig{SiteTitle: "App $0"}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out2), "ShinyHub") {
		t.Fatalf("$0 in SiteTitle must not expand to original match; got: %s", string(out2))
	}
}

func TestRenderIndexReplacesStockIconsOnlyForFaviconOverride(t *testing.T) {
	raw := []byte(`<html><head><title>ShinyHub</title>
  <link rel="icon" href="/static/brand/favicon.ico" data-stock-icon>
  <link rel="apple-touch-icon" href="/static/brand/apple-touch-icon.png" data-stock-icon>
</head><body></body></html>`)

	withFavicon, err := ui.RenderIndex(raw, ui.Public{
		SiteTitle: "Acme",
		Favicon:   "/branding/acme.ico",
	})
	if err != nil {
		t.Fatal(err)
	}
	got := string(withFavicon)
	if strings.Contains(got, "data-stock-icon") || strings.Contains(got, "/static/brand/") {
		t.Fatalf("operator favicon must replace the complete stock icon set: %s", got)
	}
	if strings.Count(got, `<link rel="icon" href="/branding/acme.ico">`) != 1 {
		t.Fatalf("operator favicon must be injected exactly once: %s", got)
	}

	logoOnly, err := ui.RenderIndex(raw, ui.Public{Logo: "/branding/acme.svg"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logoOnly), "data-stock-icon") {
		t.Fatalf("logo-only branding must keep the stock favicon fallback: %s", logoOnly)
	}

	titleOnly, err := ui.RenderIndex(raw, ui.Public{SiteTitle: "Acme"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(titleOnly), "data-stock-icon") {
		t.Fatalf("title-only branding must keep the stock favicon fallback: %s", titleOnly)
	}

	colorOnly, err := ui.RenderIndex(raw, ui.Public{PrimaryColor: "#123456"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(colorOnly), "data-stock-icon") {
		t.Fatalf("a color-only customization must keep the stock product favicon: %s", colorOnly)
	}
}

func TestBrandingAssetHandler(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "logo.svg")
	if err := os.WriteFile(p, []byte("<svg/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := ui.BrandingAssetHandler(map[string]string{"logo.svg": p})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/branding/logo.svg", nil))
	if rec.Code != 200 || rec.Body.String() != "<svg/>" {
		t.Fatalf("served file wrong: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct == "" {
		t.Fatal("Content-Type must be set")
	}

	for _, bad := range []string{"/branding/missing.svg", "/branding/../etc/passwd", "/branding/%2e%2e/x", "/branding/", "/branding/%2e%2e", "/branding/."} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest("GET", bad, nil))
		if r.Code != 404 {
			t.Errorf("%s: code = %d, want 404", bad, r.Code)
		}
	}
}

func TestStampAuthenticated(t *testing.T) {
	// Flips the boot marker to the logged-in state, exactly once.
	out := string(ui.StampAuthenticated([]byte(`<body data-auth="loading"><div data-auth="loading"></div>`)))
	if !strings.Contains(out, `<body data-auth="in">`) {
		t.Errorf("body marker not flipped to in: %s", out)
	}
	if strings.Count(out, `data-auth="loading"`) != 1 {
		t.Errorf("only the first marker (the body) should flip, got: %s", out)
	}

	// Absent marker is a no-op (already stamped, or an unexpected shell).
	none := []byte(`<body data-auth="out">`)
	if got := string(ui.StampAuthenticated(none)); got != string(none) {
		t.Errorf("no marker must be a no-op, got %q", got)
	}
}

// stockShell is the embedded dashboard shell, the page a link to /, /login or
// any dashboard route unfurls from.
func stockShell(t *testing.T) []byte {
	t.Helper()
	raw, err := fs.ReadFile(ui.Static(), "index.html")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestStockShellNamesTheShinyHubShareCard(t *testing.T) {
	shell := string(stockShell(t))
	for _, tag := range []string{
		`<meta name="description" content="Open, deploy and manage the interactive R and Python apps on this server.">`,
		`<meta property="og:description" content="Open, deploy and manage the interactive R and Python apps on this server.">`,
		`<meta property="og:title" content="ShinyHub" data-stock-share>`,
		`<meta property="og:image" content="/static/brand/social-card.png" data-stock-share>`,
		`<meta property="og:image:width" content="1200" data-stock-share>`,
		`<meta property="og:image:height" content="630" data-stock-share>`,
		`<meta name="twitter:card" content="summary_large_image" data-stock-share>`,
	} {
		if !strings.Contains(shell, tag) {
			t.Errorf("shell is missing %s", tag)
		}
	}

	// The card the tags name is embedded at that path, at the declared size.
	card, err := fs.ReadFile(ui.Static(), "brand/social-card.png")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.DecodeConfig(bytes.NewReader(card))
	if err != nil {
		t.Fatalf("social card is not a PNG: %v", err)
	}
	if img.Width != 1200 || img.Height != 630 {
		t.Fatalf("social card is %d x %d, the tags declare 1200 x 630", img.Width, img.Height)
	}
}

func TestRenderIndexReplacesShinyHubShareTagsForAnOperatorIdentity(t *testing.T) {
	shell := stockShell(t)

	titled, err := ui.RenderIndex(shell, ui.Public{SiteTitle: `Acme "Apps"`})
	if err != nil {
		t.Fatal(err)
	}
	got := string(titled)
	if strings.Contains(got, "data-stock-share") || strings.Contains(got, "social-card.png") {
		t.Fatalf("a branded title must remove the ShinyHub name and card from link previews:\n%s", got)
	}
	for _, tag := range []string{
		`<meta property="og:site_name" content="Acme &#34;Apps&#34;">`,
		`<meta property="og:title" content="Acme &#34;Apps&#34;">`,
		`<meta name="twitter:card" content="summary">`,
		`<meta property="og:description" content="Open, deploy and manage the interactive R and Python apps on this server.">`,
	} {
		if strings.Count(got, tag) != 1 {
			t.Errorf("branded shell must carry %s exactly once", tag)
		}
	}

	logoOnly, err := ui.RenderIndex(shell, ui.Public{Logo: "/branding/acme.svg"})
	if err != nil {
		t.Fatal(err)
	}
	got = string(logoOnly)
	if strings.Contains(got, "social-card.png") || strings.Contains(got, `property="og:title"`) {
		t.Fatalf("a branded logo must drop the ShinyHub card and name, and invent no title:\n%s", got)
	}

	// An environment badge alone does not replace the product identity.
	env, err := ui.RenderIndex(shell, ui.Public{Environment: &config.EnvironmentConfig{Label: "staging", Color: "#f59e0b"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env), `<meta property="og:image" content="/static/brand/social-card.png" data-stock-share>`) {
		t.Fatal("environment-only branding must keep the ShinyHub card")
	}
}

func TestAbsoluteShareImage(t *testing.T) {
	shell := stockShell(t)
	cases := []struct{ base, want string }{
		{"https://apps.example.com", `content="https://apps.example.com/static/brand/social-card.png"`},
		{"https://example.com/hub/", `content="https://example.com/hub/static/brand/social-card.png"`},
		{"", `content="/static/brand/social-card.png"`},
	}
	for _, c := range cases {
		got := string(ui.AbsoluteShareImage(shell, c.base))
		if !strings.Contains(got, `<meta property="og:image" `+c.want) {
			t.Errorf("base %q: og:image is not %s", c.base, c.want)
		}
	}
	if got := ui.AbsoluteShareImage(shell, ""); !bytes.Equal(got, shell) {
		t.Error("without a base URL the shell must be returned unchanged")
	}
}

// The raw shell is served only through the shell routes, where RenderIndex
// applies branding; the static tree answers directories with 404.
func TestStaticHandlerServesNoDirectory(t *testing.T) {
	for _, dev := range []string{"", "./static"} {
		t.Setenv("SHINYHUB_DEV_STATIC", dev)
		for _, path := range []string{"/static/", "/static/brand/", "/static/views/"} {
			rr := httptest.NewRecorder()
			ui.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
			if rr.Code != http.StatusNotFound {
				t.Errorf("dev %q: GET %s = %d, want 404", dev, path, rr.Code)
			}
		}
		rr := httptest.NewRecorder()
		ui.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/static/brand/social-card.png", nil))
		if rr.Code != http.StatusOK {
			t.Errorf("dev %q: the share card = %d, want 200", dev, rr.Code)
		}
	}
}
