package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/trustedpublish"
)

func TestPublisherPolicyReleaseAdmission(t *testing.T) {
	srv, store, admin, _, _, rt := buildManifestE2EServer(t, config.RuntimeConfig{})
	defer srv.Close()
	rt.serveTraffic = true
	const slug = "protected-sales"
	const base = "/api/apps/" + slug
	policy := trustedpublish.Policy{Name: "gitlab-production", Apps: []string{slug}, Issuer: "https://gitlab.example.com", JWKSURL: "https://gitlab.example.com/keys", Audience: "https://hub.example.com", Subject: "workload"}
	srv.cfg.Auth.TrustedPublishers = []trustedpublish.Policy{policy}
	account, err := store.UpsertSystemUser(db.SystemUsernameDeploy, "developer")
	if err != nil {
		t.Fatal(err)
	}
	raw, hash, err := generateAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(time.Minute)
	_, _, err = store.CreateAPIKey(db.CreateAPIKeyParams{UserID: account.ID, KeyHash: hash, Name: "ci-test", CredentialType: "service", CredentialRole: "developer", AppScope: policy.Apps, ExpiresAt: &exp, ExternalID: "trusted:" + policy.Fingerprint() + ":test"})
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body, auth string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}
	upload := func(auth, src string, want int) {
		t.Helper()
		body, ct := buildMultiFileBundleUpload(t, map[string]string{"app.py": src})
		r := httptest.NewRequest("POST", base+"/deploy", body)
		r.Header.Set("Authorization", auth)
		r.Header.Set("Content-Type", ct)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("upload returned %d want %d: %s", w.Code, want, w.Body.String())
		}
	}
	human := "Bearer " + admin
	ci := "Token " + raw
	srv.SetOwnership(func() bool { return false })
	request("PUT", base+"/publisher-policy", `{"required":true}`, human, 503)
	srv.SetOwnership(func() bool { return true })
	request("PUT", base+"/publisher-policy", `{"required":true}`, human, 200)
	request("PUT", base+"/publisher-policy", `{"required":false}`, ci, 403)
	request("POST", base+"/deploy-preflight", "{}", human, 403)
	request("PUT", base+"/publisher-policy", `{"required":false}`, human, 200)
	app := createGenerationTestApp(t, store, slug, 1, 16)
	upload(human, "print('legacy')", 200)
	legacy, err := store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	upload(ci, "print('first CI release')", 200)
	trusted, err := store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	request("PUT", base+"/publisher-policy", `{"required":true}`, human, 200)
	request("POST", base+"/deploy-preflight", "{}", ci, 200)
	draft := uploadDraft(t, srv, admin, slug, map[string]string{"app.py": "print('draft')"})
	if rec := draftAction(srv, admin, slug, draft.ID, "preview"); rec.Code != 200 {
		t.Fatalf("draft preview: %d %s", rec.Code, rec.Body.String())
	}
	for _, caller := range []string{human, ci} {
		denied := request("POST", base+"/drafts/"+draft.ID+"/promote", "", caller, 403)
		if !strings.Contains(denied.Body.String(), "requires a direct trusted publisher upload") {
			t.Fatalf("promotion did not reach publisher admission: %s", denied.Body.String())
		}
	}
	upload(human, "print('unapproved')", 403)
	upload(ci, "print('new CI release')", 200)
	active, err := store.GetServingDeployment(app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.waitForPreviousGeneration(t.Context(), app, active.ID, false); err != nil {
		t.Fatal(err)
	}
	request("PUT", base+"/rollback", fmt.Sprintf(`{"deployment_id":%d}`, legacy.ID), human, 403)
	srv.cfg.Auth.TrustedPublishers = nil
	request("PUT", base+"/rollback", fmt.Sprintf(`{"deployment_id":%d}`, trusted.ID), human, 200)
	restored, err := store.ListRecentDeployments(app.ID, 1)
	if err != nil || len(restored) != 1 || restored[0].Origin.PublisherName != policy.Name || restored[0].Origin.PublisherFingerprint != policy.Fingerprint() {
		t.Fatalf("rollback admission=%v err=%v", restored, err)
	}
	history := request("GET", base+"/deployments", "", human, 200)
	if !json.Valid(history.Body.Bytes()) || !strings.Contains(history.Body.String(), policy.Fingerprint()) {
		t.Fatalf("missing publisher in history: %s", history.Body.String())
	}
	request("PUT", base+"/rollback", fmt.Sprintf(`{"deployment_id":%d}`, restored[0].ID), human, 200)
}
