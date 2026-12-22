package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type capturedReq struct {
	Method        string
	Path          string
	Query         string
	Body          []byte
	Auth          string
	AllowDowntime string
}

// writeTestCLIConfig points the CLI at host by writing a config.json into a
// fresh HOME, so execCLI/execCLISplit pick it up exactly as the shipped binary
// would.
func writeTestCLIConfig(t *testing.T, host string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := filepath.Join(home, ".config", "shinyhub")
	if err := os.MkdirAll(cfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := cliConfig{Host: host, Token: "shk_test"}
	f, err := os.Create(filepath.Join(cfgDir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(f).Encode(cfg); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func setupCLITest(t *testing.T) (*httptest.Server, *[]capturedReq, func(int, string)) {
	t.Helper()
	respStatus := 200
	respBody := `{}`
	srv, reqs := setupCLITestHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(respStatus)
		_, _ = w.Write([]byte(respBody))
	})
	setResp := func(status int, body string) {
		respStatus = status
		respBody = body
	}
	return srv, reqs, setResp
}

// setupCLITestHandler is the lower-level harness used by tests that need to
// vary the response per request (e.g. polling loops that must observe a state
// transition across successive GETs). It still captures every request for
// assertions. The handler is invoked after the request has been recorded.
func setupCLITestHandler(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *[]capturedReq) {
	t.Helper()
	var reqs []capturedReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		reqs = append(reqs, capturedReq{
			Method:        r.Method,
			Path:          r.URL.Path,
			Query:         r.URL.RawQuery,
			Body:          body,
			Auth:          r.Header.Get("Authorization"),
			AllowDowntime: r.Header.Get("X-ShinyHub-Allow-Downtime"),
		})
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	writeTestCLIConfig(t, srv.URL)
	return srv, &reqs
}

func TestEnvSet_NonSecret(t *testing.T) {
	_, reqs, _ := setupCLITest(t)

	cmd := newEnvCmd()
	cmd.SetArgs([]string{"set", "demo", "AWS_REGION=eu-west-1"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(*reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(*reqs))
	}
	req := (*reqs)[0]
	if req.Method != "PUT" {
		t.Errorf("expected PUT, got %s", req.Method)
	}
	if req.Path != "/api/apps/demo/env/AWS_REGION" {
		t.Errorf("unexpected path: %s", req.Path)
	}
	if req.Auth != "Token shk_test" {
		t.Errorf("unexpected auth: %s", req.Auth)
	}

	var body map[string]any
	if err := json.Unmarshal(req.Body, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if body["value"] != "eu-west-1" {
		t.Errorf("expected value eu-west-1, got %v", body["value"])
	}
	if body["secret"] != false {
		t.Errorf("expected secret false, got %v", body["secret"])
	}
}

func TestEnvSet_SecretFromArg(t *testing.T) {
	_, reqs, _ := setupCLITest(t)

	cmd := newEnvCmd()
	cmd.SetArgs([]string{"set", "demo", "DB_PASS=hunter2", "--secret"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(*reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(*reqs))
	}
	var body map[string]any
	if err := json.Unmarshal((*reqs)[0].Body, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if body["value"] != "hunter2" {
		t.Errorf("expected value hunter2, got %v", body["value"])
	}
	if body["secret"] != true {
		t.Errorf("expected secret true, got %v", body["secret"])
	}
}

func TestEnvSet_SecretStdin(t *testing.T) {
	_, reqs, _ := setupCLITest(t)

	cmd := newEnvCmd()
	cmd.SetArgs([]string{"set", "demo", "DB_PASS", "--secret", "--stdin"})
	cmd.SetIn(strings.NewReader("super-secret\n"))
	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(*reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(*reqs))
	}
	var body map[string]any
	if err := json.Unmarshal((*reqs)[0].Body, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if body["value"] != "super-secret" {
		t.Errorf("expected value 'super-secret' (trimmed), got %v", body["value"])
	}
	if body["secret"] != true {
		t.Errorf("expected secret true, got %v", body["secret"])
	}
}

func TestEnvSet_RejectsBareKeyWithoutStdin(t *testing.T) {
	_, reqs, _ := setupCLITest(t)

	cmd := newEnvCmd()
	cmd.SetArgs([]string{"set", "demo", "FOO"})
	err := cmd.Execute()
	if err == nil {
		t.Error("expected error for bare key without --stdin, got nil")
	}

	if len(*reqs) != 0 {
		t.Errorf("expected no HTTP requests, got %d", len(*reqs))
	}
}

func TestEnvSet_RejectsInvalidKey(t *testing.T) {
	_, reqs, _ := setupCLITest(t)

	cmd := newEnvCmd()
	cmd.SetArgs([]string{"set", "demo", "foo=bar"})
	err := cmd.Execute()
	if err == nil {
		t.Error("expected error for lowercase key, got nil")
	}
	// Error message should be human-friendly and include the invalid key.
	if err != nil && !strings.Contains(err.Error(), "FOO_BAR") {
		t.Errorf("error should reference example FOO_BAR, got: %v", err)
	}
	if err != nil && !strings.Contains(err.Error(), "foo") {
		t.Errorf("error should include the invalid key 'foo', got: %v", err)
	}

	if len(*reqs) != 0 {
		t.Errorf("expected no HTTP requests, got %d", len(*reqs))
	}
}

func TestEnvSet_RestartFlag(t *testing.T) {
	// env set --restart uses two requests: a PUT to write the value (response
	// carries changed:true/false) and, when changed, a POST to the restart
	// endpoint. The default mock returns {} which the CLI treats as changed=true.
	_, reqs, _ := setupCLITest(t)

	cmd := newEnvCmd()
	cmd.SetArgs([]string{"set", "demo", "FOO=bar", "--restart"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(*reqs) != 2 {
		t.Fatalf("expected 2 requests (PUT env + POST restart), got %d", len(*reqs))
	}
	// First request: the env write (PUT, no restart param).
	if (*reqs)[0].Method != "PUT" {
		t.Errorf("first request method = %s, want PUT", (*reqs)[0].Method)
	}
	if strings.Contains((*reqs)[0].Query, "restart") {
		t.Errorf("env PUT must not carry restart param; got query %q", (*reqs)[0].Query)
	}
	// Second request: the app restart (POST to /restart endpoint, no query param).
	if (*reqs)[1].Method != "POST" {
		t.Errorf("second request method = %s, want POST", (*reqs)[1].Method)
	}
	if !strings.HasSuffix((*reqs)[1].Path, "/env/apply") {
		t.Errorf("second request path = %q, want .../env/apply", (*reqs)[1].Path)
	}
}

func TestEnvLs_MasksSecrets(t *testing.T) {
	resetFormatState(t)
	_, _, setResp := setupCLITest(t)
	// The server returns the standard {items,...} list envelope.
	setResp(200, `{"items":[{"key":"AWS_REGION","value":"eu-west-1","secret":false,"set":true,"updated_at":1},{"key":"DB_PASS","value":"","secret":true,"set":true,"updated_at":2}],"total":2,"limit":0,"offset":0}`)

	// Use --output table to force table rendering and verify secret masking.
	// Non-TTY runs default to JSON; the masking is a table-mode display choice.
	root := testRoot()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetArgs([]string{"env", "ls", "demo", "--output", "table"})
	if err := root.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "AWS_REGION") {
		t.Error("expected output to contain AWS_REGION")
	}
	if !strings.Contains(out, "eu-west-1") {
		t.Error("expected output to contain eu-west-1")
	}
	if !strings.Contains(out, "DB_PASS") {
		t.Error("expected output to contain DB_PASS")
	}
	// Secret values should be masked in table mode.
	if !strings.Contains(out, "••••••") {
		t.Error("expected output to contain secret mask ••••••")
	}
}

// TestEnvList_IsAliasForLs proves "env list" (the name a caller reaching for
// the plural/full word tends to type) runs the same command as "env ls"
// instead of hitting cobra's bare "unknown command" error.
func TestEnvList_IsAliasForLs(t *testing.T) {
	resetFormatState(t)
	_, reqs, setResp := setupCLITest(t)
	setResp(200, `{"items":[],"total":0,"limit":0,"offset":0}`)

	root := testRoot()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetArgs([]string{"env", "list", "demo"})
	if err := root.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(*reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(*reqs))
	}
	if (*reqs)[0].Path != "/api/apps/demo/env" {
		t.Errorf("path = %q, want /api/apps/demo/env", (*reqs)[0].Path)
	}
}

func TestEnvRm(t *testing.T) {
	_, reqs, setResp := setupCLITest(t)
	setResp(204, "")

	cmd := newEnvCmd()
	cmd.SetArgs([]string{"rm", "demo", "AWS_REGION"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(*reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(*reqs))
	}
	req := (*reqs)[0]
	if req.Method != "DELETE" {
		t.Errorf("expected DELETE, got %s", req.Method)
	}
	if req.Path != "/api/apps/demo/env/AWS_REGION" {
		t.Errorf("unexpected path: %s", req.Path)
	}
}

func TestEnvRm_RestartFlag(t *testing.T) {
	_, reqs, setResp := setupCLITest(t)
	setResp(204, "")

	cmd := newEnvCmd()
	cmd.SetArgs([]string{"rm", "demo", "AWS_REGION", "--restart"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(*reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(*reqs))
	}
	if !strings.Contains((*reqs)[0].Query, "restart=true") {
		t.Errorf("expected query to contain restart=true, got %q", (*reqs)[0].Query)
	}
}

func TestEnvCmd_ServerError(t *testing.T) {
	_, _, setResp := setupCLITest(t)
	setResp(422, `{"error":"invalid key"}`)

	cmd := newEnvCmd()
	cmd.SetArgs([]string{"set", "demo", "FOO=bar"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for server 422, got nil")
	}
	if !strings.Contains(err.Error(), "invalid key") {
		t.Errorf("expected error to contain server error text, got: %v", err)
	}
}

// TestEnvSet_ShapeStableAcrossOutcomes proves "env set" emits the same JSON
// field set whether the value changed or was already set to the same value,
// so a script parsing the response never has to branch on status to find a
// field that only exists on one outcome.
func TestEnvSet_ShapeStableAcrossOutcomes(t *testing.T) {
	resetFormatState(t)

	runEnvSet := func(t *testing.T, mockResp string) map[string]any {
		t.Helper()
		_, _, setResp := setupCLITest(t)
		setResp(200, mockResp)
		root := testRoot()
		var buf bytes.Buffer
		root.SetOut(&buf)
		root.SetArgs([]string{"env", "set", "demo", "FOO=bar"})
		if err := root.Execute(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var body map[string]any
		if err := json.Unmarshal(buf.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal output %q: %v", buf.String(), err)
		}
		return body
	}

	setBody := runEnvSet(t, `{"changed":true}`)
	unchangedBody := runEnvSet(t, `{"changed":false}`)

	if setBody["status"] != "set" {
		t.Fatalf("expected status set, got %v", setBody["status"])
	}
	if unchangedBody["status"] != "unchanged" {
		t.Fatalf("expected status unchanged, got %v", unchangedBody["status"])
	}

	fieldsOf := func(m map[string]any) map[string]bool {
		out := map[string]bool{}
		for k := range m {
			if k == "status" {
				continue
			}
			out[k] = true
		}
		return out
	}
	setFields, unchangedFields := fieldsOf(setBody), fieldsOf(unchangedBody)
	if len(setFields) != len(unchangedFields) {
		t.Errorf("set fields %v and unchanged fields %v have different shapes", setFields, unchangedFields)
	}
	for k := range setFields {
		if !unchangedFields[k] {
			t.Errorf("field %q is present when status is set but missing when status is unchanged", k)
		}
	}
	if rr, ok := unchangedBody["restart_required"]; !ok {
		t.Error("unchanged response is missing restart_required")
	} else if rr != false {
		t.Errorf("restart_required = %v on an unchanged value, want false", rr)
	}
}

// TestEnvSet_RestartFlag_RestartFailure verifies that when the env var is saved
// (PUT returns changed:true) but the restart endpoint returns 500, the CLI
// exits non-zero with an error that both mentions the value was saved and
// classifies as server_error.
func TestEnvSet_RestartFlag_RestartFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PUT":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"changed":true}`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/env/apply"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"process manager unavailable"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	writeTestCLIConfig(t, srv.URL)

	cmd := newEnvCmd()
	cmd.SetArgs([]string{"set", "demo", "FOO=bar", "--restart"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error when restart returns 500, got nil")
	}
	msg := err.Error()
	if !strings.Contains(strings.ToLower(msg), "saved") {
		t.Errorf("error should mention that the value was saved, got: %q", msg)
	}
	kind, _ := classify(err)
	if kind != KindServerError {
		t.Errorf("error kind = %q, want server_error", kind)
	}
}

// A command that changes nothing restarts nothing, even with --restart. That
// must be said, with the command that does restart the app: an earlier save
// whose restart failed leaves the app on older values.
func TestEnv_RestartSkippedOrPendingNamesTheCommandThatRestarts(t *testing.T) {
	file := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body, want string
		args             []string
	}{
		{"set unchanged", `{"changed":false}`, "was not restarted", []string{"env", "set", "demo", "FOO=bar", "--restart"}},
		{"apply unchanged", `{"items":[],"total":0}`, "was not restarted", []string{"env", "apply", "demo", file, "--restart"}},
		{"set without restart", `{"changed":true,"restart_required":true}`, "restart demo for this to take effect", []string{"env", "set", "demo", "FOO=bar"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, reqs, setResp := setupCLITest(t)
			setResp(200, tc.body)
			_, stderr, err := execCLISplit(t, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stderr, tc.want) || !strings.Contains(stderr, "shinyhub apps restart demo") {
				t.Fatalf("stderr = %q", stderr)
			}
			if strings.Contains(stderr, "--restart") {
				t.Fatalf("stderr suggests a re-run that restarts nothing: %q", stderr)
			}
			for _, r := range *reqs {
				if r.Method == "POST" {
					t.Fatalf("unexpected restart request: %+v", r)
				}
			}
		})
	}
}
