package db_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

func mcpDiscoveryDeployment(t *testing.T, store *db.Store) (*db.App, *db.Deployment) {
	t.Helper()
	if err := store.CreateUser(db.CreateUserParams{Username: "owner", PasswordHash: "x", Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	owner, err := store.GetUserByUsername("owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateApp(db.CreateAppParams{Slug: "sales", Name: "Sales", OwnerID: owner.ID, Access: "private"}); err != nil {
		t.Fatal(err)
	}
	app, err := store.GetAppBySlug("sales")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := store.CreateDeployment(db.CreateDeploymentParams{AppID: app.ID, Version: "1", BundleDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return app, dep
}

func TestMCPDiscovery_UnaskedDeploymentIsNotFound(t *testing.T) {
	store := dbtest.New(t)
	_, dep := mcpDiscoveryDeployment(t, store)

	if _, err := store.GetMCPDiscovery(dep.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound: an unasked deployment must not read as an answer", err)
	}
}

func TestMCPDiscovery_RoundTripsToolsAndKeepsFirstAnswer(t *testing.T) {
	store := dbtest.New(t)
	_, dep := mcpDiscoveryDeployment(t, store)
	tools := []db.MCPDiscoveredTool{{Name: "latest", Description: "Latest figures"}, {Name: "plain"}}

	if err := store.RecordMCPDiscovery(dep.ID, db.MCPDiscoveryDiscovered, tools); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordMCPDiscovery(dep.ID, db.MCPDiscoveryAbsent, nil); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetMCPDiscovery(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != db.MCPDiscoveryDiscovered || !reflect.DeepEqual(got.Tools, tools) {
		t.Fatalf("got %+v, want the first answer %v", got, tools)
	}
}

func TestMCPDiscovery_AbsentAndEmptyAreDistinct(t *testing.T) {
	store := dbtest.New(t)
	app, absent := mcpDiscoveryDeployment(t, store)
	empty, err := store.CreateDeployment(db.CreateDeploymentParams{AppID: app.ID, Version: "2", BundleDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordMCPDiscovery(absent.ID, db.MCPDiscoveryAbsent, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordMCPDiscovery(empty.ID, db.MCPDiscoveryDiscovered, nil); err != nil {
		t.Fatal(err)
	}
	a, err := store.GetMCPDiscovery(absent.ID)
	if err != nil {
		t.Fatal(err)
	}
	e, err := store.GetMCPDiscovery(empty.ID)
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != db.MCPDiscoveryAbsent || e.Status != db.MCPDiscoveryDiscovered || len(a.Tools) != 0 || len(e.Tools) != 0 {
		t.Fatalf("absent = %+v, empty = %+v", a, e)
	}
}

func TestMCPDiscovery_RejectsContradictoryRecords(t *testing.T) {
	store := dbtest.New(t)
	_, dep := mcpDiscoveryDeployment(t, store)

	if err := store.RecordMCPDiscovery(dep.ID, "failed", nil); err == nil {
		t.Error("an unknown status was stored")
	}
	if err := store.RecordMCPDiscovery(dep.ID, db.MCPDiscoveryAbsent, []db.MCPDiscoveredTool{{Name: "x"}}); err == nil {
		t.Error("an absent route was stored with tools")
	}
	if _, err := store.GetMCPDiscovery(dep.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("a rejected record left a row behind: %v", err)
	}
}

func TestMCPDiscovery_DeletedWithItsDeployment(t *testing.T) {
	store := dbtest.New(t)
	app, dep := mcpDiscoveryDeployment(t, store)
	if err := store.RecordMCPDiscovery(dep.ID, db.MCPDiscoveryDiscovered, []db.MCPDiscoveredTool{{Name: "latest"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteApp(app.Slug); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetMCPDiscovery(dep.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound after the deployment was deleted", err)
	}
}
