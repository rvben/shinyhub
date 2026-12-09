package api

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/db"
	"github.com/rvben/shinyhub/internal/dbtest"
)

// A failed write leaves the deployment pending until a retry lands, so it
// must reach the log with the deployment it concerns.
func TestFailDeploymentLogsAFailedWrite(t *testing.T) {
	store := dbtest.New(t)
	s := &Server{store: store}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	s.failDeployment(42, "bundle content digest could not be established")

	out := buf.String()
	for _, want := range []string{"level=ERROR", "deployment_id=42", "bundle content digest could not be established", "err="} {
		if !strings.Contains(out, want) {
			t.Fatalf("log lacks %q:\n%s", want, out)
		}
	}
}

// Every pending deployment the API ends as failed goes through failDeployment
// or checks the error itself; a discarded write hides a deployment stuck
// pending.
func TestNoDeploymentFailureWriteIsDiscarded(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checkedWrite := regexp.MustCompile(`if \w+ := s\.store\.FailDeployment`)
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		checked++
		for n, line := range strings.Split(string(src), "\n") {
			// Both store methods count: FailDeployment is FailDeploymentWithReason
			// with no reason. A call is acceptable only where its error is bound
			// on the same line.
			if !strings.Contains(line, "s.store.FailDeployment") {
				continue
			}
			if !checkedWrite.MatchString(line) {
				t.Errorf("%s:%d does not check the error of a deployment failure write; use s.failDeployment", f, n+1)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no source files were scanned")
	}
}

// A deployment the API ended as failed stays pending when that write fails,
// and a pending row holds off elastic workers, schedule admission and the
// next deploy. The server keeps retrying the write so the row does not wait
// for a restart once the database accepts writes again.
func TestFailDeploymentRetriesAFailedWriteUntilItLands(t *testing.T) {
	srv, app := newScaleTestServer(t, "stuck-pending", 1, &config.Config{})
	t.Cleanup(srv.Close)
	srv.failDeploymentRetryBase = time.Millisecond
	pending, err := srv.store.BeginDeployment(app.ID, "candidate", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	drop := installDBFailureTrigger(t, srv.store, dbFailureTrigger{
		name: "fail_deployment_write", table: "deployments", event: "UPDATE",
		condition: fmt.Sprintf("NEW.id = %d AND NEW.status = 'failed'", pending.ID),
	})

	srv.failDeployment(pending.ID, "previous generation still draining")

	if stuck, err := srv.store.HasPendingDeployment(app.ID); err != nil || !stuck {
		t.Fatalf("HasPendingDeployment while the write fails = %v, %v; want true (the fault must bite)", stuck, err)
	}
	drop()
	deadline := time.Now().Add(5 * time.Second)
	for {
		dep, err := srv.store.GetDeploymentByID(pending.ID)
		if err != nil {
			t.Fatal(err)
		}
		if dep.Status == db.DeploymentFailed {
			var reason string
			if err := srv.store.DB().QueryRow(`SELECT failure_reason FROM deployments WHERE id = ?`, pending.ID).Scan(&reason); err != nil {
				t.Fatal(err)
			}
			if reason != "previous generation still draining" {
				t.Fatalf("failure reason = %q", reason)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("deployment still %q after the database recovered; want failed without a restart", dep.Status)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if stuck, err := srv.store.HasPendingDeployment(app.ID); err != nil || stuck {
		t.Fatalf("HasPendingDeployment after recovery = %v, %v; want false", stuck, err)
	}
}

// Close stops a retry that can never land, so shutdown is not held up by a
// database that stays broken.
func TestFailDeploymentRetryStopsOnClose(t *testing.T) {
	srv, app := newScaleTestServer(t, "stuck-pending-close", 1, &config.Config{})
	srv.failDeploymentRetryBase = time.Millisecond
	pending, err := srv.store.BeginDeployment(app.ID, "candidate", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	installDBFailureTrigger(t, srv.store, dbFailureTrigger{
		name: "fail_deployment_write", table: "deployments", event: "UPDATE",
		condition: fmt.Sprintf("NEW.id = %d", pending.ID),
	})
	srv.failDeployment(pending.ID, "never lands")
	done := make(chan struct{})
	go func() { srv.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return while a failure write kept failing")
	}
}

// Close also ends a retry that is waiting for the database, here for a
// connection another caller holds, rather than waiting for the database.
func TestFailDeploymentRetryWaitingForTheDatabaseStopsOnClose(t *testing.T) {
	srv, app := newScaleTestServer(t, "stuck-pending-busy", 1, &config.Config{})
	srv.failDeploymentRetryBase = 20 * time.Millisecond
	pending, err := srv.store.BeginDeployment(app.ID, "candidate", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	installDBFailureTrigger(t, srv.store, dbFailureTrigger{
		name: "fail_deployment_write", table: "deployments", event: "UPDATE",
		condition: fmt.Sprintf("NEW.id = %d", pending.ID),
	})
	srv.failDeployment(pending.ID, "never lands")

	// An unread result set keeps the store's only connection, so a retry
	// waits for the database until the rows are closed.
	rows, err := srv.store.DB().Query("SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rows.Close() })
	// Retries run at 20, 60, 140 and 300 ms; at least one of them meets the
	// held connection and waits for it.
	time.Sleep(400 * time.Millisecond)

	start := time.Now()
	done := make(chan struct{})
	go func() { srv.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("Close took %s: it waited for a retry's database wait instead of ending it", took)
	}
}
