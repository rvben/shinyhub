package backup_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/backup"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

func TestCreateRejectsInvalidStorageRoots(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	for _, kind := range []string{"linked apps", "linked data", "dangling link", "regular file"} {
		t.Run(kind, func(t *testing.T) {
			cfg := mkCfg(t)
			seed(t, cfg)
			root := filepath.Join(t.TempDir(), "storage")
			target := cfg.Storage.AppDataDir
			if kind == "linked apps" {
				target, cfg.Storage.AppsDir = cfg.Storage.AppsDir, root
			} else {
				cfg.Storage.AppDataDir = root
			}
			if kind == "dangling link" {
				target = "missing"
			}
			if kind == "regular file" {
				if err := os.WriteFile(root, []byte("data"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Symlink(target, root); err != nil {
				t.Fatal(err)
			}

			archive := filepath.Join(t.TempDir(), "last.tar.gz")
			if err := os.WriteFile(archive, []byte("previous"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := backup.Create(cfg, "test", archive)
			if err == nil || !strings.Contains(err.Error(), root) {
				t.Errorf("want error naming invalid storage root, got %v", err)
			}
			if got, err := os.ReadFile(archive); err != nil || string(got) != "previous" {
				t.Errorf("failed backup replaced previous archive: size=%d err=%v", len(got), err)
			}
		})
	}
}

func TestCreateRequiresExistingSQLiteDatabase(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	for _, kind := range []string{"missing", "empty"} {
		t.Run(kind, func(t *testing.T) {
			cfg := mkCfg(t)
			path := cfg.Database.DSN
			if kind == "empty" {
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out := filepath.Join(t.TempDir(), "snap.tar.gz")
			if err := backup.Create(cfg, "test", out); err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("want error naming %s database, got %v", kind, err)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Errorf("published archive for %s database: %v", kind, err)
			}
			fi, err := os.Stat(path)
			if kind == "missing" && !os.IsNotExist(err) || kind == "empty" && (err != nil || fi.Size() != 0) {
				t.Errorf("backup changed %s database: %v %v", kind, fi, err)
			}
		})
	}
}

func TestCreateRejectsSQLiteOutputCollisions(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		t.Run("db"+suffix, func(t *testing.T) {
			cfg := mkCfg(t)
			seed(t, cfg)
			path := cfg.Database.DSN
			cfg.Database.DSN = sqliteTestURI(path, "localhost")
			alias := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(filepath.Dir(path), alias); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(alias, filepath.Base(path)+suffix)
			err := backup.Create(cfg, "test", out)
			if err == nil || !strings.Contains(err.Error(), "--out") {
				t.Errorf("want output collision error, got %v", err)
			}
			if suffix == "" {
				if got, err := os.ReadFile(path); err != nil || !strings.HasPrefix(string(got), "SQLite format 3") {
					t.Fatalf("database replaced: %v", err)
				}
			} else if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("wrote an archive to a SQLite sidecar path: %v", err)
			}
		})
	}
}

func TestCreateRejectsOutputUnderAliasedStorage(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	cfg := mkCfg(t)
	seed(t, cfg)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Join(cfg.Storage.AppDataDir, "demo"), alias); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(alias, "backup.tar.gz")
	if err := backup.Create(cfg, "test", out); err == nil || !strings.Contains(err.Error(), "inside backed-up dir") {
		t.Fatalf("want rejection for output via alias into app-data, got %v", err)
	}
}

func TestCreateUsesPrivateStagingFile(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	cfg := mkCfg(t)
	seed(t, cfg)
	out := filepath.Join(t.TempDir(), "snap.tar.gz")
	if err := os.WriteFile(out+".partial", []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(out+".partial", 0o644); err != nil {
		t.Fatal(err)
	}
	if err := backup.Create(cfg, "test", out); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(out); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("archive must be owner-only: %v %v", fi, err)
	}
	if got, err := os.ReadFile(out + ".partial"); err != nil || string(got) != "unrelated" {
		t.Errorf("backup touched the existing partial file: %v", err)
	}
}

func TestCreateRejectsOutputReplacingStorageParent(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	for _, kind := range []string{"symlink", "missing"} {
		t.Run(kind, func(t *testing.T) {
			cfg := mkCfg(t)
			seed(t, cfg)
			out := filepath.Join(t.TempDir(), "parent")
			if kind == "symlink" {
				if err := os.Symlink(filepath.Dir(cfg.Storage.AppDataDir), out); err != nil {
					t.Fatal(err)
				}
			}
			cfg.Storage.AppDataDir = filepath.Join(out, "app-data")
			if err := backup.Create(cfg, "test", out); err == nil || !strings.Contains(err.Error(), "--out") {
				t.Fatalf("want rejection before replacing a storage parent, got %v", err)
			}
		})
	}
}

func TestCreateReservesLiveSQLiteSidecarAliases(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	cfg := mkCfg(t)
	seed(t, cfg)
	store, err := db.Open(cfg.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.DB().Exec("UPDATE users SET username='updated'"); err != nil {
		t.Fatal(err)
	}
	out := cfg.Database.DSN + "-WAL"
	wal, err := os.Stat(cfg.Database.DSN + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	alias, err := os.Stat(out)
	if os.IsNotExist(err) {
		t.Skip("case-sensitive filesystem")
	}
	if err != nil || !os.SameFile(wal, alias) {
		t.Fatalf("expected alias of the live WAL: %v", err)
	}
	if err := backup.Create(cfg, "test", out); err == nil || !strings.Contains(err.Error(), "--out") {
		t.Fatalf("want rejection for output replacing live WAL, got %v", err)
	}
}

func TestCreateRejectsMemoryURIWithExistingFilename(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	cfg := mkCfg(t)
	seed(t, cfg)
	cfg.Database.DSN = "file:" + cfg.Database.DSN + "?mode=%6demory"
	out := filepath.Join(t.TempDir(), "snap.tar.gz")
	if err := backup.Create(cfg, "test", out); err == nil || !strings.Contains(err.Error(), "in-memory") {
		t.Fatalf("want rejection for in-memory database, got %v", err)
	}
}

func TestCreateAllowsFreshStorageAndRegularOutput(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	cfg := mkCfg(t)
	dbtest.WriteSQLiteFile(t, cfg.Database.DSN)
	cfg.Storage.AppsDir += "/"
	cfg.Storage.AppDataDir = filepath.Join(t.TempDir(), "new", "data") + "/"
	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := os.WriteFile(out, []byte("previous"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := backup.Create(cfg, "test", out); err != nil {
		t.Fatal(err)
	}
	if err := backup.Verify(out); err != nil {
		t.Fatal(err)
	}
}

func TestCreateRelativeOutputFromSymlinkedWorkingDirectory(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	cfg := mkCfg(t)
	seed(t, cfg)
	parent := t.TempDir()
	realDir := filepath.Join(parent, "backups", "daily")
	if err := os.MkdirAll(realDir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, dir, out string }{
		{"sibling", realDir, "../snap.tar.gz"},
		{"inside data", filepath.Join(cfg.Storage.AppDataDir, "demo"), "snap.tar.gz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(t.TempDir(), "current")
			if err := os.Symlink(tc.dir, link); err != nil {
				t.Fatal(err)
			}
			t.Chdir(link)
			t.Setenv("PWD", link)
			err := backup.Create(cfg, "test", tc.out)
			if tc.name == "inside data" {
				if err == nil || !strings.Contains(err.Error(), "inside backed-up dir") {
					t.Fatalf("want rejection inside data directory, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := backup.Verify(filepath.Join(tc.dir, tc.out)); err != nil {
				t.Fatalf("archive missing from physical parent: %v", err)
			}
		})
	}
}

// A second mount of a directory has no symlink for EvalSymlinks to follow.
// macOS exposes the data volume through both paths without a test mount.
func TestCreateReservesAbsentWALThroughVolumeAlias(t *testing.T) {
	dbtest.SkipIfPostgres(t)
	if runtime.GOOS != "darwin" {
		t.Skip("requires the macOS data volume")
	}
	cfg := mkCfg(t)
	seed(t, cfg)
	path, err := filepath.EvalSymlinks(cfg.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join("/System/Volumes/Data", path)
	a, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(alias)
	if os.IsNotExist(err) {
		t.Skip("temporary directory has no data volume alias")
	}
	if err != nil || !os.SameFile(a, b) {
		t.Fatalf("expected alias of the database: %v", err)
	}
	if _, err := os.Stat(alias + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("expected no WAL before backup, got %v", err)
	}
	if err := backup.Create(cfg, "test", alias+"-wal"); err == nil || !strings.Contains(err.Error(), "--out") {
		t.Fatalf("want rejection for output occupying the WAL path, got %v", err)
	}
}
