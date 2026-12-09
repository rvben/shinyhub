package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/rvben/shinyhub/internal/fleet"
)

// sendFleetMutation performs one precondition-gated, run-correlated mutation.
// It applies the audit headers (run id + User-Agent) and the If-Match-style
// preconditions, then maps the response: 2xx -> nil; 409 -> *conflictError
// (apply records it and never blind-retries it); any other >= 300 -> a
// descriptive error carrying the server's error envelope.
func sendFleetMutation(cfg *cliConfig, req *http.Request, slug string, ifDigest, ifManagedBy *string, runID string) error {
	_, _, err := sendFleetMutationBody(cfg, req, slug, ifDigest, ifManagedBy, runID)
	return err
}

// sendFleetMutationBody is sendFleetMutation for a caller that reads the
// success response. readErr is the error that ended reading body early; the
// mutation itself succeeded, so it is reported apart from err.
func sendFleetMutationBody(cfg *cliConfig, req *http.Request, slug string, ifDigest, ifManagedBy *string, runID string) (body []byte, readErr error, err error) {
	req.Header.Set("Authorization", authHeader(cfg.Token))
	decorateFleetRequest(req, runID)
	setPrecondition(req, ifDigest, ifManagedBy)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s %s: %w", req.Method, slug, err)
	}
	defer resp.Body.Close()
	body, readErr = io.ReadAll(resp.Body)
	if isConflict(resp) {
		return nil, nil, &conflictError{slug: slug, msg: serverErrorMessage(body, resp.Status)}
	}
	if resp.StatusCode >= 300 {
		return nil, nil, &httpStatusError{
			Status: resp.StatusCode,
			msg: fmt.Sprintf("%s %s failed: HTTP %d: %s",
				req.Method, slug, resp.StatusCode, serverErrorMessage(body, resp.Status)),
		}
	}
	return body, readErr, nil
}

// serverErrorMessage extracts the {"error": "..."} envelope when present,
// else the trimmed raw body, else the HTTP status text.
func serverErrorMessage(body []byte, status string) string {
	var env struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.Error != "" {
		return env.Error
	}
	if s := string(bytes.TrimSpace(body)); s != "" {
		return s
	}
	return status
}

// patchApp issues PATCH /api/apps/{slug} with the given JSON keys. A JSON
// null managed_by / hibernate_timeout_minutes is the server's "clear it"
// signal. An empty field set is a no-op success (callers can build a body
// unconditionally and let this skip the call).
func patchApp(cfg *cliConfig, slug string, fields map[string]any, ifDigest, ifManagedBy *string, runID string, expectedAppID ...int64) error {
	if len(fields) == 0 {
		return nil
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("encode patch body for %s: %w", slug, err)
	}
	req, err := http.NewRequest("PATCH", cfg.Host+"/api/apps/"+slug, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if len(expectedAppID) != 0 {
		setExpectedAppID(req, expectedAppID[0])
	}
	return sendFleetMutation(cfg, req, slug, ifDigest, ifManagedBy, runID)
}

// patchManagedBy stamps (value = &"fleet:<id>") or clears (value = nil) the
// ownership marker. A nil value marshals to JSON null, which the server reads
// as "unmanaged".
func patchManagedBy(cfg *cliConfig, slug string, value *string, ifDigest, ifManagedBy *string, runID string, expectedAppID ...int64) error {
	return patchApp(cfg, slug, map[string]any{"managed_by": value}, ifDigest, ifManagedBy, runID, expectedAppID...)
}

// autoscalePatchBody renders a declared fleet autoscale block as the PATCH
// /api/apps `autoscale` object the server expects. Enabled is dereferenced (the
// manifest requires it explicitly); the whole policy is sent so the server
// writes all four columns atomically.
func autoscalePatchBody(a *fleet.AutoscaleConfig) map[string]any {
	return map[string]any{
		"enabled":      a.Enabled != nil && *a.Enabled,
		"min_replicas": a.MinReplicas,
		"max_replicas": a.MaxReplicas,
		"target":       a.Target,
	}
}

// patchAppAccess issues PATCH /api/apps/{slug}/access {"access": ...}.
func patchAppAccess(cfg *cliConfig, slug, access string, ifDigest, ifManagedBy *string, runID string, expectedAppID ...int64) error {
	b, _ := json.Marshal(map[string]string{"access": access})
	req, err := http.NewRequest("PATCH", cfg.Host+"/api/apps/"+slug+"/access", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if len(expectedAppID) != 0 {
		setExpectedAppID(req, expectedAppID[0])
	}
	return sendFleetMutation(cfg, req, slug, ifDigest, ifManagedBy, runID)
}

// deleteFleetApp issues DELETE /api/apps/{slug}. The server removes the code
// dir AND the persistent data dir; prune is gated on this precondition. A
// non-empty notice means the app is gone but its cleanup did not verifiably
// finish: the server deferred part of it to its next start, or its response
// could not be read.
func deleteFleetApp(cfg *cliConfig, slug string, ifDigest, ifManagedBy *string, runID string) (notice string, err error) {
	req, err := http.NewRequest("DELETE", cfg.Host+"/api/apps/"+slug, nil)
	if err != nil {
		return "", err
	}
	body, readErr, err := sendFleetMutationBody(cfg, req, slug, ifDigest, ifManagedBy, runID)
	if err != nil {
		return "", err
	}
	if state, message := deletionCleanup(body, readErr, "cleanup"); state != cleanupComplete {
		return "cleanup " + string(state) + ": " + message, nil
	}
	return "", nil
}

func setExpectedAppID(req *http.Request, id int64) {
	if id != 0 {
		req.Header.Set("X-Shinyhub-If-App-Id", strconv.FormatInt(id, 10))
	}
}
