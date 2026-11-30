package trustedpublish

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"gopkg.in/yaml.v3"
)

// Exercise the server and job snippets as published, including the exact claim
// types, stdin transfer and the environment inherited by the deployment child.
func TestGitLabProductionExample(t *testing.T) {
	doc, err := os.ReadFile("../../docs/trusted-publishing.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(doc), "## GitLab production example")
	if !ok {
		t.Fatal("missing GitLab example")
	}
	nextYAML := func(dst any) {
		t.Helper()
		_, tail, found := strings.Cut(section, "```yaml\n")
		if !found {
			t.Fatal("missing YAML example")
		}
		var snippet string
		snippet, section, found = strings.Cut(tail, "\n```")
		if !found {
			t.Fatal("unterminated YAML example")
		}
		if err := yaml.Unmarshal([]byte(snippet), dst); err != nil {
			t.Fatal(err)
		}
	}
	var cfg struct {
		Auth struct {
			Policies []Policy `yaml:"trusted_publishers"`
		}
	}
	nextYAML(&cfg)
	if len(cfg.Auth.Policies) != 1 {
		t.Fatal("expected one publisher policy")
	}
	if err := Validate(cfg.Auth.Policies); err != nil {
		t.Fatal(err)
	}
	p := cfg.Auth.Policies[0]
	var pipeline map[string]struct {
		IDTokens    map[string]struct{ Aud string } `yaml:"id_tokens"`
		Script      []string
		Environment string
	}
	nextYAML(&pipeline)
	job := pipeline["deploy-production"]
	if len(job.Script) != 1 {
		t.Fatal("missing deployment script")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keys := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "ci", Algorithm: "RS256", Use: "sig"}}})
	}))
	defer keys.Close()
	p.JWKSURL = keys.URL
	verify := NewVerifier(keys.Client())
	for _, protected := range []string{"true", "false"} {
		now := time.Now()
		claims := jwt.MapClaims{"iss": "https://gitlab.example.com", "aud": job.IDTokens["SHINYHUB_ID_TOKEN"].Aud, "sub": "project_path:analytics/sales:ref_type:branch:ref:main", "iat": now.Unix(), "exp": now.Add(8 * time.Minute).Unix(), "jti": "job-identity", "project_id": "12345", "ref": "main", "ref_protected": protected, "pipeline_source": "push", "environment": job.Environment, "environment_protected": "true"}
		token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		token.Header["kid"] = "ci"
		signed, err := token.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		_, err = verify.Verify(t.Context(), p, signed)
		if (err == nil) != (protected == "true") {
			t.Fatalf("protected=%s: %v", protected, err)
		}
	}
	bin := t.TempDir()
	stub := "#!/bin/sh\nset -eu\ntest -z \"${SHINYHUB_ID_TOKEN+x}\"\ntest \"$(cat)\" = test-identity\ntest \"$*\" = \"ci --host https://hub.example.com --policy " + p.Name + " --identity-token-file - -- deploy . --slug " + p.Apps[0] + " --wait\"\n"
	if err := os.WriteFile(filepath.Join(bin, "shinyhub"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "sh", "-eu", "-c", job.Script[0])
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "SHINYHUB_ID_TOKEN=test-identity"}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("documented deployment command: %v %s", err, output)
	}
}
