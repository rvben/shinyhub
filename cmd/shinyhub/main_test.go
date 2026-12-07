package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestRootCmd_HasServeSubcommand(t *testing.T) {
	for _, sub := range buildRoot().Commands() {
		if sub.Name() == "serve" {
			return
		}
	}
	t.Fatalf("rootCmd does not have a `serve` subcommand; has: %v", buildRoot().Commands())
}

// TestRootCmd_HasMaintenanceSubcommands guards that the server-side maintenance
// commands are actually grafted onto the tree. Their RunE can be unit-tested
// directly without registration, and schema conformance only checks
// tree->annotation (not the reverse), so an unregistered command would be
// silently unreachable at the CLI - as rotate-secret initially was.
func TestRootCmd_HasMaintenanceSubcommands(t *testing.T) {
	have := map[string]bool{}
	for _, sub := range buildRoot().Commands() {
		have[sub.Name()] = true
	}
	for _, want := range []string{"backup", "restore", "rotate-secret", "migrate-backend"} {
		if !have[want] {
			t.Errorf("rootCmd is missing the %q subcommand (unreachable at the CLI); has: %v", want, buildRoot().Commands())
		}
	}
}

func TestRootCmd_HasDeploySubcommand(t *testing.T) {
	for _, sub := range buildRoot().Commands() {
		if sub.Name() == "deploy" {
			return
		}
	}
	t.Fatalf("rootCmd does not have a `deploy` subcommand (CLI tree not grafted); has: %v", buildRoot().Commands())
}

func TestRootCmd_UseIsShinyhub(t *testing.T) {
	if buildRoot().Use != "shinyhub" {
		t.Fatalf("rootCmd.Use = %q, want \"shinyhub\"", buildRoot().Use)
	}
}

func TestRootCmd_VersionMatchesLdflags(t *testing.T) {
	// main's `version` var is "dev" in tests (no ldflags). Confirm it's wired
	// into the cobra Version field so `shinyhub --version` reports something.
	if buildRoot().Version == "" {
		t.Fatal("rootCmd.Version is empty; should be set to the ldflags-injected version")
	}
}

func TestRootCmd_HelpMentionsShinyhub(t *testing.T) {
	root := buildRoot()
	out := root.Short + " " + root.Long
	if !strings.Contains(strings.ToLower(out), "shinyhub") {
		t.Fatalf("rootCmd help does not mention shinyhub: Short=%q Long=%q", root.Short, root.Long)
	}
}

// TestNeedsUnboundedDeadline documents which surfaces must run without the
// server's connection-level ReadTimeout/WriteTimeout: the reverse proxy
// (Shiny WebSockets + streaming app responses), the runtime bundle stream,
// and the /api routes whose route policy is unbounded. Everything else keeps
// the deadlines so a slow-read or slow-body client cannot pin a connection
// indefinitely.
func TestNeedsUnboundedDeadline(t *testing.T) {
	srv, _ := newAPIChainServer(t, "myapp")
	cases := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		// Reverse proxy: WebSockets + streaming app responses.
		{"proxy app GET", http.MethodGet, "/app/myapp/", true},
		{"proxy app websocket", http.MethodGet, "/app/myapp/websocket", true},
		{"proxy app POST", http.MethodPost, "/app/myapp/submit", true},
		{"proxy root", http.MethodGet, "/app/", true},

		// Runtime bundle stream: large response body.
		{"fargate bundle", http.MethodGet, "/internal/fargate-bundle/sha256-abc", true},
		{"managed runtime bundle", http.MethodGet, "/internal/runtime-bundle/sha256-abc", true},

		// /api follows each route's policy.
		{"api logs SSE", http.MethodGet, "/api/apps/myapp/logs", true},
		{"api schedule run logs SSE", http.MethodGet, "/api/apps/myapp/schedules/7/runs/42/logs", true},
		{"api deploy upload", http.MethodPost, "/api/apps/myapp/deploy", true},
		{"api draft upload", http.MethodPost, "/api/apps/myapp/drafts", true},
		{"api data PUT", http.MethodPut, "/api/apps/myapp/data/f.bin", true},
		{"api restart", http.MethodPost, "/api/apps/myapp/restart", true},
		{"api rollback PUT", http.MethodPut, "/api/apps/myapp/rollback", true},
		{"api stop", http.MethodPost, "/api/apps/myapp/stop", true},
		{"api status GET", http.MethodGet, "/api/apps/myapp", false},
		{"api restart wrong method", http.MethodGet, "/api/apps/myapp/restart", false},
		{"api data delete", http.MethodDelete, "/api/apps/myapp/data/f.bin", false},
		{"api login", http.MethodPost, "/api/auth/login", false},

		// Bounded control-plane surfaces.
		{"static asset", http.MethodGet, "/static/app.js", false},
		{"healthz", http.MethodGet, "/healthz", false},
		{"dashboard root", http.MethodGet, "/", false},
		{"other internal route", http.MethodGet, "/internal/other", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := needsUnboundedDeadline(srv, tc.method, tc.path)
			if got != tc.want {
				t.Errorf("needsUnboundedDeadline(%q, %q) = %v, want %v",
					tc.method, tc.path, got, tc.want)
			}
		})
	}
}
