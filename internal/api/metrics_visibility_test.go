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

func TestBatchMetricsQueryCount(t *testing.T) {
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
	request := func(path string) (*httptest.ResponseRecorder, []string) {
		t.Helper()
		rec := httptest.NewRecorder()
		queries, restore := captureQueries(store)
		defer restore()
		srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodGet, path, nil, token))
		return rec, queries()
	}
	var oneApp int
	for _, count := range []int{1, len(slugs)} {
		rec, queries := request(fmt.Sprintf("/api/apps?limit=%d", count))
		var page appListEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK || len(page.Items) != count || page.Total != len(slugs) {
			t.Fatalf("catalog: %d %s", rec.Code, rec.Body.String())
		}
		t.Logf("catalog apps=%d statements=%d", count, len(queries))
		if count == 1 {
			oneApp = len(queries)
		} else if len(queries) != oneApp {
			t.Errorf("catalog issued %d queries for %d apps, %d for one", len(queries), count, oneApp)
		}
	}
	for _, route := range batchMetricsRoutes {
		for _, count := range []int{1, len(slugs)} {
			path := route.path + "?slugs=" + url.QueryEscape(strings.Join(slugs[:count], ","))
			rec, queries := request(path)
			if got := batchSlugs(t, rec, route.field); !slices.Equal(got, slugs[:count]) {
				t.Fatalf("member got %v, want %v", got, slugs[:count])
			}
			var checks int
			for _, q := range queries {
				if strings.Contains(q, "app_members") {
					checks++
				}
			}
			t.Logf("%s apps=%d membership=%d total=%d", route.field, count, checks, len(queries))
			if checks != 1 {
				t.Errorf("%s issued %d membership queries for %d apps, want one", route.field, checks, count)
			}
			if count == 1 {
				oneApp = len(queries)
			} else if len(queries) != oneApp {
				t.Errorf("%s issued %d queries for %d apps, %d for one", route.field, len(queries), count, oneApp)
			}
		}
	}
}

func TestBatchMetricsElasticWorkerQueries(t *testing.T) {
	srv, store, mgr, prx := newMetricsTestServerWithProxy(t)
	owner, token := mkUser(t, store, "owner", "developer")
	want := make(map[string]int64)
	for i, slug := range []string{"alpha", "bravo", "charlie"} {
		if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: owner}); err != nil {
			t.Fatal(err)
		}
		app, err := store.GetAppBySlug(slug)
		if err != nil {
			t.Fatal(err)
		}
		dep, err := store.BeginDeployment(app.ID, "v1", "/bundle")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.RecordDeploymentWorkerIsolation(app.ID, dep.ID, "grouped"); err != nil {
			t.Fatal(err)
		}
		if err := store.PromoteDeployment(dep.ID); err != nil {
			t.Fatal(err)
		}
		want[slug] = int64(i + 1)
		if err := store.UpsertDeploymentReplica(db.UpsertDeploymentReplicaParams{
			AppID: app.ID, DeploymentID: dep.ID, Index: 0, Status: "running",
			DataGeneration: want[slug], StartupPeakRSSBytes: 1024 * want[slug],
		}); err != nil {
			t.Fatal(err)
		}
		seedElasticPool(t, prx, mgr, slug)
	}
	rec := httptest.NewRecorder()
	queries, restore := captureQueries(store)
	srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodGet, "/api/apps/metrics", nil, token))
	restore()
	var body struct {
		Metrics map[string]struct {
			Replicas []struct {
				Generation int64 `json:"data_generation"`
				Peak       int64 `json:"startup_peak_rss_bytes"`
			} `json:"replicas"`
		} `json:"metrics"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("metrics: %d %s", rec.Code, rec.Body.String())
	}
	for slug, gen := range want {
		rows := body.Metrics[slug].Replicas
		if len(rows) != 2 || rows[0].Generation != gen || rows[0].Peak != gen*1024 || rows[1].Generation != 0 || rows[1].Peak != 0 {
			t.Errorf("%s: wrong generation or peak for slots: %+v", slug, rows)
		}
	}
	var reads int
	for _, q := range queries() {
		if strings.Contains(q, "deployment_replicas") {
			reads++
		}
	}
	if reads != 1 {
		t.Errorf("issued %d deployment replica queries for %d pools, want one", reads, len(want))
	}
}

func TestBatchMetricsOptionalWorkerReadFailure(t *testing.T) {
	srv, store, mgr, prx := newMetricsTestServerWithProxy(t)
	owner, token := mkUser(t, store, "owner", "developer")
	for _, slug := range []string{"elastic", "ordinary"} {
		if _, err := store.CreateApp(db.CreateAppParams{Slug: slug, Name: slug, OwnerID: owner}); err != nil {
			t.Fatal(err)
		}
	}
	seedElasticPool(t, prx, mgr, "elastic")
	check := func() {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, authedRequest(t, http.MethodGet, "/api/apps/metrics", nil, token))
		var body struct {
			Metrics map[string]struct {
				Mode     string            `json:"worker_isolation"`
				Replicas []json.RawMessage `json:"replicas"`
			} `json:"metrics"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("metrics: %d %s", rec.Code, rec.Body.String())
		}
		pool := body.Metrics["elastic"]
		if _, ok := body.Metrics["ordinary"]; !ok || pool.Mode != "grouped" || len(pool.Replicas) != 2 {
			t.Fatalf("missing ordinary card or live pool: %s", rec.Body.String())
		}
	}
	check()
	if _, err := store.DB().Exec("ALTER TABLE deployment_replicas RENAME TO unavailable_replicas"); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := store.DB().Exec("ALTER TABLE deployments RENAME COLUMN worker_isolation TO unavailable_isolation"); err != nil {
		t.Fatal(err)
	}
	check()
}
