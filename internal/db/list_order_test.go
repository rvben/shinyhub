package db_test

import (
	"reflect"
	"testing"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

// SQLite stamps created_at to the second, so apps created together share it.
// They are still listed newest first, in the same order on every page.
func TestAppListsOrderAppsCreatedTogether(t *testing.T) {
	store := dbtest.New(t)
	owner := mustCreateUser(t, store, "owner", "developer")
	want := []string{"echo", "delta", "charlie", "bravo", "alpha"}
	for i := len(want) - 1; i >= 0; i-- {
		mustCreateApp(t, store, want[i], owner.ID)
	}
	if _, err := store.DB().Exec(`UPDATE apps SET created_at = '2026-01-02 03:04:05', access = 'public'`); err != nil {
		t.Fatal(err)
	}

	apps := func(list []*db.App, err error) ([]string, error) {
		var slugs []string
		for _, a := range list {
			slugs = append(slugs, a.Slug)
		}
		return slugs, err
	}
	summaries := func(list []*db.AppSummary, err error) ([]string, error) {
		var slugs []string
		for _, a := range list {
			slugs = append(slugs, a.Slug)
		}
		return slugs, err
	}
	for name, page := range map[string]func(limit, offset int) ([]string, error){
		"ListApps":     func(l, o int) ([]string, error) { return apps(store.ListApps(l, o)) },
		"ListAppsLean": func(l, o int) ([]string, error) { return apps(store.ListAppsLean(l, o)) },
		"ListAppsInSlugs": func(l, o int) ([]string, error) {
			return apps(store.ListAppsInSlugs(want, l, o))
		},
		"ListAppsVisibleToUser": func(l, o int) ([]string, error) {
			return apps(store.ListAppsVisibleToUser(owner.ID, l, o))
		},
		"ListAppsVisibleToUserLean": func(l, o int) ([]string, error) {
			return apps(store.ListAppsVisibleToUserLean(owner.ID, l, o))
		},
		"ListAppsVisibleToUserInSlugs": func(l, o int) ([]string, error) {
			return apps(store.ListAppsVisibleToUserInSlugs(owner.ID, want, l, o))
		},
		"ListPublicApps":   func(l, o int) ([]string, error) { return apps(store.ListPublicApps(l, o)) },
		"ListAppSummaries": func(l, o int) ([]string, error) { return summaries(store.ListAppSummaries(l, o)) },
		"ListAppSummariesVisibleToUser": func(l, o int) ([]string, error) {
			return summaries(store.ListAppSummariesVisibleToUser(owner.ID, l, o))
		},
		"ListPublicAppSummaries": func(l, o int) ([]string, error) {
			return summaries(store.ListPublicAppSummaries(l, o))
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			for offset := 0; offset < len(want); offset += 2 {
				slugs, err := page(2, offset)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, slugs...)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("pages of 2 = %v, want %v", got, want)
			}
		})
	}
}
