package db

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// SQLiteFilePath resolves a configured filename without opening or creating
// the database. Postgres and in-memory stores have no local SQLite path.
// Once a store is open, use Store.SQLitePath for SQLite's actual filename.
func SQLiteFilePath(dsn string) (string, error) {
	if IsPostgresDSN(dsn) {
		return "", nil
	}
	path, query, _ := strings.Cut(sqliteDSNWithoutFragment(dsn), "?")
	options, err := url.ParseQuery(query)
	if err != nil {
		return "", fmt.Errorf("parse SQLite options: %w", err)
	}
	if strings.ContainsRune(dsn, 0) || strings.Contains(query, "%00") {
		return "", fmt.Errorf("NUL in SQLite DSN")
	}
	// The driver selects the VFS even for plain filenames. Only file:
	// URIs reach SQLite with their mode options and escapes intact.
	if slices.Contains(options["vfs"], "memdb") {
		return "", nil
	}
	if raw, uri := strings.CutPrefix(path, "file:"); uri {
		if strings.HasPrefix(raw, "//") {
			host, rest, slash := strings.Cut(raw[2:], "/")
			if !slash || (host != "" && host != "localhost") {
				return "", fmt.Errorf("invalid local SQLite URI authority")
			}
			raw = "/" + rest
		}
		path = sqliteURIPath(raw)
		if strings.ContainsRune(path, 0) {
			return "", fmt.Errorf("NUL in SQLite filename")
		}
		// SQLite applies repeated mode options in order.
		var memory bool
		for _, mode := range options["mode"] {
			switch mode {
			case "memory":
				memory = true
			case "ro", "rw", "rwc":
				memory = false
			default:
				return "", fmt.Errorf("invalid SQLite URI mode")
			}
		}
		if memory {
			return "", nil
		}
	}
	if path == ":memory:" {
		return "", nil
	}
	return path, nil
}

// Strip fragments before the driver reads its own query options. In plain
// filenames a hash is an ordinary character.
func sqliteDSNWithoutFragment(dsn string) string {
	if strings.HasPrefix(dsn, "file:") {
		dsn, _, _ = strings.Cut(dsn, "#")
	}
	return dsn
}

// SQLite decodes each valid %HH escape even when another percent sign is
// literal. PathUnescape on the whole path rejects that mix.
func sqliteURIPath(raw string) string {
	var decoded strings.Builder
	for i := 0; i < len(raw); i++ {
		if raw[i] == '%' && i+2 < len(raw) {
			if escaped, err := url.PathUnescape(raw[i : i+3]); err == nil {
				decoded.WriteString(escaped)
				i += 2
				continue
			}
		}
		decoded.WriteByte(raw[i])
	}
	return decoded.String()
}
