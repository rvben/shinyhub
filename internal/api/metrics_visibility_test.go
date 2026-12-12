package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/auth"
	"github.com/rvben/shinyhub/internal/db"
)

var batchMetricsRoutes = []struct{ path, field string }{
	{"/api/apps/metrics", "metrics"},
	{"/api/apps/metrics/history", "history"},
}

func batchSlugs(t *testing.T, rec *httptest.ResponseRecorder, field string) []string {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("batch returned %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var rows map[string]json.RawMessage
	if err := json.Unmarshal(body[field], &rows); err != nil || rows == nil {
		t.Fatalf("expected a %s object, got %s: %v", field, body[field], err)
	}
	return keysOfRaw(rows)
}

func TestBatchMetricsServiceVisibility(t *testing.T) {
	srv, store := newTestServer(t)
	account, err := store.UpsertSystemUser(db.SystemUsernameDeploy, "developer")
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := mkUser(t, store, "owner", "developer")
	for _, slug := range []string{"private-a", "private-b", "outside"} {
		if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: owner, Access: "private"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetAppAccess("outside", "public"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		role  string
		scope []string
	}{
		{"viewer", []string{"private-a", "private-b"}},
		{"developer", []string{"private-a", "private-b"}},
		{"viewer", nil},
	} {
		name := fmt.Sprintf("%s-%d", tc.role, len(tc.scope))
		raw := "shk_metrics_" + name
		if _, _, err := store.CreateAPIKey(db.CreateAPIKeyParams{
			UserID: account.ID, KeyHash: auth.HashAPIKey(raw), Name: name,
			CredentialType: "service", CredentialRole: tc.role, AppScope: tc.scope,
		}); err != nil {
			t.Fatal(err)
		}
		rec := doToken(t, srv, http.MethodGet, "/api/apps", raw, nil)
		var catalog appListEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &catalog); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("catalog: %d %s", rec.Code, rec.Body.String())
		}
		var listed []string
		for _, app := range catalog.Items {
			listed = append(listed, app.Slug)
		}
		slices.Sort(listed)
		if !slices.Equal(listed, tc.scope) {
			t.Fatalf("%s catalog = %v, want %v", name, listed, tc.scope)
		}
		for _, route := range batchMetricsRoutes {
			for _, query := range []string{"", "?slugs=private-a,private-a,unknown,outside", "?slugs=,,"} {
				want := listed
				if query == "?slugs=,," {
					want = nil
				} else if query != "" && len(listed) > 0 {
					want = []string{"private-a"}
				}
				path := route.path + query
				got := batchSlugs(t, doToken(t, srv, http.MethodGet, path, raw, nil), route.field)
				if !slices.Equal(got, want) {
					t.Errorf("%s %s: got %v, want %v", name, path, got, want)
				}
			}
		}
	}
}

func TestBatchMetricsMembershipQueryCount(t *testing.T) {
	srv, store := newTestServer(t)
	owner, _ := mkUser(t, store, "owner", "developer")
	viewer, token := mkUser(t, store, "member", "viewer")
	var slugs []string
	for i := range 30 {
		slug := fmt.Sprintf("app-%02d", i)
		if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: owner, Access: "private"}); err != nil {
			t.Fatal(err)
		}
		if err := store.GrantAppAccess(slug, viewer); err != nil {
			t.Fatal(err)
		}
		slugs = append(slugs, slug)
	}
	for _, route := range batchMetricsRoutes {
		for _, count := range []int{1, len(slugs)} {
			path := route.path + "?slugs=" + url.QueryEscape(strings.Join(slugs[:count], ","))
			rec := httptest.NewRecorder()
			queries, restore := captureQueries(store)
			srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodGet, path, nil, token))
			restore()
			if got := batchSlugs(t, rec, route.field); !slices.Equal(got, slugs[:count]) {
				t.Fatalf("member got %v, want %v", got, slugs[:count])
			}
			var checks int
			for _, q := range queries() {
				if strings.Contains(q, "app_members") {
					checks++
				}
			}
			t.Logf("%s apps=%d membership=%d total=%d", route.field, count, checks, len(queries()))
			if checks != 1 {
				t.Errorf("%s issued %d membership queries for %d apps, want one", route.field, checks, count)
			}
		}
	}
}
