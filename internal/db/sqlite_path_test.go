package db_test

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/rvben/shinyhub/internal/db"
)

func TestSQLiteBackingStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	for _, dsn := range []string{
		":memory:", "file:%3Amemory%3A", "file:" + path + "?mode=%6demory",
		"file:" + path + "?%6dode=memory&cache=shared",
		"file:" + path + "?mode=memory&mode=rwc", "file:" + path + "?mode=rwc&mode=memory",
		path + "?vfs=memdb", "file:" + path + "?vfs=memdb", "file:" + path + "?vfs=memdb#ignored",
		path + "?mode=memory", path + ".mode=memory", path + ":memory:",
		"file:" + path + "#mode=memory", "file:" + path + "?label=mode=memory",
	} {
		t.Run(filepath.Base(dsn), func(t *testing.T) {
			checkSQLiteBackingStore(t, dsn)
		})
	}
}

func checkSQLiteBackingStore(t *testing.T, dsn string) {
	t.Helper()
	store, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var path, journal string
	if err := store.DB().QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	if err := store.DB().QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil {
		t.Fatal(err)
	}
	configured, err := db.SQLiteFilePath(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pool := store.Stats().MaxOpenConnections
	if path == "" {
		if configured != "" || store.IsSQLiteFile() || pool != 1 {
			t.Fatalf("SQLite opened memory, got configured=%q file=%v pool=%d", configured, store.IsSQLiteFile(), pool)
		}
		return
	}
	actual, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	predicted, err := os.Stat(configured)
	if err != nil || !os.SameFile(actual, predicted) {
		t.Fatalf("configured %q, SQLite opened %q: %v", configured, path, err)
	}
	if !store.IsSQLiteFile() || pool <= 1 || journal != "wal" {
		t.Fatalf("SQLite opened %q, got file=%v pool=%d journal=%s", path, store.IsSQLiteFile(), pool, journal)
	}
}

func FuzzSQLiteFilePath(f *testing.F) {
	for _, name := range []string{"plain", " + 100%", "mode=memory", ":memory:", "%20?#", "a&b=c"} {
		f.Add(name)
	}
	f.Fuzz(func(t *testing.T, name string) {
		if len(name) > 60 || !utf8.ValidString(name) || strings.ContainsAny(name, "/\\\x00") {
			t.Skip()
		}
		path := filepath.Join(t.TempDir(), "state-"+name+".sqlite")
		// Some filesystems reject Unicode code points that are valid UTF-8.
		if err := os.WriteFile(path, nil, 0o600); errors.Is(err, syscall.EILSEQ) {
			t.Skip()
		} else if err != nil {
			t.Fatal(err)
		}
		dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?cache=shared#ignored"
		checkSQLiteBackingStore(t, dsn)
		if configured, err := db.SQLiteFilePath(dsn); err != nil || configured != path {
			t.Fatalf("configured %q, want %q: %v", configured, path, err)
		}
	})
}

func TestSQLiteFilePathRejectsAmbiguousTargets(t *testing.T) {
	for _, dsn := range []string{
		"file://remote/state.db", "file:state.db%00other", "file:state.db?mode%00=memory",
		"file:state.db?mode=%xx", "file:state.db?mode=invalid",
	} {
		if path, err := db.SQLiteFilePath(dsn); err == nil || path != "" {
			t.Errorf("SQLiteFilePath(%q) = %q, %v, want an error", dsn, path, err)
		}
	}
}
