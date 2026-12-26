package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/config"
)

// staticApp serves files the way http.FileServer, nginx and Starlette's
// FileResponse do: an ETag that names the content, plus Last-Modified.
func staticApp(t *testing.T, version string, modified time.Time) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"`+version+`"`)
		name, body := "index.html", "<html><head></head><body>"+version+"</body></html>"
		if r.URL.Path != "/" {
			name, body = r.URL.Path, version
		}
		http.ServeContent(w, r, name, modified, strings.NewReader(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// cachingBrowser keeps the page it loaded and revalidates it on a reload with
// the validators that came with it, as F5 and location.reload() do.
type cachingBrowser struct {
	proxy   *Proxy
	support bool

	etag, modified, page string
	cookies              []*http.Cookie
}

func (b *cachingBrowser) load(t *testing.T) (status int, shown string) {
	t.Helper()
	req := supportDownloadResponse(t, "", "", nil).Request
	if !b.support {
		req = req.WithContext(t.Context())
	}
	req.URL.Path, req.URL.RawQuery = "/app/sales/", ""
	for _, c := range b.cookies {
		req.AddCookie(c)
	}
	if b.etag != "" {
		req.Header.Set("If-None-Match", b.etag)
	}
	if b.modified != "" {
		req.Header.Set("If-Modified-Since", b.modified)
	}
	rec := httptest.NewRecorder()
	b.proxy.ServeHTTP(rec, req)
	b.cookies = append(b.cookies, rec.Result().Cookies()...)
	if rec.Code == http.StatusNotModified {
		return rec.Code, b.page
	}
	if rec.Code == http.StatusOK {
		b.etag, b.modified, b.page = rec.Header().Get("ETag"), rec.Header().Get("Last-Modified"), rec.Body.String()
	}
	return rec.Code, rec.Body.String()
}

func serveSales(t *testing.T, p *Proxy, url string) {
	t.Helper()
	p.SetPoolSize("sales", 1)
	p.SetPoolAppID("sales", 10)
	if err := p.RegisterReplica("sales", 0, url, nil, 1); err != nil {
		t.Fatal(err)
	}
}

var (
	olderFile = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	newerFile = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
)

// A rollback serves files that are older than the page the browser holds, so
// an app that answers If-Modified-Since calls the newer page unchanged.
func TestReloadAfterRollbackShowsTheActiveRelease(t *testing.T) {
	p := New()
	p.SetAppNav(true, "/")
	serveSales(t, p, staticApp(t, "version-two", newerFile))
	b := &cachingBrowser{proxy: p}
	if status, shown := b.load(t); status != http.StatusOK || !strings.Contains(shown, "version-two") {
		t.Fatalf("first load: %d %q", status, shown)
	}
	if b.etag != "" || b.modified != "" {
		t.Errorf("an injected page carries the app's validators: ETag %q, Last-Modified %q", b.etag, b.modified)
	}
	p.Deregister("sales")
	serveSales(t, p, staticApp(t, "version-one", olderFile))
	if status, shown := b.load(t); status != http.StatusOK || !strings.Contains(shown, "version-one") {
		t.Fatalf("reload after the rollback: status %d, page of the active release shown = %t", status, strings.Contains(shown, "version-one"))
	}
}

// A page can enter the browser's cache with its validators before ShinyHub
// injects anything into it.
func TestReloadOfAPageCachedBeforeInjectionGetsThePlatformScripts(t *testing.T) {
	p := New()
	serveSales(t, p, staticApp(t, "page", olderFile))
	b := &cachingBrowser{proxy: p}
	if status, _ := b.load(t); status != http.StatusOK || b.etag == "" || b.modified == "" {
		t.Fatalf("a page without injection lost its validators: %d %q %q", status, b.etag, b.modified)
	}
	if status, _ := b.load(t); status != http.StatusNotModified {
		t.Fatalf("a page without injection is no longer revalidated: %d", status)
	}
	p.SetStatusOverlay(true)
	if status, shown := b.load(t); status != http.StatusOK || !strings.Contains(shown, "shinyhub-status-overlay-loader") {
		t.Fatalf("reload: %d, overlay present = %t", status, strings.Contains(shown, "shinyhub-status-overlay-loader"))
	}
}

func TestReloadInASupportSessionKeepsThePage(t *testing.T) {
	p := New()
	p.SetSupportSessions(true)
	serveSales(t, p, staticApp(t, "page", olderFile))
	b := &cachingBrowser{proxy: p, support: true}
	for range 2 {
		if status, shown := b.load(t); status != http.StatusOK || !strings.Contains(shown, "<body>page<") {
			t.Fatalf("support page load: %d %.120q", status, shown)
		}
	}
}

// The served page names the version it belongs to, and the version prompt
// compares that name with the active one. A redeploy of the same files changes
// only the name.
func TestReloadAfterARedeployOfTheSameFilesNamesTheActiveVersion(t *testing.T) {
	p := New()
	p.SetAppNav(true, "/")
	url := staticApp(t, "page", olderFile)
	serveSales(t, p, url)
	p.SetGenerationActivationToken("sales", 1, "token-before")
	b := &cachingBrowser{proxy: p}
	if _, shown := b.load(t); !strings.Contains(shown, "token-before") {
		t.Fatalf("first load does not name its version: %q", shown)
	}
	p.SetGenerationActivationToken("sales", 1, "token-after")
	if status, shown := b.load(t); !strings.Contains(shown, "token-after") {
		t.Fatalf("reload (%d) still names the earlier version", status)
	}
}

func TestReloadThroughAnElasticWorkerFetchesThePage(t *testing.T) {
	p := New()
	p.SetAppNav(true, "/")
	p.SetPoolMode("sales", config.IsolationGrouped, 4, 2)
	p.SetPoolAppID("sales", 10)
	slot := p.reserveWorker("sales", "")
	if err := p.RegisterElasticWorker("sales", slot, staticApp(t, "page", olderFile), nil, 1); err != nil {
		t.Fatal(err)
	}
	b := &cachingBrowser{proxy: p}
	if status, shown := b.load(t); status != http.StatusOK || !strings.Contains(shown, ">page") {
		t.Fatalf("first load: %d %q", status, shown)
	}
	b.etag, b.modified = `"page"`, olderFile.Format(http.TimeFormat)
	if status, _ := b.load(t); status != http.StatusOK {
		t.Fatalf("reload with the app's validators: %d, want the full page", status)
	}
}

func TestCachingOutsideInjectedPagesIsTheAppsOwn(t *testing.T) {
	p := New()
	p.SetAppNav(true, "/")
	serveSales(t, p, staticApp(t, "0123456789", olderFile))
	send := func(path string, header map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/app/sales"+path, nil)
		for name, value := range header {
			req.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}

	if rec := send("/app.js", map[string]string{"Sec-Fetch-Dest": "script", "If-None-Match": `"0123456789"`}); rec.Code != http.StatusNotModified {
		t.Errorf("sub-resource revalidation: %d, want 304", rec.Code)
	}
	if rec := send("/app.js", map[string]string{"Sec-Fetch-Dest": "script", "If-Modified-Since": olderFile.Format(http.TimeFormat)}); rec.Code != http.StatusNotModified {
		t.Errorf("sub-resource date revalidation: %d, want 304", rec.Code)
	}
	document := send("/report.pdf", map[string]string{"Sec-Fetch-Dest": "document"})
	if document.Code != http.StatusOK || document.Header().Get("ETag") == "" || document.Header().Get("Last-Modified") == "" {
		t.Errorf("a document that is not injected lost its validators: %d %v", document.Code, document.Header())
	}
	resumed := send("/report.pdf", map[string]string{"Sec-Fetch-Dest": "document", "Range": "bytes=4-", "If-Range": `"0123456789"`})
	if resumed.Code != http.StatusPartialContent || resumed.Body.String() != "456789" {
		t.Errorf("resumed download: %d %q, want the remaining bytes", resumed.Code, resumed.Body.String())
	}
	replaced := send("/report.pdf", map[string]string{"Sec-Fetch-Dest": "document", "Range": "bytes=4-", "If-Range": `"another-file"`})
	if replaced.Code != http.StatusOK || replaced.Body.String() != "0123456789" {
		t.Errorf("resumed download of a replaced file: %d %q, want the whole file", replaced.Code, replaced.Body.String())
	}
}

// supportPage returns page as a support session gets it.
func supportPage(t *testing.T, page, cacheControl string) *http.Response {
	t.Helper()
	p := New()
	p.SetSupportSessions(true)
	resp := htmlResponse("sales", page)
	resp.Header.Set("Cache-Control", cacheControl)
	support := supportDownloadResponse(t, "", "", nil).Request
	resp.Request = resp.Request.WithContext(auth.WithUser(resp.Request.Context(), auth.UserFromContext(support.Context())))
	if err := p.modifyResponseFor("sales")(resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

// The app's cache lifetime is about its own bytes, not about what is added for
// one visitor and one release.
func TestDecoratedPageIsNotReusedFromACache(t *testing.T) {
	const page, lifetime = "<html><head></head><body>app</body></html>", "public, max-age=3600"
	if got := supportPage(t, page, lifetime).Header.Values("Cache-Control"); len(got) != 1 || got[0] != "no-store" {
		t.Errorf("support session page: Cache-Control = %q, want no-store", got)
	}
	for own, want := range map[string]string{lifetime: "private, no-cache", "": "private, no-cache", "no-store": "no-store"} {
		p := New()
		p.SetAppNav(true, "/")
		resp := htmlResponse("sales", page)
		if own != "" {
			resp.Header.Set("Cache-Control", own)
		}
		if err := p.modifyResponseFor("sales")(resp); err != nil {
			t.Fatal(err)
		}
		if got := resp.Header.Values("Cache-Control"); len(got) != 1 || got[0] != want {
			t.Errorf("page the app sent with %q: Cache-Control = %q, want %q", own, got, want)
		}
	}
}
