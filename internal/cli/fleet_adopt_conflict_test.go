package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/rvben/shinyhub/internal/fleet"
)

// adoptWithRefusedUpload adopts an app whose upload the server refuses because
// the app changed after the plan. live is the digest the app then runs. With
// lostFirst the first upload gets no answer and the refusal is for its retry.
// It returns the result and every managed_by value the CLI wrote.
func adoptWithRefusedUpload(t *testing.T, live string, lostFirst bool) (applyResult, []any) {
	t.Helper()
	var mu sync.Mutex
	var owners []any
	uploads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deploy"):
			uploads++
			_, _ = io.Copy(io.Discard, r.Body)
			if lostFirst && uploads == 1 {
				if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
					_ = conn.Close()
				}
				return
			}
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"content digest precondition failed"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/apps":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"slug": "legacy", "content_digest": live}})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/apps/legacy":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if owner, ok := body["managed_by"]; ok {
				owners = append(owners, owner)
			}
			_, _ = io.WriteString(w, `{}`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	res := convergeApp(&cliConfig{Host: srv.URL, Token: "shk_test"},
		fleet.AppDiff{Slug: "legacy", Action: fleet.ActionAdopt, ServerDigest: "sha256:planned", LocalDigest: "sha256:ours"},
		fleet.AppEntry{Slug: "legacy", Source: "./x", Visibility: "private"},
		fleet.ObservedApp{Slug: "legacy"}, sourceDir(t),
		convergeOpts{adopt: true, preconditions: true, retries: 1, fleetID: "eu", runID: "r"},
		"fleet:eu", io.Discard)
	mu.Lock()
	defer mu.Unlock()
	if want := map[bool]int{false: 1, true: 2}[lostFirst]; uploads != want {
		t.Fatalf("uploads = %d, want %d", uploads, want)
	}
	return res, owners
}

// Someone else deployed between the plan and this upload. Their release must
// not be left marked as managed by a fleet that never deployed it.
func TestAdoptRefusedByAConflictGivesTheOwnershipBack(t *testing.T) {
	res, owners := adoptWithRefusedUpload(t, "sha256:theirs", false)
	if res.status != statusConflict {
		t.Fatalf("status = %s (%v), want conflict", res.status, res.err)
	}
	if !slices.Equal(owners, []any{"fleet:eu", nil}) {
		t.Fatalf("managed_by writes = %v, want the reservation and its release", owners)
	}
	if res.mutation != mutationNone {
		t.Errorf("mutation = %q, want none: the app is as it was found", res.mutation)
	}
}

// The refusal says nothing about an earlier upload whose answer was lost. When
// the app then runs another release, that upload may be the one that is live.
func TestAdoptRefusedAfterALostResponseReadsTheOutcomeBack(t *testing.T) {
	res, owners := adoptWithRefusedUpload(t, "sha256:ours", true)
	if !slices.Equal(owners, []any{"fleet:eu"}) {
		t.Fatalf("managed_by writes = %v, want the reservation kept on this fleet's release", owners)
	}
	if res.mutation != mutationPartial {
		t.Errorf("mutation = %q, want partial", res.mutation)
	}

	_, owners = adoptWithRefusedUpload(t, "sha256:planned", true)
	if !slices.Equal(owners, []any{"fleet:eu", nil}) {
		t.Fatalf("managed_by writes = %v, want the reservation released when the release did not change", owners)
	}
}

// Two runs of one fleet adopt the app at the same time. The other one deployed
// the bundle this run was about to deploy, so the app is the fleet's.
func TestAdoptRefusedBecauseTheFleetAlreadyDeployedKeepsTheOwnership(t *testing.T) {
	res, owners := adoptWithRefusedUpload(t, "sha256:ours", false)
	if !slices.Equal(owners, []any{"fleet:eu"}) {
		t.Fatalf("managed_by writes = %v, want the reservation kept on this fleet's release", owners)
	}
	if res.status != statusConflict || res.mutation != mutationPartial {
		t.Errorf("status = %s, mutation = %q, want a conflict that left the app marked", res.status, res.mutation)
	}
}
