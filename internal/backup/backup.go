// Package backup implements first-class snapshot and restore of all ShinyHub
// durable state: the database, deployed app bundles, and per-app data dirs. A
// backup is a single .tar.gz containing a transactionally consistent DB
// snapshot (SQLite VACUUM INTO, or pg_dump custom-format for Postgres), the
// apps and app-data trees, and a manifest recording the producing binary
// version, schema version, and DB backend. Postgres backups shell out to
// pg_dump/pg_restore, which must be on PATH.
//
// `shinyhub backup` runs as a process separate from the server, so nothing
// in-process coordinates its DB snapshot with the deploys, rollbacks, and
// prunes the server keeps running concurrently. Only one thing actually
// breaks the archive: a version directory being PRUNED between the DB
// snapshot and the apps-tree walk, which leaves the archive's database
// pointing at a bundle_dir the archive never contains. A new deployment
// committed in that same gap is harmless, because the snapshot still names
// the OLD bundle_dir, which survives untouched as long as nothing prunes it.
// Create closes that gap with a dedicated backup fence
// (storage.AcquireBackupFence), held shared from before the DB snapshot
// through the end of the apps-tree walk; every prune of old version
// directories or bundle ZIPs takes that same fence exclusively and
// non-blocking (deploy.PruneOldVersions), and skips pruning for this round,
// logging it, when the fence is busy. Retention is best-effort and catches
// up on the next deploy. This is a fence of its own, deliberately NOT the
// fleet lifecycle lock internal/api uses to serialize deploys against each
// other: that lock is taken shared by every mutating API request and by the
// demand path that wakes a hibernated app, so holding it exclusively for the
// minutes a large app-data tree can take to walk would freeze the whole
// control plane for as long as the backup runs. Verify adds a matching
// belt-and-suspenders check: it cross-references every app's active
// deployment against the archived apps/ tree and fails loudly if a named
// bundle directory is missing, so a gap introduced any other way (a bug, a
// hand-edited archive, a future caller that does not know about the fence)
// is still caught before a restore is trusted.
//
// RPO/RTO: `backup` is point-in-time and safe to run on a live server, so the
// recovery point objective is "as fresh as your last scheduled backup" (run it
// from cron as often as your tolerated data loss window). `restore` is offline
// (stop the server first — Restore refuses when it detects a live one via a
// PID file or an open listener; RestoreForce overrides that) and rebuilds
// state in place after moving the current state aside, so the recovery time
// objective is dominated by archive size, typically minutes. Always rehearse
// the restore drill (see SECURITY.md / docs) against a scratch directory
// before you need it for real.
package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/storage"
	"golang.org/x/sys/unix"
)

// Manifest is the metadata header stored at manifest.json inside the archive.
type Manifest struct {
	ShinyHubVersion string `json:"shinyhub_version"`
	SchemaVersion   int    `json:"schema_version"`
	CreatedAt       string `json:"created_at"`
	// Backend names the DB engine the archive was produced from: "sqlite" (the
	// db.sqlite entry is a VACUUM INTO snapshot) or "postgres" (the db.dump
	// entry is a pg_dump custom-format archive). Empty in archives written by
	// pre-Backend binaries; those are always SQLite, so a blank value is read
	// as "sqlite" for backward compatibility.
	Backend string `json:"backend,omitempty"`
}

const (
	manifestEntry = "manifest.json"
	dbEntry       = "db.sqlite"
	dbDumpEntry   = "db.dump"
	appsPrefix    = "apps/"
	appDataPrefix = "app-data/"

	backendSQLite   = "sqlite"
	backendPostgres = "postgres"

	// activeDeploymentSchemaVersion is the schema version that introduced
	// apps.active_deployment_id (migration 074). An archive from an older
	// schema predates the column Verify's active-bundle cross-check relies on,
	// so that check is skipped for it; the archive is not wrong, it is simply
	// from before there was one authoritative "current" deployment per app to
	// check against.
	activeDeploymentSchemaVersion = 74
)

// testHookAfterSnapshot runs (in tests only) right after the DB snapshot has
// been taken and before the filesystem walk begins, so a test can simulate a
// concurrent deploy+prune landing exactly in the window Create must fence.
var testHookAfterSnapshot func(cfg *config.Config)

// writeDurableState takes the DB snapshot and archives the apps/app-data
// trees into tw, appending the manifest and DB entry ahead of them.
//
// It holds the backup fence (storage.AcquireBackupFence) shared from before
// the DB snapshot through the end of the apps-tree walk, then releases it
// before archiving app-data: nothing prunes app-data, only version
// directories and bundle ZIPs under AppsDir, so the fence only needs to cover
// the span where a prune could actually invalidate the snapshot. Every prune
// (deploy.PruneOldVersions) takes the same fence exclusive and non-blocking,
// and skips this round rather than waiting, so a deploy or rollback landing
// in the gap between the snapshot and the walk can still commit a new
// bundle_dir (harmless: the snapshot still names the old one, which survives
// because nothing prunes it while the fence is held) but cannot delete the
// version directory the snapshot names as active.
func writeDurableState(cfg *config.Config, tw *tar.Writer, version string, paths backupPaths) error {
	postgres := db.IsPostgresDSN(cfg.Database.DSN)
	release, err := storage.AcquireBackupFence(cfg.Storage.AppsDir, unix.LOCK_SH)
	if err != nil {
		return fmt.Errorf("acquire backup fence: %w", err)
	}
	defer release()

	store, err := db.Open(cfg.Database.DSN)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	schemaVer, err := store.SchemaVersion()
	if err != nil {
		_ = store.Close()
		return err
	}

	// Stage the DB snapshot in a temp dir on a filesystem we can write: next to
	// the live SQLite file (same device as VACUUM INTO wants), or beside the
	// archive for Postgres.
	snapBase, snapName, dbArchiveEntry, backend := filepath.Dir(paths.destination), dbDumpEntry, dbDumpEntry, backendPostgres
	if !postgres {
		dbPath, err := openedSQLitePath(store, paths.database)
		if err != nil {
			_ = store.Close()
			return err
		}
		snapBase, snapName, dbArchiveEntry, backend = filepath.Dir(dbPath), dbEntry, dbEntry, backendSQLite
	}
	snapDir, err := os.MkdirTemp(snapBase, "shinyhub-snap-")
	if err != nil {
		_ = store.Close()
		return fmt.Errorf("create snapshot tmp dir: %w", err)
	}
	defer os.RemoveAll(snapDir)
	snapPath := filepath.Join(snapDir, snapName)
	if postgres {
		err = pgDump(cfg.Database.DSN, snapPath)
	} else {
		err = store.BackupTo(snapPath)
	}
	if err != nil {
		_ = store.Close()
		return err
	}
	_ = store.Close()
	if testHookAfterSnapshot != nil {
		testHookAfterSnapshot(cfg)
	}

	manifest := Manifest{
		ShinyHubVersion: version,
		SchemaVersion:   schemaVer,
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
		Backend:         backend,
	}
	if err := writeManifest(tw, manifest); err != nil {
		return err
	}
	if missing, err := addFile(tw, snapPath, dbArchiveEntry); err != nil {
		return err
	} else if missing > 0 {
		return fmt.Errorf("database snapshot %s lost %d bytes while it was archived", snapPath, missing)
	}
	if err := addTree(tw, cfg.Storage.AppsDir, appsPrefix, paths.apps, isBuildCache); err != nil {
		return err
	}
	// The apps-tree walk is done, so the fence's job is done too: release it
	// before the (potentially much larger) app-data walk instead of holding it
	// for the rest of the archive, since nothing prunes app-data.
	release()
	return addTree(tw, cfg.Storage.AppDataDir, appDataPrefix, paths.data, nil)
}

// Create writes a consistent backup archive of all durable state to outPath.
func Create(cfg *config.Config, version, outPath string) error {
	paths, err := checkBackupPaths(cfg, outPath)
	if err != nil {
		return err
	}

	// Each writer owns a new 0600 file beside the destination. A stale
	// partial file can have different permissions or belong to another run.
	out, err := os.CreateTemp(filepath.Dir(paths.destination), ".shinyhub-*.partial")
	if err != nil {
		return fmt.Errorf("stage backup for %s: %w", outPath, err)
	}
	tmpOut := out.Name()
	defer os.Remove(tmpOut)
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)

	if err := writeDurableState(cfg, tw, version, paths); err != nil {
		closeAll(tw, gz, out)
		return err
	}

	if err := tw.Close(); err != nil {
		_ = gz.Close()
		_ = out.Close()
		return fmt.Errorf("finalize tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		_ = out.Close()
		return fmt.Errorf("finalize gzip: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpOut, err)
	}
	// Re-open and fully decode what was just written before reporting success:
	// a short write on a flaky filesystem must surface as an error here, not
	// as a silently truncated archive an operator only discovers during a
	// restore.
	if err := Verify(tmpOut); err != nil {
		return fmt.Errorf("backup archive failed verification: %w", err)
	}
	if err := os.Rename(tmpOut, paths.destination); err != nil {
		return fmt.Errorf("finalize %s: %w", outPath, err)
	}
	return nil
}

// ErrNotAnArchive reports that the path handed to Restore is a database file
// rather than the .tar.gz `shinyhub backup` writes. Callers match it with
// errors.Is to classify the mistake as a bad argument: the operator passes a
// different path, so nothing here is broken and there is nothing to escalate.
var ErrNotAnArchive = errors.New("not a shinyhub backup archive")

// sqliteMagic is the 16-byte header every SQLite database file starts with,
// including one produced by VACUUM INTO.
var sqliteMagic = []byte("SQLite format 3\x00")

// isSQLiteFile reports whether path begins with the SQLite file header. It reads
// the content rather than trusting the extension, because the snapshot an
// operator is holding may well have been renamed on its way out of the incident.
// Unreadable or short files are not databases as far as this check is concerned;
// they fall through to the archive reader, which reports its own error.
func isSQLiteFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, len(sqliteMagic))
	if _, err := io.ReadFull(f, buf); err != nil {
		return false
	}
	return bytes.Equal(buf, sqliteMagic)
}

// ReadManifest returns the manifest from an archive without extracting it.
func ReadManifest(archivePath string) (Manifest, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return Manifest{}, fmt.Errorf("open %s: %w", archivePath, err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return Manifest{}, fmt.Errorf("gzip %s: %w", archivePath, err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return Manifest{}, fmt.Errorf("%s: no manifest entry", archivePath)
		}
		if err != nil {
			return Manifest{}, fmt.Errorf("read archive: %w", err)
		}
		if hdr.Name == manifestEntry {
			var m Manifest
			if err := json.NewDecoder(tr).Decode(&m); err != nil {
				return Manifest{}, fmt.Errorf("decode manifest: %w", err)
			}
			return m, nil
		}
	}
}

// Verify re-opens archivePath and fully decodes it end to end: the gzip
// trailer plus every tar entry's body, confirming the manifest and the DB
// snapshot entry its own manifest.Backend declares are both present and
// readable. It also cross-checks the staged SQLite snapshot against the
// archived apps/ tree: every app's active deployment names a bundle_dir, and
// that version directory must actually be in the archive (see
// verifyActiveBundlesArchived). Create calls this on every archive it writes,
// before renaming it into place, so a short write on a flaky filesystem, or a
// deploy+prune that squeezed past the fence in writeDurableState, is caught
// as an error instead of a silently inconsistent "backup written". It is also
// safe to call standalone against an existing archive, e.g. before trusting
// it for a restore drill.
func Verify(archivePath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open %s: %w", archivePath, err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("read gzip header: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)

	// The SQLite DB entry is staged to a temp file so the active-bundle
	// cross-check below can query it once the loop has finished populating
	// `seen` with every entry name the archive actually contains. Postgres
	// archives are not staged: verifying pg_dump content would require
	// pg_restore tooling Verify does not otherwise need, so that backend skips
	// the cross-check entirely.
	stageDir, err := os.MkdirTemp("", "shinyhub-verify-")
	if err != nil {
		return fmt.Errorf("create verify tmp dir: %w", err)
	}
	defer os.RemoveAll(stageDir)
	stagedDBPath := filepath.Join(stageDir, dbEntry)

	seen := map[string]bool{}
	var manifest Manifest
	var stagedDB bool
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive structure: %w", err)
		}
		switch {
		case hdr.Name == manifestEntry:
			if err := json.NewDecoder(tr).Decode(&manifest); err != nil {
				return fmt.Errorf("read manifest: %w", err)
			}
		case hdr.Name == dbEntry:
			if err := writeFile(tr, stagedDBPath, 0o600); err != nil {
				return fmt.Errorf("read entry %q: %w", hdr.Name, err)
			}
			stagedDB = true
		default:
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return fmt.Errorf("read entry %q: %w", hdr.Name, err)
			}
		}
		seen[hdr.Name] = true
	}
	// tar.Reader stops at the end-of-archive marker; draining what remains
	// forces gzip to validate its trailing CRC32/size, which a truncated or
	// bit-flipped write can corrupt even when every tar entry above read back
	// clean.
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return fmt.Errorf("read gzip trailer: %w", err)
	}

	if !seen[manifestEntry] {
		return fmt.Errorf("archive is missing %s", manifestEntry)
	}
	backend := manifest.Backend
	if backend == "" {
		backend = backendSQLite
	}
	wantDBEntry := dbEntry
	if backend == backendPostgres {
		wantDBEntry = dbDumpEntry
	}
	if !seen[wantDBEntry] {
		return fmt.Errorf("archive is missing %s snapshot entry %s", backend, wantDBEntry)
	}

	if backend == backendSQLite && stagedDB && manifest.SchemaVersion >= activeDeploymentSchemaVersion {
		if err := verifyActiveBundlesArchived(stagedDBPath, seen); err != nil {
			return err
		}
	}
	return nil
}

// verifyActiveBundlesArchived opens the staged DB snapshot and confirms every
// app's active deployment's bundle_dir was captured in the archived apps/
// tree. bundle_dir is always AppsDir/<slug>/versions/<version>, so the
// expected tar entry name is derived from the slug plus the directory's own
// base name rather than from AppsDir, which may differ between the machine
// that produced the archive and the one verifying it.
func verifyActiveBundlesArchived(dbPath string, seen map[string]bool) error {
	store, err := db.Open(dbPath)
	if err != nil {
		return fmt.Errorf("open staged db snapshot: %w", err)
	}
	defer store.Close()

	rows, err := store.DB().Query(
		`SELECT apps.slug, deployments.bundle_dir
		 FROM apps JOIN deployments ON deployments.id = apps.active_deployment_id`)
	if err != nil {
		return fmt.Errorf("query active deployments in staged db snapshot: %w", err)
	}
	defer rows.Close()

	var missing []string
	for rows.Next() {
		var slug, bundleDir string
		if err := rows.Scan(&slug, &bundleDir); err != nil {
			return fmt.Errorf("scan active deployment: %w", err)
		}
		want := appsPrefix + slug + "/versions/" + filepath.Base(bundleDir) + "/"
		if !seen[want] {
			missing = append(missing, fmt.Sprintf("%s (expected %s)", slug, want))
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read active deployments in staged db snapshot: %w", err)
	}
	if len(missing) > 0 {
		return fmt.Errorf(
			"archive database names an active deployment whose bundle directory is missing from the archive: %s",
			strings.Join(missing, "; "))
	}
	return nil
}

// Restore rebuilds durable state from archivePath. The server must be
// stopped: Restore refuses when it detects one still running for cfg (a
// server.pid_file naming a live process, or something already listening on
// cfg.Server's configured address) and returns an error without touching any
// state. Call RestoreForce to override that guard once you have independently
// confirmed the server is stopped.
//
// It refuses archives produced by a newer schema (this binary cannot run them),
// preserves the current state (never deletes — that is your rollback path),
// then rebuilds in place. For SQLite the current DB file and app/app-data trees
// are moved aside with a ".pre-restore-<ts>" suffix and the archive is extracted
// over them. For Postgres the current database is first dumped to a
// "pre-restore-<ts>.dump" beside the archive (the rollback), then the archive's
// pg_dump is loaded with pg_restore --clean; the app/app-data trees are still
// moved aside. The archive backend must match the configured database. The
// returned slice lists every path that was preserved.
func Restore(cfg *config.Config, archivePath string) (movedAside []string, err error) {
	return restore(cfg, archivePath, false)
}

// RestoreForce is Restore but, when force is true, skips the running-server
// guard described on Restore. Only pass force=true once you have
// independently confirmed the server is stopped: restoring into a live server
// renames the SQLite file (and its WAL) — and the apps/app-data trees — out
// from under an open connection, which can corrupt or wedge it.
func RestoreForce(cfg *config.Config, archivePath string, force bool) (movedAside []string, err error) {
	return restore(cfg, archivePath, force)
}

// ServerRunningError is the running-server refusal. It is a distinct type so a
// caller can tell an operator precondition ("stop the server") apart from a
// fault, and phrase the remedy in terms of whatever interface the operator is
// actually holding.
type ServerRunningError struct{ Reason string }

func (e *ServerRunningError) Error() string {
	return "refusing to restore: " + e.Reason + "; stop the server first"
}

func restore(cfg *config.Config, archivePath string, force bool) (movedAside []string, err error) {
	if !force {
		if reason := runningServerSignal(cfg); reason != "" {
			return nil, &ServerRunningError{Reason: reason}
		}
	}

	postgres := db.IsPostgresDSN(cfg.Database.DSN)

	var dbPath string
	if !postgres {
		dbPath, err = db.SQLiteFilePath(cfg.Database.DSN)
		if err != nil {
			return nil, err
		}
		if dbPath == "" {
			return nil, fmt.Errorf("database %q is in-memory; cannot restore into it", cfg.Database.DSN)
		}
	}

	// A pre-migration snapshot is a bare SQLite file; a backup archive is a
	// .tar.gz. Both are called snapshots, and the startup log names the
	// pre-migration one by path at exactly the moment an operator is hunting for
	// a way back from a failed upgrade, so handing it to restore is the expected
	// mistake rather than an exotic one. Caught here it explains itself; left to
	// ReadManifest it surfaces as "gzip: invalid header".
	if isSQLiteFile(archivePath) {
		detail := "restore reads a .tar.gz written by `shinyhub backup`"
		if !postgres {
			detail += fmt.Sprintf(
				". To put a pre-migration snapshot back, stop the server, move it to %s "+
					"(removing any -wal and -shm files beside that path), then start the older binary",
				dbPath)
		}
		return nil, fmt.Errorf("%s is a SQLite database file, %w: %s", archivePath, ErrNotAnArchive, detail)
	}

	manifest, err := ReadManifest(archivePath)
	if err != nil {
		return nil, err
	}
	latest, err := db.LatestSchemaVersion()
	if err != nil {
		return nil, err
	}
	if manifest.SchemaVersion > latest {
		return nil, fmt.Errorf(
			"backup schema version %d is newer than this binary supports (%d); upgrade shinyhub before restoring",
			manifest.SchemaVersion, latest)
	}

	// The archive's backend must match the configured target; a pg_dump cannot
	// be loaded into SQLite and vice versa. A blank manifest backend is a
	// pre-Backend SQLite archive.
	archiveBackend := manifest.Backend
	if archiveBackend == "" {
		archiveBackend = backendSQLite
	}
	targetBackend := backendSQLite
	if postgres {
		targetBackend = backendPostgres
	}
	if archiveBackend != targetBackend {
		return nil, fmt.Errorf(
			"archive is a %s backup but the configured database is %s; restore into a matching backend",
			archiveBackend, targetBackend)
	}

	// A readable manifest is not proof that the snapshot and file trees made
	// it into the archive. Validate all entries and the gzip trailer before
	// moving current state, so interrupted or corrupted archives fail safely.
	if err := Verify(archivePath); err != nil {
		return nil, fmt.Errorf("verify backup archive before restore: %w", err)
	}

	// The restored database hands out deployment IDs from where the backup left
	// off, so a result cache namespace written since then would be given to a new
	// deployment, which must start empty. Caches of older deployments hold results
	// computed from data that is about to be replaced. Done before anything is
	// moved, so a failure leaves the current state as it was.
	if err := storage.ClearCacheNamespaces(cfg.Storage.AppCacheDir); err != nil {
		return nil, fmt.Errorf("clear result caches before restore: %w", err)
	}

	// Second-resolution names let a quick retry overwrite a prior rollback DB
	// before the matching directory rename fails on its nonempty destination.
	ts := time.Now().UTC().Format("20060102T150405.000000000Z")

	if postgres {
		// Rollback safety mirroring SQLite's move-aside: snapshot the current
		// target DB before pg_restore overwrites it. Recover a botched restore
		// with pg_restore of this file.
		rollback := filepath.Join(filepath.Dir(archivePath), "pre-restore-"+ts+".dump")
		if dumpErr := pgDump(cfg.Database.DSN, rollback); dumpErr != nil {
			return nil, fmt.Errorf("snapshot current db before restore: %w", dumpErr)
		}
		movedAside = append(movedAside, rollback)
	}
	// The rollback copy of a SQLite database is the file itself, which moves aside
	// together with the storage trees.
	aside, mErr := moveStateAside(cfg, dbPath, ts)
	if mErr != nil {
		// Nothing has been written yet, so what did move goes back: a server
		// started on a missing database would begin an empty one.
		left, backErr := putBack(aside)
		for _, m := range left {
			movedAside = append(movedAside, m.to)
		}
		if backErr != nil {
			return movedAside, fmt.Errorf("%w; nothing was restored, and part of the current state could not be put back, so keep the server stopped and move it back by hand: %w", mErr, backErr)
		}
		return movedAside, fmt.Errorf("%w; nothing was restored and the current state is back in place", mErr)
	}
	for _, m := range aside {
		movedAside = append(movedAside, m.to)
	}

	// For SQLite the DB entry is written straight to its final path; for Postgres
	// it is staged to a temp file that pg_restore then loads.
	dbDest := dbPath
	if postgres {
		tmpDir, tErr := os.MkdirTemp(filepath.Dir(archivePath), "shinyhub-restore-")
		if tErr != nil {
			return movedAside, fmt.Errorf("create restore tmp dir: %w", tErr)
		}
		defer os.RemoveAll(tmpDir)
		dbDest = filepath.Join(tmpDir, dbDumpEntry)
	}

	if err := extract(archivePath, dbDest, cfg.Storage.AppsDir, cfg.Storage.AppDataDir); err != nil {
		return movedAside, fmt.Errorf("extract archive (previous state preserved at *.pre-restore-%s): %w", ts, err)
	}

	if postgres {
		if err := pgRestore(cfg.Database.DSN, dbDest); err != nil {
			return movedAside, fmt.Errorf("load archive into postgres (previous db preserved at pre-restore-%s.dump): %w", ts, err)
		}
	}
	return movedAside, nil
}

// runningServerSignal reports why a ShinyHub server for cfg appears to be
// live, or "" if no available signal fires. Three independent signals are
// checked because none alone is reliable: the runtime marker beside the
// database is always published but only for a file-backed database; the
// server.pid_file signal is opt-in (config.ServerConfig.PIDFile); and the
// listener probe fires for whatever is bound to the configured address, not
// provably ShinyHub itself, and reaches the wrong address when restore is
// invoked without the serving host and port. Any one signal is sufficient to
// report "running".
func runningServerSignal(cfg *config.Config) string {
	if path, m, ok := liveRuntimeMarker(cfg); ok {
		return fmt.Sprintf("%s names running process %d serving %s", path, m.PID, m.Addr)
	}
	if cfg.Server.PIDFile != "" {
		if pid, ok := readAlivePID(cfg.Server.PIDFile); ok {
			return fmt.Sprintf("pid file %s names running process %d", cfg.Server.PIDFile, pid)
		}
	}
	if addr, ok := serverProbeAddr(cfg); ok {
		conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return fmt.Sprintf("a process is already listening on %s", addr)
		}
	}
	return ""
}

// readAlivePID reads a PID from path and reports it only if the process it
// names is still alive (signal 0). A missing/unreadable/unparsable file, or a
// stale PID that no longer exists, both report ok=false.
func readAlivePID(path string) (pid int, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	if !pidAlive(pid) {
		return 0, false
	}
	return pid, true
}

// pidAlive reports whether pid names a live process by sending it signal 0,
// which checks existence without actually signaling it. A process that exists
// but that we lack permission to signal (EPERM) still counts as alive.
func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// serverProbeAddr returns the address to dial to detect a live listener for
// cfg's server, or ok=false when no port is configured (Port <= 0). A
// bind-all host ("0.0.0.0", "::", or unset) is probed via loopback, since
// dialing a bind-all address as a client is not portable.
func serverProbeAddr(cfg *config.Config) (addr string, ok bool) {
	if cfg.Server.Port <= 0 {
		return "", false
	}
	host := cfg.Server.Host
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(cfg.Server.Port)), true
}

// movedPath is one piece of the current state that restore renamed. mode is set
// when the permissions of what moved were tightened too, and holds the old ones.
type movedPath struct {
	from, to string
	mode     *os.FileMode
}

// moveStateAside renames the SQLite database (dbPath, empty for Postgres) and
// the app and app-data trees to a ".pre-restore-<ts>" name beside each of them.
// It never deletes. A path that does not exist is skipped. On an error it
// returns what it had renamed by then.
func moveStateAside(cfg *config.Config, dbPath, ts string) (moved []movedPath, err error) {
	move := func(from, to string) error {
		if _, err := os.Lstat(from); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return fmt.Errorf("preserve %s: %w", from, err)
		}
		if err := os.Rename(from, to); err != nil {
			return fmt.Errorf("preserve %s: %w (it is renamed within %s, so the account needs write access there and it cannot be a mount point itself)",
				from, err, filepath.Dir(from))
		}
		moved = append(moved, movedPath{from: from, to: to})
		return nil
	}

	suffix := ".pre-restore-" + ts
	if dbPath != "" {
		// The sidecars move too, so a stale WAL cannot graft onto the restored
		// single-file snapshot. They keep the preserved database's name in front,
		// so SQLite can recover committed frames a crashed server left behind when
		// that rollback copy is opened.
		for _, sidecar := range []string{"", "-wal", "-shm"} {
			if err := move(dbPath+sidecar, dbPath+suffix+sidecar); err != nil {
				return moved, err
			}
		}
	}
	// App source and per-app data are filesystem state regardless of DB backend.
	for _, tree := range []string{cfg.Storage.AppsDir, cfg.Storage.AppDataDir} {
		before := len(moved)
		if err := move(tree, tree+suffix); err != nil {
			return moved, err
		}
		if len(moved) > before && cfg.Runtime.Native.BrokerSocket != "" {
			// Preserved storage is a controller-only rollback copy, outside
			// the broker's registered roots. Keep it private after restore.
			info, err := os.Stat(tree + suffix)
			if err != nil {
				return moved, fmt.Errorf("protect preserved storage %s: %w", tree+suffix, err)
			}
			if err := os.Chmod(tree+suffix, 0700); err != nil {
				return moved, fmt.Errorf("protect preserved storage %s: %w", tree+suffix, err)
			}
			mode := info.Mode()
			moved[len(moved)-1].mode = &mode
		}
	}
	return moved, nil
}

// putBack undoes moveStateAside, last rename first, and returns what is still
// under its preserved name when that fails.
func putBack(moved []movedPath) (left []movedPath, err error) {
	for _, m := range slices.Backward(moved) {
		if backErr := os.Rename(m.to, m.from); backErr != nil {
			left = append(left, m)
			err = errors.Join(err, backErr)
			continue
		}
		if m.mode != nil {
			if backErr := os.Chmod(m.from, *m.mode); backErr != nil {
				err = errors.Join(err, backErr)
			}
		}
	}
	return left, err
}

// extract unpacks the archive: the DB entry (db.sqlite or db.dump, whichever
// the archive carries) is written to dbDest, and the app/app-data trees to
// their dirs. The caller decides dbDest: the live SQLite path, or a temp file
// that pg_restore consumes for Postgres.
func extract(archivePath, dbDest, appsDir, appDataDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open %s: %w", archivePath, err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("gzip %s: %w", archivePath, err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)

	for _, d := range []string{filepath.Dir(dbDest), appsDir, appDataDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return fmt.Errorf("create %s: %w", d, err)
		}
	}

	appsRoot, err := os.OpenRoot(appsDir)
	if err != nil {
		return fmt.Errorf("open %s: %w", appsDir, err)
	}
	defer appsRoot.Close()
	dataRoot, err := os.OpenRoot(appDataDir)
	if err != nil {
		return fmt.Errorf("open %s: %w", appDataDir, err)
	}
	defer dataRoot.Close()

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		switch {
		case hdr.Name == manifestEntry:
			continue
		case hdr.Name == dbEntry || hdr.Name == dbDumpEntry:
			if err := writeFile(tr, dbDest, 0o640); err != nil {
				return err
			}
		case strings.HasPrefix(hdr.Name, appsPrefix):
			if err := extractInto(tr, hdr, appsRoot, appsPrefix); err != nil {
				return err
			}
		case strings.HasPrefix(hdr.Name, appDataPrefix):
			if err := extractInto(tr, hdr, dataRoot, appDataPrefix); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected archive entry %q", hdr.Name)
		}
	}
}

// extractInto writes one tar entry beneath root. Every write goes through
// *os.Root, so an entry cannot escape the tree even by way of a symlink the
// archive itself created: a restored .venv legitimately links out to uv's
// interpreter store, but nothing may be written *through* such a link.
func extractInto(tr *tar.Reader, hdr *tar.Header, root *os.Root, prefix string) error {
	rel := archiveRelPath(hdr.Name, prefix)
	if rel == "" {
		return nil
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		return root.MkdirAll(rel, 0o750)
	case tar.TypeReg:
		if err := mkdirParent(root, rel); err != nil {
			return err
		}
		return writeFileIn(root, tr, rel, os.FileMode(hdr.Mode)&0o777)
	case tar.TypeSymlink:
		if err := mkdirParent(root, rel); err != nil {
			return err
		}
		// Restoring over a preserved tree is expected to be repeatable, and
		// Symlink fails on an existing name.
		if err := root.Remove(rel); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("replace %s: %w", hdr.Name, err)
		}
		if err := root.Symlink(hdr.Linkname, rel); err != nil {
			return fmt.Errorf("link %s: %w", hdr.Name, err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported archive entry type %d for %q", hdr.Typeflag, hdr.Name)
	}
}

// archiveRelPath normalises a tar entry name into a root-relative path,
// returning "" for an entry that addresses the root itself.
func archiveRelPath(name, prefix string) string {
	rel := strings.TrimPrefix(strings.TrimPrefix(name, prefix), "/")
	rel = strings.TrimPrefix(filepath.Clean("/"+filepath.FromSlash(rel)), string(os.PathSeparator))
	if rel == "." {
		return ""
	}
	return rel
}

func mkdirParent(root *os.Root, rel string) error {
	if dir := filepath.Dir(rel); dir != "." && dir != string(os.PathSeparator) {
		return root.MkdirAll(dir, 0o750)
	}
	return nil
}

func writeFileIn(root *os.Root, r io.Reader, rel string, mode os.FileMode) error {
	out, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("create %s: %w", rel, err)
	}
	if _, err := io.Copy(out, r); err != nil {
		_ = out.Close()
		return fmt.Errorf("write %s: %w", rel, err)
	}
	return out.Close()
}

func writeFile(r io.Reader, dest string, mode os.FileMode) error {
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("create %s: %w", dest, err)
	}
	if _, err := io.Copy(out, r); err != nil {
		_ = out.Close()
		return fmt.Errorf("write %s: %w", dest, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close %s: %w", dest, err)
	}
	return nil
}

func writeManifest(tw *tar.Writer, m Manifest) error {
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encode manifest: %w", err)
	}
	hdr := &tar.Header{
		Name:    manifestEntry,
		Mode:    0o600,
		Size:    int64(len(body)),
		ModTime: time.Now(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("write manifest header: %w", err)
	}
	if _, err := tw.Write(body); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	return nil
}

// testHookBeforeFileOpen runs (in tests only) after the walk found a regular
// file and before it is opened, so a test can replace the file in that window.
var testHookBeforeFileOpen func(src string)

// testHookBeforeDirOpen runs (in tests only) after the walk found a directory
// and before it is opened, so a test can replace the directory in that window.
var testHookBeforeDirOpen func(dir string)

// testHookAfterFileHeader runs (in tests only) once a file's size has been
// written to its header and before its bytes are read, so a test can change the
// file, or the entries after it, in that window.
var testHookAfterFileHeader func(src string)

// addFile archives src at the size it has when it is opened, which goes into
// the header ahead of the bytes. A file that grows meanwhile is cut off there.
// One that shrinks is filled up with zeros, because the archive cannot be
// continued with an entry shorter than its header says; missing is the number
// of bytes filled in.
func addFile(tw *tar.Writer, src, name string) (missing int64, err error) {
	return addOpenedFile(tw, src, name, func() (*os.File, error) { return openRegular(src) })
}

// addOpenedFile is addFile with the file opened by open, which must return a
// regular file or errNotRegular.
func addOpenedFile(tw *tar.Writer, src, name string, open func() (*os.File, error)) (missing int64, err error) {
	if testHookBeforeFileOpen != nil {
		testHookBeforeFileOpen(src)
	}
	f, err := open()
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", src, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", src, err)
	}
	hdr := &tar.Header{
		Name:     name,
		Mode:     int64(fi.Mode().Perm()),
		Size:     fi.Size(),
		ModTime:  fi.ModTime(),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return 0, fmt.Errorf("write header %s: %w", name, err)
	}
	if testHookAfterFileHeader != nil {
		testHookAfterFileHeader(src)
	}
	n, err := io.CopyN(tw, f, hdr.Size)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, fmt.Errorf("write %s: %w", name, err)
	}
	missing = hdr.Size - n
	if _, err := io.CopyN(tw, zeros{}, missing); err != nil {
		return 0, fmt.Errorf("write %s: %w", name, err)
	}
	return missing, nil
}

// errNotRegular reports a path that stopped being a regular file.
var errNotRegular = errors.New("no longer a regular file")

// openRegular opens p only if it is a regular file at that moment. An app can
// replace a file between the walk that found it and this call. A symlink must
// not be followed, or the archive would hold a file from outside the tree, and
// a pipe without a writer must not block the backup.
func openRegular(p string) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if fi, statErr := os.Lstat(p); statErr == nil && !fi.Mode().IsRegular() {
			return nil, errNotRegular
		}
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = errNotRegular
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// zeros is an endless reader of zero bytes.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// addTree walks root and writes every dir/regular file under it into the
// archive under prefix. original is the root as it was when the backup
// started, or nil if it did not exist: a missing root is then not an error (a
// fresh install may have no apps yet).
//
// Running apps keep writing in the tree, so an entry that is gone by the time
// the walk reaches it is left out. The root itself must still be the original
// one at the end, or a volume that disappeared would pass for an empty tree.
//
// An app can also swap any directory in its tree for a symlink while the walk
// runs. Resolving a path below root by name would follow such a link out of
// the tree at any component, not only the last one, so the walk holds every
// directory open as an *os.Root and reaches each entry by its single name in
// the directory that listed it.
//
// skip, when not nil, names the entries to leave out, by their path below root.
func addTree(tw *tar.Writer, root, prefix string, original os.FileInfo, skip func(rel string) bool) error {
	checkRoot := func(fi os.FileInfo) error {
		if !fi.IsDir() || (original != nil && !os.SameFile(original, fi)) {
			return fmt.Errorf("storage root %q changed during backup", root)
		}
		return nil
	}
	fi, err := os.Lstat(root)
	if err != nil {
		if original == nil && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := checkRoot(fi); err != nil {
		return err
	}
	dir, err := openDir(func() (*os.Root, error) { return os.OpenRoot(root) }, fi)
	if errors.Is(err, errReplaced) {
		return fmt.Errorf("storage root %q changed during backup", root)
	}
	if err != nil {
		return err
	}
	w := treeWriter{tw: tw, root: root, prefix: prefix, skip: skip}
	err = w.addDir(dir, ".")
	_ = dir.Close()
	if err != nil || original == nil {
		return err
	}
	fi, err = os.Lstat(root)
	if err != nil {
		return err
	}
	return checkRoot(fi)
}

// isBuildCache reports whether rel, a path below the apps dir, is an app's
// build cache: the packages its next dependency build can fetch again.
func isBuildCache(rel string) bool {
	slug, name := filepath.Split(rel)
	return name == storage.BuildCacheDirName && slug != "" && filepath.Base(slug) == filepath.Clean(slug)
}

// errReplaced reports a directory that was replaced by something else after
// the walk saw it.
var errReplaced = errors.New("replaced while the backup ran")

// openDir opens the directory the walk saw as want. os.Root follows a symlink
// that stays inside the tree, so the opened directory must be the very one
// that was seen, or a link swapped in would archive part of the tree twice.
func openDir(open func() (*os.Root, error), want os.FileInfo) (*os.Root, error) {
	dir, err := open()
	if err != nil {
		return nil, err
	}
	got, err := dir.Stat(".")
	if err == nil && !os.SameFile(got, want) {
		err = errReplaced
	}
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

// treeWriter archives the tree at root under prefix.
type treeWriter struct {
	tw     *tar.Writer
	root   string
	prefix string
	skip   func(rel string) bool
}

// addDir archives the entries of dir, found at rel below the root, in lexical
// order.
func (w treeWriter) addDir(dir *os.Root, rel string) error {
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return err
	}
	slices.Sort(names)
	for _, name := range names {
		if w.skip != nil && w.skip(filepath.Join(rel, name)) {
			continue
		}
		err := w.addEntry(dir, d, filepath.Join(rel, name), name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// addEntry archives the entry name in dir, whose open handle is d, found at
// rel below the root.
func (w treeWriter) addEntry(dir *os.Root, d *os.File, rel, name string) error {
	p := filepath.Join(w.root, rel)
	fi, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	archived := w.prefix + filepath.ToSlash(rel)
	switch {
	case fi.IsDir():
		if err := w.tw.WriteHeader(&tar.Header{
			Name:     archived + "/",
			Mode:     0o750,
			Typeflag: tar.TypeDir,
			ModTime:  fi.ModTime(),
		}); err != nil {
			return err
		}
		if testHookBeforeDirOpen != nil {
			testHookBeforeDirOpen(p)
		}
		sub, err := openDir(func() (*os.Root, error) { return dir.OpenRoot(name) }, fi)
		if err != nil {
			// A link swapped in for the directory either points out of the
			// tree, which os.Root refuses, or at another directory, which
			// openDir refuses.
			if now, lerr := dir.Lstat(name); lerr != nil {
				return lerr
			} else if errors.Is(err, errReplaced) || !os.SameFile(now, fi) {
				slog.Warn("backup: directory was replaced by something else while the backup ran; its contents left out", "path", p)
				return nil
			}
			return err
		}
		defer sub.Close()
		return w.addDir(sub, rel)
	case fi.Mode().IsRegular():
		missing, err := addOpenedFile(w.tw, p, archived, func() (*os.File, error) { return openRegularAt(d, name, p) })
		if errors.Is(err, errNotRegular) {
			slog.Warn("backup: file was replaced by something else while the backup ran; left out", "path", p)
			return nil
		}
		if missing > 0 {
			slog.Warn("backup: file shrank while it was archived; filled up with zeros", "path", p, "missing_bytes", missing)
		}
		return err
	case fi.Mode()&os.ModeSymlink != 0:
		// A Python app's .venv reaches its interpreter through symlinks into
		// uv's shared store, so dropping them yields a restored venv that uv
		// rejects as invalid and refuses to repair in place. The link target
		// is recorded verbatim, including one that points outside the tree.
		target, err := dir.Readlink(name)
		if err != nil {
			return fmt.Errorf("read link %s: %w", p, err)
		}
		return w.tw.WriteHeader(&tar.Header{
			Name:     archived,
			Linkname: target,
			Mode:     0o777,
			Typeflag: tar.TypeSymlink,
			ModTime:  fi.ModTime(),
		})
	default:
		return nil // skip sockets/devices
	}
}

// openRegularAt is openRegular for the entry name in the open directory d,
// with p its path for errors. os.Root would follow a symlink swapped in for
// the file as long as it stays in the tree, so the file is opened with openat
// and O_NOFOLLOW instead, which follows no link at all.
func openRegularAt(d *os.File, name, p string) (*os.File, error) {
	raw, err := d.SyscallConn()
	if err != nil {
		return nil, err
	}
	fd := -1
	var openErr error
	notRegular := false
	if err := raw.Control(func(dirfd uintptr) {
		for {
			fd, openErr = unix.Openat(int(dirfd), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if !errors.Is(openErr, unix.EINTR) {
				break
			}
		}
		if openErr != nil {
			var st unix.Stat_t
			notRegular = unix.Fstatat(int(dirfd), name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT != unix.S_IFREG
		}
	}); err != nil {
		return nil, err
	}
	if notRegular {
		return nil, errNotRegular
	}
	if openErr != nil {
		return nil, &fs.PathError{Op: "openat", Path: p, Err: openErr}
	}
	f := os.NewFile(uintptr(fd), p)
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = errNotRegular
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func closeAll(tw *tar.Writer, gz *gzip.Writer, out *os.File) {
	_ = tw.Close()
	_ = gz.Close()
	_ = out.Close()
}
