package proxy

import (
	"net/http"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/favicon"
)

// decorate runs page through the response hook of a proxy that injects both
// scripts and an app icon.
func decorate(t *testing.T, page string) string {
	t.Helper()
	p := New()
	p.SetStatusOverlay(true)
	p.SetAppFavicon(true)
	resp := htmlResponse("demo", page)
	if err := p.modifyResponseFor("demo")(resp); err != nil {
		t.Fatal(err)
	}
	return readBody(t, resp)
}

// An app that opens a print window writes a whole page from a script string.
// The tags in that string are data, and markup spliced into it breaks the app.
const printScript = `<script>popup.write("<html><head></head><body>report</body></html>")</script>`

func TestInjectionLeavesTagsInScriptStringsAlone(t *testing.T) {
	const overlay = "shinyhub-status-overlay-loader"
	icon := favicon.AppURL("demo")

	t.Run("script behind the body", func(t *testing.T) {
		got := decorate(t, "<html><head></head><body>app</body>"+printScript+"</html>")
		if !strings.Contains(got, printScript) {
			t.Fatal("the app's script was changed")
		}
		if at := strings.Index(got, overlay); at < 0 || at > strings.Index(got, "</body>") {
			t.Errorf("overlay at %d is not in the page's body", at)
		}
		if at := strings.Index(got, icon); at < 0 || at > strings.Index(got, "</head>") {
			t.Errorf("icon at %d is not in the page's head", at)
		}
	})

	t.Run("page without a closing body tag", func(t *testing.T) {
		got := decorate(t, "<html><head></head><body>app"+printScript)
		if !strings.Contains(got, printScript) || strings.Contains(got, overlay) {
			t.Fatal("scripts were injected into the app's script string")
		}
		if !strings.Contains(got, icon) {
			t.Error("the page's head did not get the app icon")
		}
	})

	t.Run("script in the body of an ordinary page", func(t *testing.T) {
		got := decorate(t, "<html><head></head><body>app"+printScript+"</body></html>")
		if !strings.Contains(got, printScript) {
			t.Fatal("the app's script was changed")
		}
		if !strings.Contains(got, overlay) || !strings.Contains(got, icon) {
			t.Error("the page was not decorated")
		}
	})
}

// The support controls are not optional. A page that offers no place for them
// is replaced rather than served without them. A browser reads all that follows
// an unclosed comment or a self-closed iframe as its text, end tags included.
func TestSupportSessionPageWithoutABodyEndIsPaused(t *testing.T) {
	for name, page := range map[string]string{
		"end tag in a script": "<html><head></head><body>app" + printScript,
		"self-closed iframe":  `<html><head></head><body>app<iframe src="report.html"/></body></html>`,
		"unclosed comment":    "<html><head></head><body>app<!-- footer </body></html>",
	} {
		t.Run(name, func(t *testing.T) {
			if resp := supportPage(t, page, "no-cache"); resp.StatusCode != http.StatusConflict {
				t.Fatalf("status = %d, want the paused page", resp.StatusCode)
			}
		})
	}
}
