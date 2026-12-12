package db_test

import (
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

// Explain the statement issued by the store so the plan check follows changes
// to the actual projection, predicates and ordering.
func deploymentQueryPlan(t *testing.T, store *db.Store, run func() error, args ...any) string {
	t.Helper()
	var queries []string
	restore := store.ObserveQueries(func(query string) { queries = append(queries, query) })
	err := run()
	restore()
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 {
		t.Fatalf("expected one deployment query, got %d", len(queries))
	}
	rows, err := store.DB().Query("EXPLAIN QUERY PLAN "+queries[0], args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(details, "\n")
}

func TestListRecentDeploymentsQueryAvoidsTemporarySort(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	store := mustOpenDB(t)
	plan := deploymentQueryPlan(t, store, func() error {
		_, err := store.ListRecentDeployments(1, 2)
		return err
	}, 1, 2)
	if strings.Contains(plan, "TEMP B-TREE") || !strings.Contains(plan, "idx_deployments_releases (app_id=?)") {
		t.Fatalf("recent deployments need an ordered index lookup:\n%s", plan)
	}
}

// A lookup on app_id alone still visits every deployment row for each app on
// the page. Count releases from the index and seek only the statuses that
// can require repair.
func TestCatalogDeploymentIndexLookups(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	store := mustOpenDB(t)
	page := deploymentQueryPlan(t, store, func() error {
		_, err := store.ListApps(10, 0)
		return err
	}, 10, 0)
	if !strings.Contains(page, "USING COVERING INDEX idx_deployments_releases (app_id=?)") {
		t.Errorf("release count needs a covering index lookup:\n%s", page)
	}
	if strings.Contains(page, "TEMP B-TREE") {
		t.Errorf("catalog must not sort deployment history:\n%s", page)
	}
	repair := deploymentQueryPlan(t, store, func() error {
		_, err := store.DeploymentRepairRequiredForApps([]int64{1, 2})
		return err
	}, 1, 2)
	if !strings.Contains(repair, "idx_deployments_repair_candidates (app_id=?)") {
		t.Errorf("repair check needs an indexed lookup of eligible rows:\n%s", repair)
	}
}
