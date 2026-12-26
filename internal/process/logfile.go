package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rvben/shinyhub/internal/logstream"
)

// fanoutLogWriter makes the local capped file the primary runtime sink and
// mirrors successful bytes to shared storage. Shared failures are reported but
// never propagated through Write: stdout persistence must not affect process
// health, and the shared writer owns bounded retry buffering.
type fanoutLogWriter struct {
	local  io.WriteCloser
	shared io.WriteCloser
	run    LogRun
}

func (w *fanoutLogWriter) Write(p []byte) (int, error) {
	n, err := w.local.Write(p)
	if n > 0 {
		if _, sharedErr := w.shared.Write(p[:n]); sharedErr != nil {
			slog.Error("manager: mirror app log", "slug", w.run.Slug, "idx", w.run.ReplicaIndex, "run_id", w.run.RunID, "err", sharedErr)
		}
	}
	return n, err
}

func (w *fanoutLogWriter) Close() error {
	localErr := w.local.Close()
	sharedErr := w.shared.Close()
	if sharedErr != nil {
		slog.Error("manager: flush shared app log", "slug", w.run.Slug, "idx", w.run.ReplicaIndex, "run_id", w.run.RunID, "err", sharedErr)
	}
	return errors.Join(localErr, sharedErr)
}

// DefaultLogMaxSize is the per-app log file size cap (5 MB). When exceeded,
// the file is rotated to app.log.1 and a fresh file is started.
const DefaultLogMaxSize = 5 << 20

// rotateBackoff bounds how often a failed rotation is retried. Without it a
// persistent failure (EMFILE, ENOSPC, EACCES) is retried on every subsequent
// oversized write; with it, one retry every 30s.
const rotateBackoff = 30 * time.Second

// writeRetryInterval bounds how often a log that cannot be written is tried
// again. Output that arrives in between is counted and dropped.
const writeRetryInterval = time.Second

// LogFile is a size-capped, append-only log destination for one app process.
// It implements io.WriteCloser and is safe for concurrent writes from the
// stdout and stderr goroutines that the OS spawns when cmd.Stdout and
// cmd.Stderr are both set to the same writer.
//
// A file that cannot be written (a full disk, an I/O error) is never the
// writer's problem: an error returned to the loop that copies a process's
// output would end that loop, close the pipe, and kill the process at its next
// print. Write reports success, drops what does not fit, and keeps trying. The
// log says how many bytes are missing as soon as it can be written again.
type LogFile struct {
	mu      sync.Mutex
	file    *os.File
	path    string
	backup  string
	size    int64
	maxSize int64

	// pendingNext and onBackup track a rotation that renamed the current
	// file to <path>.1 but could not rename its replacement into place.
	// file keeps writing to the backup until a later retry renames
	// pendingNext's file into <path> and swaps it in.
	pendingNext    *os.File
	onBackup       bool
	rotateFailedAt time.Time

	// failing holds from the first write that fails until one succeeds in
	// full, which retryWrite sees to. lost counts the bytes dropped since the
	// log last said so, and writeErr is why.
	failing  bool
	lost     int64
	writeErr error
	// midLine reports that the file ends in an unfinished line.
	midLine bool
	closed  bool

	// rename and openFile are injection points so tests can simulate
	// rotation failures (EMFILE, ENOSPC, EACCES) deterministically instead
	// of relying on filesystem permission tricks.
	rename   func(oldpath, newpath string) error
	openFile func(name string, flag int, perm os.FileMode) (*os.File, error)
	write    func(f *os.File, p []byte) (int, error)
	now      func() time.Time
}

// OpenLogFile opens or creates the log file at path for appending.
func OpenLogFile(path string, maxSize int64) (*LogFile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &LogFile{
		file:     f,
		path:     path,
		backup:   path + ".1",
		size:     info.Size(),
		maxSize:  maxSize,
		rename:   os.Rename,
		openFile: os.OpenFile,
		write:    (*os.File).Write,
		now:      time.Now,
	}, nil
}

// Write implements io.Writer. Rotates when the size cap would be exceeded,
// except when the file is still empty (a single write larger than maxSize is
// written in place rather than rotating a file with nothing in it) or a
// previous rotation attempt is still within its backoff window. It fails only
// when the log is closed; see LogFile for a file that cannot be written.
func (l *LogFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, os.ErrClosed
	}
	if l.failing {
		l.lost += int64(len(p))
		return len(p), nil
	}
	l.append(p)
	return len(p), nil
}

// append writes p, preceded by a note about output lost before it, and accounts
// for what could not be written. Must be called with l.mu held.
func (l *LogFile) append(p []byte) {
	if l.size > 0 && l.size+int64(len(p)) > l.maxSize && l.rotateReady() {
		l.rotate()
	}
	data := p
	noteLen := 0
	if l.lost > 0 {
		note := fmt.Sprintf("shinyhub: lost %d bytes of output here because the log could not be written (%v)\n", l.lost, l.writeErr)
		if l.midLine {
			note = "\n" + note
		}
		noteLen = len(note)
		data = append([]byte(note), p...)
	}
	n, err := l.write(l.file, data)
	if n > 0 {
		l.size += int64(n)
		l.midLine = data[n-1] != '\n'
	}
	if err == nil {
		if l.failing {
			slog.Info("log is written again", "path", l.path, "lost_bytes", l.lost)
		}
		l.failing, l.lost, l.writeErr = false, 0, nil
		return
	}
	if !l.failing {
		slog.Warn("log cannot be written; output is dropped until it can", "path", l.path, "err", err)
	}
	if n >= noteLen {
		// The note is in the log, so only what follows it is missing.
		l.lost = int64(len(data) - n)
	} else {
		l.lost += int64(len(p))
	}
	l.failing, l.writeErr = true, err
	time.AfterFunc(writeRetryInterval, l.retryWrite)
}

// retryWrite tries a log that could not be written again, so that it says what
// is missing even when the process prints nothing more.
func (l *LogFile) retryWrite() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed && l.failing {
		l.append(nil)
	}
}

// rotateReady reports whether enough time has passed since the last failed
// rotation attempt to retry, so a persistent failure backs off instead of
// retrying on every write.
func (l *LogFile) rotateReady() bool {
	return l.rotateFailedAt.IsZero() || l.now().Sub(l.rotateFailedAt) >= rotateBackoff
}

// rotate replaces the current file with a fresh one, retaining exactly one
// backup at <path>.1. It never closes the handle currently being written to
// before a replacement is ready, and a failed attempt never destroys an
// existing backup that a completed rotation did not earn.
//
// A first attempt opens the replacement before touching <path>: (1) create
// <path>.next; (2) rename <path> to <path>.1; (3) rename <path>.next to
// <path>. Only after (3) succeeds does it close the old handle and swap in
// the new one. A failure at (1) leaves the current file and any existing
// backup untouched. A failure at (2) removes the now-orphaned <path>.next
// and leaves the existing backup untouched. A failure at (3) first tries to
// roll step (2) back by renaming <path>.1 to <path> again, so the live log
// stays at the path readers open; the handle keeps writing to the same file
// either way. Only if that rollback also fails is the current file left at
// <path>.1, with <path>.next kept open so a later retry only repeats step
// (3) instead of recreating it.
// Must be called with l.mu held.
func (l *LogFile) rotate() {
	next := l.path + ".next"

	if l.onBackup {
		// Steps (1) and (2) already happened: the retained handle already
		// writes to what is now the backup, and pendingNext already holds
		// the open replacement. Retry only step (3).
		if err := l.rename(next, l.path); err != nil {
			l.rotateFailedAt = l.now()
			if l.rollBackToPrimary() {
				l.discardPendingNext()
			}
			return
		}
		old := l.file
		l.file = l.pendingNext
		l.pendingNext = nil
		l.onBackup = false
		l.size = 0
		l.midLine = false
		l.rotateFailedAt = time.Time{}
		old.Close()
		return
	}

	pending, err := l.openFile(next, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		l.rotateFailedAt = l.now()
		return
	}
	if err := l.rename(l.path, l.backup); err != nil {
		pending.Close()
		os.Remove(next)
		l.rotateFailedAt = l.now()
		return
	}
	if err := l.rename(next, l.path); err != nil {
		l.rotateFailedAt = l.now()
		l.pendingNext = pending
		if l.rollBackToPrimary() {
			l.discardPendingNext()
			return
		}
		l.onBackup = true
		return
	}
	old := l.file
	l.file = pending
	l.size = 0
	l.midLine = false
	l.rotateFailedAt = time.Time{}
	old.Close()
}

// rollBackToPrimary undoes step (2) of a rotation whose step (3) failed by
// renaming the current file from <path>.1 back to <path>, so readers of the
// primary path keep seeing the live log. It reports whether the rename
// succeeded. Must be called with l.mu held.
func (l *LogFile) rollBackToPrimary() bool {
	return l.rename(l.backup, l.path) == nil
}

// discardPendingNext closes and removes the unused rotation replacement after
// a rollback, leaving no half-finished rotation behind. Must be called with
// l.mu held.
func (l *LogFile) discardPendingNext() {
	if l.pendingNext != nil {
		l.pendingNext.Close()
		l.pendingNext = nil
	}
	os.Remove(l.path + ".next")
	l.onBackup = false
}

// Close flushes and closes the underlying file, plus a rotation replacement
// left open by an unfinished retry so it is never leaked. Output that is
// missing and not accounted for in the log gets its note now if it can.
func (l *LogFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed && l.lost > 0 {
		l.append(nil)
		if l.failing {
			slog.Info("log closed while it could not be written", "path", l.path, "lost_bytes", l.lost)
		}
	}
	l.closed = true
	if l.pendingNext != nil {
		l.pendingNext.Close()
		l.pendingNext = nil
	}
	return l.file.Close()
}

// LogReader reads from an app log file on disk. Its Tail and Follow methods
// open independent read handles so they work regardless of whether the write
// side (LogFile) is open or closed.
type LogReader struct {
	path string
	// snapshot identifies the file the last SnapshotTail read, which is the
	// file its cursor belongs to.
	snapshot atomic.Pointer[os.FileInfo]
}

// LogSource describes one retained replica log on local storage. Replica log
// files outlive their process-manager entries (for example after scale-down),
// so discovery deliberately comes from disk rather than the live process pool.
type LogSource struct {
	RunID      string
	Index      int
	SizeBytes  int64
	ModifiedAt time.Time
}

const logRunsDir = "logs"

func logRunFilename(index int, runID string) string {
	return "replica-" + strconv.Itoa(index) + "-" + runID + ".log"
}

func logRunPath(appsDir, slug string, index int, runID string) string {
	return filepath.Join(appsDir, slug, logRunsDir, logRunFilename(index, runID))
}

func parseLogRunFile(name string) (index int, runID string, backup bool, ok bool) {
	switch {
	case strings.HasSuffix(name, ".log.1"):
		backup = true
		name = strings.TrimSuffix(name, ".log.1")
	case strings.HasSuffix(name, ".log"):
		name = strings.TrimSuffix(name, ".log")
	default:
		return 0, "", false, false
	}
	if !strings.HasPrefix(name, "replica-") {
		return 0, "", false, false
	}
	body := strings.TrimPrefix(name, "replica-")
	cut := strings.IndexByte(body, '-')
	if cut <= 0 {
		return 0, "", false, false
	}
	index, err := strconv.Atoi(body[:cut])
	runID = body[cut+1:]
	if err != nil || index < 0 || !validLogRunID(runID) {
		return 0, "", false, false
	}
	return index, runID, backup, true
}

// ListLogRuns returns immutable run files newest-first. The UUID is kept in the
// filename so history remains readable even while the database is unavailable,
// and the replica index allows latest-run compatibility lookup after restart.
func ListLogRuns(appsDir, slug string) ([]LogSource, error) {
	dir := filepath.Join(appsDir, slug, logRunsDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []LogSource{}, nil
		}
		return nil, err
	}
	sources := make([]LogSource, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		index, runID, backup, ok := parseLogRunFile(name)
		if entry.IsDir() || !ok || backup {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		sources = append(sources, LogSource{
			RunID: runID, Index: index, SizeBytes: info.Size(), ModifiedAt: info.ModTime(),
		})
	}
	sort.Slice(sources, func(i, j int) bool {
		if sources[i].ModifiedAt.Equal(sources[j].ModifiedAt) {
			return sources[i].RunID > sources[j].RunID
		}
		return sources[i].ModifiedAt.After(sources[j].ModifiedAt)
	})
	return sources, nil
}

// PruneLogRunFiles removes immutable primary and rotated files whose run IDs no
// longer exist in the database. It ignores legacy app-N.log files, malformed
// names, symlinks, and non-regular files.
func PruneLogRunFiles(appsDir string, retained map[string]struct{}) (int, error) {
	apps, err := os.ReadDir(appsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	removed := 0
	var errs []error
	for _, app := range apps {
		if !app.IsDir() {
			continue
		}
		dir := filepath.Join(appsDir, app.Name(), logRunsDir)
		files, err := os.ReadDir(dir)
		if err != nil {
			if !os.IsNotExist(err) {
				errs = append(errs, fmt.Errorf("read %s: %w", dir, err))
			}
			continue
		}
		for _, file := range files {
			_, runID, _, ok := parseLogRunFile(file.Name())
			if !ok || file.IsDir() {
				continue
			}
			if _, keep := retained[runID]; keep {
				continue
			}
			info, err := file.Info()
			if err != nil || !info.Mode().IsRegular() {
				if err != nil {
					errs = append(errs, fmt.Errorf("stat %s: %w", filepath.Join(dir, file.Name()), err))
				}
				continue
			}
			path := filepath.Join(dir, file.Name())
			if err := os.Remove(path); err != nil {
				errs = append(errs, fmt.Errorf("remove %s: %w", path, err))
				continue
			}
			removed++
		}
	}
	return removed, errors.Join(errs...)
}

func validLogRunID(runID string) bool {
	if len(runID) != 36 {
		return false
	}
	for i, r := range runID {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if r != '-' {
				return false
			}
			continue
		}
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// ListLogSources returns the primary replica log files retained for an app,
// ordered by replica index. Rotated .log.1 backups are an implementation detail
// of the primary stream and are not returned as separate replicas.
func ListLogSources(appsDir, slug string) ([]LogSource, error) {
	dir := filepath.Join(appsDir, slug)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []LogSource{}, nil
		}
		return nil, err
	}

	sources := make([]LogSource, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "app-") || !strings.HasSuffix(name, ".log") {
			continue
		}
		raw := strings.TrimSuffix(strings.TrimPrefix(name, "app-"), ".log")
		index, err := strconv.Atoi(raw)
		if err != nil || index < 0 {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		sources = append(sources, LogSource{
			Index: index, SizeBytes: info.Size(), ModifiedAt: info.ModTime(),
		})
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Index < sources[j].Index })
	return sources, nil
}

// NewLogReader creates a reader for the log file at path.
func NewLogReader(path string) *LogReader {
	return &LogReader{path: path}
}

// ReadAll returns the byte-exact contents of the currently retained primary
// log. LogFile bounds this file to DefaultLogMaxSize; callers that need a
// human-oriented tail should continue to use Tail so they avoid reading it all.
func (r *LogReader) ReadAll() ([]byte, error) {
	return os.ReadFile(r.path)
}

// SnapshotTail returns a tail and the exact file cursor captured with it. A
// follower starting from that cursor cannot miss output written after this
// snapshot, unlike a separate Tail followed by a fresh end-of-file lookup.
func (r *LogReader) SnapshotTail(n int) ([]logstream.Record, int64, error) {
	f, err := os.Open(r.path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	r.snapshot.Store(&info)
	end := info.Size()
	if n <= 0 || end == 0 {
		return nil, end, nil
	}

	// Find the exact suffix before allocating it. A reusable scan buffer
	// avoids retaining every chunk of a long line alongside the final text.
	const chunkSize = 32 * 1024
	chunk := make([]byte, min(int64(chunkSize), end))
	pos, start := end, int64(0)
	lines := 0
	found := false
	for pos > 0 && !found {
		read := min(int64(len(chunk)), pos)
		pos -= read
		data := chunk[:read]
		if _, err := f.ReadAt(data, pos); err != nil {
			return nil, 0, err
		}
		for i := len(data) - 1; i >= 0; i-- {
			if data[i] != '\n' {
				continue
			}
			// A trailing newline terminates the last record, not an empty one.
			if pos+int64(i)+1 == end {
				continue
			}
			lines++
			if lines == n {
				start = pos + int64(i) + 1
				found = true
				break
			}
		}
	}
	// Ordinary tails fit in the scan buffer: reuse those bytes instead of
	// issuing a second read and allocating a builder/copy buffer.
	if end-pos <= int64(len(chunk)) {
		return logstream.RecordsFromBytes(chunk[start-pos:end-pos], start), end, nil
	}
	// Builder.String shares the final backing storage with the returned lines.
	// No mutable byte buffer escapes and each record retains its exact cursor.
	var text strings.Builder
	text.Grow(int(end - start))
	if _, err := io.CopyN(&text, io.NewSectionReader(f, start, end-start), end-start); err != nil {
		return nil, 0, err
	}
	records := logstream.RecordsFromString(text.String(), start)
	return records, end, nil
}

// Tail returns the last n lines from the log file in chronological order. It
// reads backward from the end in chunks, so the work is proportional to the
// size of the returned tail rather than the whole (up to multi-MB) file - the
// hot path for the log viewer and every new SSE follow connection.
func (r *LogReader) Tail(n int) ([]string, error) {
	if n <= 0 {
		return nil, nil
	}
	records, _, err := r.SnapshotTail(n)
	if err != nil {
		return nil, err
	}
	lines := make([]string, len(records))
	for i, record := range records {
		lines[i] = record.Line
	}
	return lines, nil
}

// followReadHeadroom accommodates one unusually long line written to the log
// between the stat that measures how many new bytes are available and the
// read that follows it.
const followReadHeadroom = 64 * 1024

// maxLogFollowRead bounds one poll's read when the available-bytes stat
// cannot be trusted (a Stat error on this iteration). The per-app log size
// cap is operator-configurable (see Manager.SetLogMaxSize), so this fallback
// stays generous rather than tied to DefaultLogMaxSize.
const maxLogFollowRead = 64 << 20

// FollowFrom sends records written strictly after offset. It keeps the file it
// is reading open, so when a rotation renames that file away the rest of it is
// still delivered before the follower continues at the start of its successor.
// GapBefore marks a record that follows output the follower could not read: the
// file was truncated, or more than one rotation happened between two polls.
func (r *LogReader) FollowFrom(ctx context.Context, offset int64, records chan<- logstream.Record) {
	gapBeforeNext := false

	// drain sends everything f holds beyond offset. It reports whether f was
	// read to the end and whether the follower should go on.
	drain := func(f *os.File) (complete, ok bool) {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return false, true
		}
		// Size the read to what is available now, so one poll keeps up
		// whatever the configured per-app log size cap is.
		limit := int64(maxLogFollowRead)
		if info, err := f.Stat(); err == nil {
			limit = max(info.Size()-offset, 0) + followReadHeadroom
		}
		data, err := io.ReadAll(io.LimitReader(f, limit))
		if err != nil {
			return false, true
		}
		for _, record := range logstream.RecordsFromBytes(data, offset) {
			record.GapBefore = gapBeforeNext
			select {
			case records <- record:
				offset = record.EndOffset
				gapBeforeNext = false
			case <-ctx.Done():
				return false, false
			}
		}
		return int64(len(data)) < limit, true
	}

	var cur *os.File
	defer func() {
		if cur != nil {
			cur.Close()
		}
	}()

	// A single Ticker reused across iterations avoids the per-iteration timer
	// allocation (and goroutine) that time.After would leak over a long-lived
	// follow session.
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		// Look up the primary before reading the held file. Once the path names
		// another file the held one gets no more writes, so the read below is
		// its last. A missing path is a rotation in progress: keep reading the
		// held file, which is still the live one.
		next, nextInfo := openLogForFollow(r.path)
		if cur == nil {
			if next == nil {
				continue
			}
			snapshot := r.snapshot.Load()
			if snapshot == nil || os.SameFile(*snapshot, nextInfo) {
				cur, next = next, nil
				if nextInfo.Size() < offset {
					offset = 0
					gapBeforeNext = true
				}
			} else if backup, info := openLogForFollow(r.path + ".1"); backup != nil && os.SameFile(*snapshot, info) {
				// The file the cursor belongs to was rotated away since the
				// snapshot: finish it before going on with its successor.
				cur = backup
			} else {
				if backup != nil {
					backup.Close()
				}
				cur, next = next, nil
				offset = 0
				gapBeforeNext = true
			}
		}

		skipped := false
		if next != nil {
			curInfo, err := cur.Stat()
			if err == nil && os.SameFile(curInfo, nextInfo) {
				next.Close()
				next = nil
				if curInfo.Size() < offset {
					offset = 0
					gapBeforeNext = true
				}
			} else {
				// One rotation leaves the held file as the backup. Anything
				// else there means a whole file came and went unread. Look
				// before the read below, which can take as long as the
				// receiver does: a rotation in that time loses nothing,
				// because both files are open.
				backup, statErr := os.Stat(r.path + ".1")
				skipped = err != nil || statErr != nil || !os.SameFile(curInfo, backup)
			}
		}
		complete, ok := drain(cur)
		if ok && next != nil {
			if !complete || skipped {
				gapBeforeNext = true
			}
			cur.Close()
			cur, next = next, nil
			offset = 0
			_, ok = drain(cur)
		}
		if !ok {
			if next != nil {
				next.Close()
			}
			return
		}
	}
}

// openLogForFollow opens the log at path together with its identity, or
// returns nil when either is unavailable.
func openLogForFollow(path string) (*os.File, os.FileInfo) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil
	}
	return f, info
}
