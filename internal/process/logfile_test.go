package process

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/logstream"
)

// writeFile writes raw bytes to a fresh log path and returns a reader for it.
func tailReaderWith(t *testing.T, content string) *LogReader {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return NewLogReader(path)
}

func eqLines(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d lines %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("line %d = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

func TestListLogSources_ReturnsPrimaryReplicaLogsInIndexOrder(t *testing.T) {
	appsDir := t.TempDir()
	dir := filepath.Join(appsDir, "demo")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"app-2.log":        "two\n",
		"app-0.log":        "zero\n",
		"app-2.log.1":      "rotated\n",
		"app-nope.log":     "ignored\n",
		"deploy-hooks.log": "ignored\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	got, err := ListLogSources(appsDir, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d sources: %+v", len(got), got)
	}
	if got[0].Index != 0 || got[1].Index != 2 {
		t.Fatalf("source order = %+v, want indices 0,2", got)
	}
	if got[0].SizeBytes != int64(len("zero\n")) || got[1].SizeBytes != int64(len("two\n")) {
		t.Fatalf("source sizes = %+v", got)
	}
}

func TestListLogSources_MissingAppDirectoryIsEmpty(t *testing.T) {
	got, err := ListLogSources(t.TempDir(), "missing")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("got %#v, want an empty non-nil slice", got)
	}
}

func TestPruneLogRunFilesRemovesOnlyUnretainedImmutableFiles(t *testing.T) {
	appsDir := t.TempDir()
	dir := filepath.Join(appsDir, "demo", logRunsDir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	keepID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	pruneID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	for _, name := range []string{
		logRunFilename(0, keepID), logRunFilename(0, keepID) + ".1",
		logRunFilename(1, pruneID), logRunFilename(1, pruneID) + ".1",
		"replica-1-not-a-run.log", "notes.txt",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("log\n"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	legacy := filepath.Join(appsDir, "demo", "app-1.log")
	if err := os.WriteFile(legacy, []byte("legacy\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(appsDir, "outside.log")
	if err := os.WriteFile(outside, []byte("outside\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(dir, logRunFilename(2, pruneID))
	if err := os.Symlink(outside, symlink); err != nil {
		t.Fatal(err)
	}

	removed, err := PruneLogRunFiles(appsDir, map[string]struct{}{keepID: {}})
	if err != nil || removed != 2 {
		t.Fatalf("PruneLogRunFiles = %d, %v, want 2", removed, err)
	}
	for _, path := range []string{
		filepath.Join(dir, logRunFilename(0, keepID)),
		filepath.Join(dir, logRunFilename(0, keepID)+".1"),
		filepath.Join(dir, "replica-1-not-a-run.log"),
		filepath.Join(dir, "notes.txt"), legacy, outside, symlink,
	} {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("preserved path %s: %v", path, err)
		}
	}
	for _, path := range []string{
		filepath.Join(dir, logRunFilename(1, pruneID)),
		filepath.Join(dir, logRunFilename(1, pruneID)+".1"),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("pruned path still exists: %s", path)
		}
	}
}

// TestParseLogRunFile_AcceptsIndexAbove255 pins that the replica index parsed
// from a run filename is not capped at a byte's range. Elastic worker slot
// IDs grow monotonically per app (they are never reused, even across
// hibernation) and an app can run far more than 256 replicas over its
// lifetime, so an index above 255 must still parse. Malformed input (a
// non-numeric index) is still rejected.
func TestParseLogRunFile_AcceptsIndexAbove255(t *testing.T) {
	runID := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	for _, want := range []int{255, 256, 100000} {
		name := logRunFilename(want, runID)
		index, gotRunID, backup, ok := parseLogRunFile(name)
		if !ok {
			t.Errorf("parseLogRunFile(%q) ok = false, want true", name)
			continue
		}
		if index != want || gotRunID != runID || backup {
			t.Errorf("parseLogRunFile(%q) = (%d, %q, backup=%v), want (%d, %q, backup=false)", name, index, gotRunID, backup, want, runID)
		}
	}
	if _, _, _, ok := parseLogRunFile("replica-abc-" + runID + ".log"); ok {
		t.Error("parseLogRunFile accepted a non-numeric index")
	}
}

// TestListLogRuns_IncludesAndPrunesReplicaAbove255 exercises the read and
// prune paths together: a run file for a replica index above the old 255
// cap must be visible to ListLogRuns (so it can be tailed and served) and to
// PruneLogRunFiles (so it is not retained forever once its run ID is no
// longer known to the database).
func TestListLogRuns_IncludesAndPrunesReplicaAbove255(t *testing.T) {
	appsDir := t.TempDir()
	dir := filepath.Join(appsDir, "demo", logRunsDir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	highID := "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	hugeID := "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	for _, name := range []string{
		logRunFilename(256, highID),
		logRunFilename(100000, hugeID),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("log\n"), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	got, err := ListLogRuns(appsDir, "demo")
	if err != nil {
		t.Fatal(err)
	}
	indices := map[int]bool{}
	for _, s := range got {
		indices[s.Index] = true
	}
	if !indices[256] || !indices[100000] {
		t.Fatalf("ListLogRuns = %+v, want indices 256 and 100000 present", got)
	}

	removed, err := PruneLogRunFiles(appsDir, map[string]struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 {
		t.Fatalf("PruneLogRunFiles removed = %d, want 2 (both above-255 run files must be prunable)", removed)
	}
}

// TestListLogSources_IncludesLegacyReplicaAbove255 pins that the legacy
// app-N.log discovery (pre-run-history upgrades) is not capped either, while
// negative and non-numeric suffixes are still ignored.
func TestListLogSources_IncludesLegacyReplicaAbove255(t *testing.T) {
	appsDir := t.TempDir()
	dir := filepath.Join(appsDir, "demo")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"app-256.log":    "high\n",
		"app-100000.log": "huge\n",
		"app--1.log":     "ignored\n",
		"app-nope.log":   "ignored\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}

	got, err := ListLogSources(appsDir, "demo")
	if err != nil {
		t.Fatal(err)
	}
	indices := map[int]bool{}
	for _, s := range got {
		indices[s.Index] = true
	}
	if !indices[256] || !indices[100000] {
		t.Fatalf("ListLogSources = %+v, want indices 256 and 100000 present", got)
	}
	if len(got) != 2 {
		t.Fatalf("ListLogSources = %+v, want exactly the two valid high indices (negative/non-numeric still rejected)", got)
	}
}

// TestTail_EdgeCases pins the exact line semantics Tail must preserve: last-n in
// order, files with and without a trailing newline, CRLF stripping, n larger
// than the line count, and n<=0. These guard the backward-read implementation.
func TestTail_EdgeCases(t *testing.T) {
	r := tailReaderWith(t, "a\nb\nc\n")
	if got, _ := r.Tail(2); true {
		eqLines(t, got, []string{"b", "c"})
	}
	if got, _ := r.Tail(10); true {
		eqLines(t, got, []string{"a", "b", "c"})
	}

	// No trailing newline: the final line must still be returned.
	r = tailReaderWith(t, "a\nb\nc")
	if got, _ := r.Tail(2); true {
		eqLines(t, got, []string{"b", "c"})
	}

	// CRLF endings: the trailing \r is stripped, matching bufio.Scanner.
	r = tailReaderWith(t, "a\r\nb\r\nc\r\n")
	if got, _ := r.Tail(2); true {
		eqLines(t, got, []string{"b", "c"})
	}

	// n <= 0 and empty file return nothing.
	if got, _ := tailReaderWith(t, "x\ny\n").Tail(0); got != nil {
		t.Errorf("Tail(0) = %v, want nil", got)
	}
	if got, _ := tailReaderWith(t, "").Tail(5); len(got) != 0 {
		t.Errorf("Tail on empty file = %v, want none", got)
	}
}

// TestTail_LargeFileMultiChunk forces the backward reader across many chunk
// boundaries (file far larger than the read chunk) and asserts the last n lines
// are exact - the boundary assembly is where a naive reverse reader breaks.
func TestTail_LargeFileMultiChunk(t *testing.T) {
	var sb strings.Builder
	const total = 5000
	for i := 0; i < total; i++ {
		fmt.Fprintf(&sb, "line-%05d\n", i)
	}
	r := tailReaderWith(t, sb.String())
	got, err := r.Tail(3)
	if err != nil {
		t.Fatal(err)
	}
	eqLines(t, got, []string{"line-04997", "line-04998", "line-04999"})
}

func TestLogFile_WriteAndTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")

	lf, err := OpenLogFile(path, 1<<20)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lf.Close()

	lf.Write([]byte("line one\nline two\nline three\n"))

	lr := NewLogReader(path)
	lines, err := lr.Tail(10)
	if err != nil {
		t.Fatalf("tail: %v", err)
	}
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d: %v", len(lines), lines)
	}
	if lines[0] != "line one" || lines[2] != "line three" {
		t.Errorf("unexpected lines: %v", lines)
	}
}

func TestLogFile_TailLimitsLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")

	lf, err := OpenLogFile(path, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()

	for i := 0; i < 10; i++ {
		lf.Write([]byte("line\n"))
	}

	lr := NewLogReader(path)
	lines, err := lr.Tail(3)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(lines))
	}
}

func TestLogFile_Rotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	// maxSize of 20 bytes to force rotation quickly
	lf, err := OpenLogFile(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()

	lf.Write([]byte(strings.Repeat("x", 25) + "\n"))
	lf.Write([]byte("after rotation\n"))

	// Backup file must exist after rotation
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Errorf("expected backup file to exist: %v", err)
	}

	lr := NewLogReader(path)
	lines, _ := lr.Tail(10)
	if len(lines) == 0 || lines[len(lines)-1] != "after rotation" {
		t.Errorf("expected 'after rotation' as last line, got %v", lines)
	}
}

func TestLogReader_Follow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")

	// Write initial content before the follower starts
	lf, err := OpenLogFile(path, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	lf.Write([]byte("existing\n"))

	lr := NewLogReader(path)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// The snapshot cursor sits after the existing content, so the follower
	// delivers only what is written from here on.
	_, cursor, err := lr.SnapshotTail(1)
	if err != nil {
		t.Fatal(err)
	}
	ch := make(chan logstream.Record, 10)
	go lr.FollowFrom(ctx, cursor, ch)

	lf.Write([]byte("new line\n"))

	select {
	case record := <-ch:
		if record.Line != "new line" {
			t.Errorf("expected 'new line', got %q", record.Line)
		}
	case <-ctx.Done():
		t.Error("timed out waiting for FollowFrom to deliver line")
	}
	lf.Close()
}

func TestLogReaderSnapshotCursorClosesTailFollowGap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	if err := os.WriteFile(path, []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reader := NewLogReader(path)
	records, cursor, err := reader.SnapshotTail(200)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Line != "before" || cursor != int64(len("before\n")) {
		t.Fatalf("snapshot = %+v cursor=%d", records, cursor)
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("written during handoff\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ch := make(chan logstream.Record, 2)
	go reader.FollowFrom(ctx, cursor, ch)
	select {
	case got := <-ch:
		if got.Line != "written during handoff" || got.EndOffset != int64(len("before\nwritten during handoff\n")) {
			t.Fatalf("followed record = %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for handoff output")
	}
}

func TestLogReaderFollowFromRecoversAfterRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	if err := os.WriteFile(path, []byte("a primary file longer than replacement\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reader := NewLogReader(path)
	_, cursor, err := reader.SnapshotTail(200)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("rotated\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ch := make(chan logstream.Record, 2)
	go reader.FollowFrom(ctx, cursor, ch)
	select {
	case got := <-ch:
		if got.Line != "rotated" || got.EndOffset != int64(len("rotated\n")) || !got.GapBefore {
			t.Fatalf("rotated record = %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for rotated output")
	}
}

func TestSnapshotTail_LongLinesAcrossChunks(t *testing.T) {
	line := strings.Repeat("x", 96*1024)
	for _, suffix := range []string{"", "\n"} {
		t.Run(fmt.Sprintf("trailing_newline=%t", suffix != ""), func(t *testing.T) {
			content := "discard\n" + line + "\nlast" + suffix
			records, cursor, err := tailReaderWith(t, content).SnapshotTail(2)
			if err != nil {
				t.Fatal(err)
			}
			if cursor != int64(len(content)) || len(records) != 2 {
				t.Fatalf("cursor=%d records=%d", cursor, len(records))
			}
			if records[0].Line != line || records[0].EndOffset != int64(len("discard\n")+len(line)+1) {
				t.Fatal("long line or its cursor changed across chunk boundaries")
			}
			if records[1].Line != "last" || records[1].EndOffset != cursor {
				t.Fatalf("last record = %+v", records[1])
			}
		})
	}
}

func BenchmarkSnapshotTail(b *testing.B) {
	for _, size := range []int{1024, 4 * 1024 * 1024} {
		b.Run(fmt.Sprintf("line_bytes=%d", size), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "app.log")
			if err := os.WriteFile(path, []byte(strings.Repeat("x", size)+"\n"), 0o600); err != nil {
				b.Fatal(err)
			}
			reader := NewLogReader(path)
			b.ReportAllocs()
			b.SetBytes(int64(size))
			b.ResetTimer()
			for b.Loop() {
				if _, _, err := reader.SnapshotTail(1); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// followAll collects followed records until stop is written or time runs out.
func followAll(t *testing.T, ch <-chan logstream.Record, stop string) []logstream.Record {
	t.Helper()
	deadline := time.After(5 * time.Second)
	var got []logstream.Record
	for {
		select {
		case record := <-ch:
			got = append(got, record)
			if record.Line == stop {
				return got
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %q; got %d records", stop, len(got))
		}
	}
}

// Output written between the follower's last read and a rotation sits in the
// file that was renamed away. It must be delivered, in order, before the new
// file's output, whichever of the two files is larger.
func TestLogReaderFollowFromDeliversTheTailOfARotatedFile(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after int
	}{{"new file shorter", 1}, {"new file longer", 20}} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.log")
			lf, err := OpenLogFile(path, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer lf.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ch := make(chan logstream.Record, 100)
			go NewLogReader(path).FollowFrom(ctx, 0, ch)
			write := func(line string) {
				if _, err := lf.Write([]byte(line + "\n")); err != nil {
					t.Fatal(err)
				}
			}
			write("first line of the old file")
			got := followAll(t, ch, "first line of the old file")

			want := []string{"first line of the old file", "unread one", "unread two"}
			write("unread one")
			write("unread two")
			lf.mu.Lock()
			lf.rotate()
			lf.mu.Unlock()
			for i := range tc.after {
				want = append(want, fmt.Sprintf("new file line %d", i))
				write(want[len(want)-1])
			}
			got = append(got, followAll(t, ch, want[len(want)-1])...)
			if len(got) != len(want) {
				t.Fatalf("got %+v, want lines %q", got, want)
			}
			for i, record := range got {
				if record.Line != want[i] || record.GapBefore {
					t.Fatalf("record %d = %+v, want %q without a gap", i, record, want[i])
				}
			}
		})
	}
}

// Two rotations between reads discard a whole file: only one backup is kept.
// The follower reports that loss instead of joining the pieces silently.
func TestLogReaderFollowFromReportsAFileLostToTwoRotations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	lf, err := OpenLogFile(path, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan logstream.Record, 100)
	go NewLogReader(path).FollowFrom(ctx, 0, ch)
	if _, err := lf.Write([]byte("read\n")); err != nil {
		t.Fatal(err)
	}
	followAll(t, ch, "read")

	for _, line := range []string{"kept by the open handle", "lost", "newest output, longer than the first file was"} {
		if _, err := lf.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(line, "newest") {
			break
		}
		lf.mu.Lock()
		lf.rotate()
		lf.mu.Unlock()
	}
	got := followAll(t, ch, "newest output, longer than the first file was")
	if len(got) != 2 || got[0].Line != "kept by the open handle" || got[0].GapBefore || !got[1].GapBefore {
		t.Fatalf("records = %+v", got)
	}
}

// A rotation can fall between the snapshot and the follower's first look. The
// cursor belongs to the file that was renamed away, so its unread end comes
// first and nothing is reported missing.
func TestLogReaderFollowFromFinishesTheFileOfTheSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rotations int
		want      []string
		gap       bool
	}{
		{"one rotation", 1, []string{"after the snapshot", "successor 0, longer than everything written before it"}, false},
		{"file already gone", 2, []string{"successor 1, longer than everything written before it"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.log")
			lf, err := OpenLogFile(path, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer lf.Close()
			write := func(line string) {
				if _, err := lf.Write([]byte(line + "\n")); err != nil {
					t.Fatal(err)
				}
			}
			write("before")
			reader := NewLogReader(path)
			_, cursor, err := reader.SnapshotTail(10)
			if err != nil {
				t.Fatal(err)
			}
			write("after the snapshot")
			for i := range tc.rotations {
				lf.mu.Lock()
				lf.rotate()
				lf.mu.Unlock()
				write(fmt.Sprintf("successor %d, longer than everything written before it", i))
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ch := make(chan logstream.Record, 100)
			go reader.FollowFrom(ctx, cursor, ch)
			got := followAll(t, ch, tc.want[len(tc.want)-1])
			if len(got) != len(tc.want) {
				t.Fatalf("got %+v, want lines %q", got, tc.want)
			}
			for i, record := range got {
				if record.Line != tc.want[i] || record.GapBefore != (tc.gap && i == 0) {
					t.Fatalf("record %d = %+v, want %q", i, record, tc.want[i])
				}
			}
		})
	}
}

// A slow receiver can hold the follower up for longer than a rotation takes.
// The follower already has both files open by then, so nothing is lost.
func TestLogReaderFollowFromReportsNoGapForARotationWhileItSends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	lf, err := OpenLogFile(path, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	reader := NewLogReader(path)
	_, cursor, err := reader.SnapshotTail(10)
	if err != nil {
		t.Fatal(err)
	}
	write := func(lines string) {
		if _, err := lf.Write([]byte(lines)); err != nil {
			t.Fatal(err)
		}
	}
	rotate := func() {
		lf.mu.Lock()
		defer lf.mu.Unlock()
		lf.rotate()
	}
	write("one\ntwo\n")
	rotate()
	write("three\n")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan logstream.Record)
	go reader.FollowFrom(ctx, cursor, ch)
	got := followAll(t, ch, "one")
	rotate()
	write("four\n")
	got = append(got, followAll(t, ch, "four")...)
	for i, want := range []string{"one", "two", "three", "four"} {
		if i >= len(got) || got[i].Line != want || got[i].GapBefore {
			t.Fatalf("records = %+v, want one to four without a gap", got)
		}
	}
}
