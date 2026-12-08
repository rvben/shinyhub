package config_test

import (
	"testing"

	"github.com/rvben/shinyhub/internal/config"
)

// The instance MCP endpoint is on unless an operator says otherwise, so an
// installation that upgrades keeps the endpoint its clients already use.
func TestMCP_DefaultsOn(t *testing.T) {
	t.Setenv("SHINYHUB_AUTH_SECRET", testSecret)

	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.MCP != nil {
		t.Fatalf("an unset mcp parsed as %v, want nil", *cfg.Server.MCP)
	}
	if !cfg.Server.MCPEnabled() {
		t.Error("the MCP endpoint is off by default; an upgrade would disconnect its clients")
	}
}

func TestMCP_YAMLFalseIsHonoured(t *testing.T) {
	t.Setenv("SHINYHUB_AUTH_SECRET", testSecret)

	cfg, err := config.Load(writeYAML(t, "server:\n  mcp: false\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.MCPEnabled() {
		t.Fatal("mcp: false did not turn the MCP endpoint off")
	}
}

func TestMCP_EnvOverridesYAML(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want bool
	}{
		{env: "false", want: false},
		{env: "0", want: false},
		{env: "true", want: true},
		{env: "1", want: true},
	} {
		t.Run(tc.env, func(t *testing.T) {
			t.Setenv("SHINYHUB_AUTH_SECRET", testSecret)
			t.Setenv("SHINYHUB_SERVER_MCP", tc.env)

			// YAML says the opposite of the environment in every case, so a
			// passing test cannot be one where the override was ignored.
			yaml := "server:\n  mcp: true\n"
			if tc.want {
				yaml = "server:\n  mcp: false\n"
			}
			cfg, err := config.Load(writeYAML(t, yaml))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.Server.MCPEnabled(); got != tc.want {
				t.Fatalf("SHINYHUB_SERVER_MCP=%q gave enabled=%v, want %v", tc.env, got, tc.want)
			}
		})
	}
}

func TestMCP_UnparseableEnvIsRejected(t *testing.T) {
	t.Setenv("SHINYHUB_AUTH_SECRET", testSecret)
	t.Setenv("SHINYHUB_SERVER_MCP", "flase")

	if _, err := config.Load(""); err == nil {
		t.Fatal("an unparseable SHINYHUB_SERVER_MCP was accepted")
	}
}

// Automatic publication exposes app functions with no manifest line to
// review, so it must stay off until an operator asks for it.
func TestMCPAutoPublish_DefaultsOff(t *testing.T) {
	t.Setenv("SHINYHUB_AUTH_SECRET", testSecret)

	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.MCPAutoPublish {
		t.Fatal("mcp_auto_publish is on by default")
	}
}

func TestMCPAutoPublish_YAMLAndEnv(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, env string
		want            bool
	}{
		{name: "yaml on", yaml: "server:\n  mcp_auto_publish: true\n", want: true},
		{name: "env on over yaml off", yaml: "server:\n  mcp_auto_publish: false\n", env: "true", want: true},
		{name: "env off over yaml on", yaml: "server:\n  mcp_auto_publish: true\n", env: "0", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SHINYHUB_AUTH_SECRET", testSecret)
			if tc.env != "" {
				t.Setenv("SHINYHUB_SERVER_MCP_AUTO_PUBLISH", tc.env)
			}
			cfg, err := config.Load(writeYAML(t, tc.yaml))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Server.MCPAutoPublish != tc.want {
				t.Fatalf("MCPAutoPublish = %v, want %v", cfg.Server.MCPAutoPublish, tc.want)
			}
		})
	}
}

func TestMCPAutoPublish_RejectsUnparseableEnv(t *testing.T) {
	t.Setenv("SHINYHUB_AUTH_SECRET", testSecret)
	t.Setenv("SHINYHUB_SERVER_MCP_AUTO_PUBLISH", "maybe")

	if _, err := config.Load(""); err == nil {
		t.Fatal("an unparseable SHINYHUB_SERVER_MCP_AUTO_PUBLISH was accepted")
	}
}
