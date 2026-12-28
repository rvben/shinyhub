package access

import (
	"net/http"
	"net/url"

	"github.com/rvben/shinyhub/internal/announcementui"
	"github.com/rvben/shinyhub/internal/appnav"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/envui"
	"github.com/rvben/shinyhub/internal/favicon"
)

// Option adjusts optional middleware behaviour. Options are variadic so a
// middleware that gains a feature does not force every existing call site to
// restate that it does not want it; the zero set is the behaviour these
// middlewares had before the switcher existed.
type Option func(*options)

type options struct {
	dashboardAppURL     func(*http.Request) string
	supportDashboardURL string
	// nav carries the switcher's home URL and, by being non-nil, the fact that
	// it is enabled at all. One pointer rather than a bool beside a string, so
	// there is no state where the switcher is on with a home link nobody set.
	nav           *navSettings
	announcements bool
	environment   *config.EnvironmentConfig
}

type navSettings struct{ homeURL string }

// WithDashboardAppURL returns an app visitor to the configured dashboard
// for sign-in or account switching. The isolated origin serves neither.
func WithDashboardAppURL(target func(*http.Request) string) Option {
	return func(o *options) { o.dashboardAppURL = target }
}

// WithAppNav injects the app switcher into the HTML pages these middlewares
// answer with themselves. Those pages are dead ends today: a visitor who is
// denied, or who lands on an app that has never been deployed, is left on a
// page with no way to reach the apps they can actually open. homeURL is the
// dashboard the switcher links to; empty means the current origin's root.
//
// The switcher fetches its contents from the nav endpoint, which answers with
// the apps THIS caller may see. On the 401 page that caller is anonymous, so
// the answer is the public apps and nothing else. The denied page itself still
// never names the app that was denied - see writeAccessDenied.
func WithAppNav(homeURL string) Option {
	return func(o *options) { o.nav = &navSettings{homeURL: homeURL} }
}

func newOptions(opts []Option) options {
	var o options
	for _, apply := range opts {
		if apply != nil {
			apply(&o)
		}
	}
	return o
}

// withAppNav returns page with the switcher spliced in before its closing body
// tag, or page unchanged when the switcher is off or the page has no place to
// put it. Declining leaves the page byte for byte as it was: the switcher is an
// addition to these pages, never a precondition for serving them.
func (o options) withAppNav(page []byte, slug, name string) []byte {
	if slug == "" || (o.nav == nil && !o.announcements && o.environment == nil) {
		return page
	}
	snippet := ""
	if o.environment != nil {
		page, _ = favicon.PrefixTitle(page, o.environment.Prefix(), "ShinyHub")
		page, _ = favicon.ReplaceIcons(page, envui.IconURL(o.environment))
		snippet += envui.Snippet(o.environment, &url.URL{Path: "/app/" + slug + "/"}, true)
	}
	if o.announcements {
		snippet += announcementui.Snippet(slug)
	}
	if o.nav != nil {
		snippet += appnav.SnippetWithName(slug, name, o.nav.homeURL)
	}
	out, ok := appnav.SpliceIntoBody(page, snippet)
	if !ok {
		return page
	}
	return out
}

// WithSupportDashboard provides a trusted return destination even when the
// optional application switcher is disabled.
func WithSupportDashboard(dashboardURL string) Option {
	return func(o *options) { o.supportDashboardURL = dashboardURL }
}

// WithAnnouncements includes optional public notices on platform-owned app pages.
func WithAnnouncements() Option { return func(o *options) { o.announcements = true } }

// WithEnvironment labels ShinyHub-owned access and never-deployed pages.
func WithEnvironment(e *config.EnvironmentConfig) Option {
	return func(o *options) { o.environment = e }
}
