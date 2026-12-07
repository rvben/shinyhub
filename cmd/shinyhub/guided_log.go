package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
)

// evaluationNotice pairs a startup warning that describes how a local server
// differs from a hardened install with the plain sentence the guided first
// run prints in its place.
type evaluationNotice struct {
	// prefix is how the warning's message starts.
	prefix string
	note   string
}

var evaluationNotices = []evaluationNotice{
	{"native apps run as the controller user", "Apps run under your user account, so deploy only app code you trust."},
	{"native isolation requested but unsupported on this platform", "Process isolation is unavailable on this platform, so apps run without it."},
	{"app_origin not configured", "Apps share the dashboard's origin, so an app can act with your dashboard session."},
	{"observability disabled", "Metrics and tracing are off."},
}

const evaluationNotesHeading = "Local evaluation setup (hardening guide: https://shinyhub.dev/security/):"

// guide is the state shared by a guided logger and everything derived from it.
type guide struct {
	active atomic.Bool
	notes  io.Writer
	mu     sync.Mutex
	// printed records the notes already written, so a warning that repeats
	// is stated once.
	printed map[string]bool
}

func (g *guide) note(text string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.printed[text] {
		return
	}
	if len(g.printed) == 0 {
		fmt.Fprintln(g.notes, evaluationNotesHeading)
	}
	g.printed[text] = true
	fmt.Fprintf(g.notes, "  - %s\n", text)
}

// guidedLogHandler holds back routine log lines while the first-run guide
// owns the terminal: it passes only warnings and errors, and restates each
// evaluationNotice as its plain note. Once the guide ends it passes every
// record through.
type guidedLogHandler struct {
	slog.Handler
	guide *guide
}

// newGuidedLogger wraps logger for a guided first run, writing the plain
// notes to notes. The returned function ends the guide and is safe to call
// more than once.
func newGuidedLogger(logger *slog.Logger, notes io.Writer) (*slog.Logger, func()) {
	g := &guide{notes: notes, printed: make(map[string]bool)}
	g.active.Store(true)
	return slog.New(guidedLogHandler{Handler: logger.Handler(), guide: g}), func() { g.active.Store(false) }
}

func (h guidedLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	if h.guide.active.Load() && level < slog.LevelWarn {
		return false
	}
	return h.Handler.Enabled(ctx, level)
}

func (h guidedLogHandler) Handle(ctx context.Context, r slog.Record) error {
	if h.guide.active.Load() && r.Level < slog.LevelError {
		if note, ok := evaluationNote(r.Message); ok {
			h.guide.note(note)
			return nil
		}
	}
	return h.Handler.Handle(ctx, r)
}

func (h guidedLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return guidedLogHandler{Handler: h.Handler.WithAttrs(attrs), guide: h.guide}
}

func (h guidedLogHandler) WithGroup(name string) slog.Handler {
	return guidedLogHandler{Handler: h.Handler.WithGroup(name), guide: h.guide}
}

func evaluationNote(msg string) (string, bool) {
	for _, n := range evaluationNotices {
		if strings.HasPrefix(msg, n.prefix) {
			return n.note, true
		}
	}
	return "", false
}
