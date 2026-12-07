package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/config"
)

// While the guide owns the terminal only unexpected warnings and errors are
// printed, and each evaluation warning that fires is restated once as its
// plain note. Ending the guide restores every record.
func TestGuidedLoggerHoldsBackRoutineLinesUntilTheGuideEnds(t *testing.T) {
	var out, notes bytes.Buffer
	logger, endGuide := newGuidedLogger(slog.New(slog.NewTextHandler(&out, nil)), &notes)
	scoped := logger.With("component", "x")

	logger.Info("listening")
	scoped.Info("api_access")
	if out.Len() != 0 || notes.Len() != 0 {
		t.Fatalf("guided logger printed routine lines:\nlog: %s\nnotes: %s", out.String(), notes.String())
	}

	logger.Warn("app_origin not configured: detail")
	scoped.Warn("app_origin not configured: detail")
	logger.Warn("native apps run as the controller user; and the rest")
	if out.Len() != 0 {
		t.Fatalf("guided logger printed an evaluation warning as a log line:\n%s", out.String())
	}
	want := evaluationNotesHeading + "\n" +
		"  - Apps share the dashboard's origin, so an app can act with your dashboard session.\n" +
		"  - Apps run under your user account, so deploy only app code you trust.\n"
	if notes.String() != want {
		t.Fatalf("notes =\n%s\nwant\n%s", notes.String(), want)
	}
	if strings.Contains(notes.String(), "Metrics") {
		t.Error("the notes state a condition whose warning never fired")
	}

	logger.Warn("disk nearly full")
	logger.Error("observability disabled: exporter crashed")
	got := out.String()
	if !strings.Contains(got, "disk nearly full") || !strings.Contains(got, "exporter crashed") {
		t.Fatalf("guided logger dropped an unexpected warning or an error:\n%s", got)
	}

	endGuide()
	endGuide()
	out.Reset()
	notes.Reset()
	logger.Info("listening")
	scoped.Warn("observability disabled: detail")
	got = out.String()
	if !strings.Contains(got, "listening") || !strings.Contains(got, "observability disabled") {
		t.Fatalf("after the guide ended the logger still held lines back:\n%s", got)
	}
	if notes.Len() != 0 {
		t.Errorf("after the guide ended a warning was still restated as a note:\n%s", notes.String())
	}
}

// A notice the guide swallows must be a message the server really logs, or a
// reworded warning would slip past the guide and the notice text would
// describe a warning that no longer exists.
func TestEvaluationNoticesMatchWarningsTheServerLogs(t *testing.T) {
	var source strings.Builder
	for _, pattern := range []string{"*.go", "../../internal/process/*.go"} {
		files, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") || filepath.Base(f) == "guided_log.go" {
				continue
			}
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			source.Write(b)
		}
	}
	for _, notice := range evaluationNotices {
		if !strings.Contains(source.String(), `"`+notice.prefix) {
			t.Errorf("no warning in the server source starts with %q", notice.prefix)
		}
	}
}

func TestGuidesFirstRunOnlyForAFreshLoopbackSetup(t *testing.T) {
	t.Setenv("SHINYHUB_LOG_LEVEL", "")
	setServeLogIsTerminal(t, true)
	fresh := &setupResult{CreatedConfig: true, CreatedAdmin: true, Username: "admin", DatabaseDSN: "./data/shinyhub.db"}
	loopback := &config.Config{}
	loopback.Server.Host = "127.0.0.1"
	exposed := &config.Config{}
	exposed.Server.Host = "0.0.0.0"

	if !guidesFirstRun(fresh, loopback) {
		t.Fatal("a fresh loopback setup did not get the guided terminal (the control)")
	}
	if guidesFirstRun(fresh, exposed) {
		t.Error("a server reachable from other hosts had its exposure warnings replaced by the guide")
	}
	if guidesFirstRun(nil, loopback) {
		t.Error("a restart of an existing server got the guided terminal")
	}
	setServeLogIsTerminal(t, false)
	if guidesFirstRun(fresh, loopback) {
		t.Error("a log redirected away from the terminal lost its startup records to the guide")
	}
	setServeLogIsTerminal(t, true)
	t.Setenv("SHINYHUB_LOG_LEVEL", "info")
	if guidesFirstRun(fresh, loopback) {
		t.Error("an explicit SHINYHUB_LOG_LEVEL was overridden by the guide")
	}
}

func setServeLogIsTerminal(t *testing.T, tty bool) {
	t.Helper()
	previous := serveLogIsTerminal
	serveLogIsTerminal = func() bool { return tty }
	t.Cleanup(func() { serveLogIsTerminal = previous })
}
