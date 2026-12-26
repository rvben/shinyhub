package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestWorkersJoinTokenCommands(t *testing.T) {
	_, reqs := setupCLITestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ab12","tier":"remote","name":"rack 4","token":"secret-token","expires_at":"2026-01-01T01:30:00Z","used_at":null}`))
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"items":[{"id":"ab12","tier":"remote","name":"rack 4","expires_at":"2026-01-01T01:30:00Z","used_at":null}]}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	run := func(args ...string) map[string]any {
		t.Helper()
		cmd := newWorkersCmd()
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs(append([]string{"join-token"}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v %s", args, err, errOut.String())
		}
		var got map[string]any
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("%v: output is not JSON: %v\n%s", args, err, out.String())
		}
		return got
	}

	if got := run("create", "--tier", "remote", "--name", "rack 4", "--expires-in", "90m"); got["token"] != "secret-token" {
		t.Errorf("create output = %v", got)
	}
	create := (*reqs)[0]
	var body map[string]any
	if err := json.Unmarshal(create.Body, &body); err != nil {
		t.Fatal(err)
	}
	if create.Path != "/api/workers/join-tokens" || body["tier"] != "remote" || body["name"] != "rack 4" || body["expires_in_seconds"] != 5400.0 {
		t.Errorf("create request = %s %v", create.Path, body)
	}
	if got := run("list"); got["total"] != 1.0 {
		t.Errorf("list output = %v", got)
	}
	if got := run("revoke", "ab12"); got["status"] != "revoked" || got["join_token_id"] != "ab12" {
		t.Errorf("revoke output = %v", got)
	}
	if last := (*reqs)[2]; last.Method != http.MethodDelete || last.Path != "/api/workers/join-tokens/ab12" {
		t.Errorf("revoke request = %s %s", last.Method, last.Path)
	}
}

func TestWorkersJoinTokenCreateRejectsLifetime(t *testing.T) {
	_, reqs := setupCLITestHandler(t, func(w http.ResponseWriter, r *http.Request) {})
	for _, lifetime := range []string{"0s", "-1h", "169h"} {
		cmd := newWorkersCmd()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"join-token", "create", "--tier", "remote", "--expires-in", lifetime})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--expires-in") {
			t.Errorf("lifetime %s: err = %v, want it refused", lifetime, err)
		}
	}
	if len(*reqs) != 0 {
		t.Errorf("sent %d requests for refused lifetimes", len(*reqs))
	}
}
