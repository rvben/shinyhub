package jobs

import (
	"context"
	"errors"
	"golang.org/x/sys/unix"
	"testing"
	"time"
)

func TestPublicationTryReadYieldsToActiveAndQueuedWriters(t *testing.T) {
	gate := &publicationGate{}
	if !gate.TryRLock() {
		t.Fatal("idle gate rejected reader")
	}
	gate.RUnlock()
	gate.RWMutex.Lock()
	if gate.TryRLock() {
		t.Fatal("reader passed active writer")
	}
	gate.RWMutex.Unlock()
	// A queued writer holds admission until its exclusive read/write lock can
	// be taken. Try readers must not overtake it even while only readers run.
	gate.RWMutex.RLock()
	gate.admission.Lock()
	if gate.TryRLock() {
		t.Fatal("reader overtook queued writer")
	}
	gate.admission.Unlock()
	gate.RWMutex.RUnlock()
	if !gate.TryRLock() {
		t.Fatal("failed try leaked admission")
	}
	gate.RUnlock()
}

func TestTryCompatibleBootGateHonorsCrossProcessWriter(t *testing.T) {
	// A writer that lets the serving deployment start holds only the writer lock
	// exclusively, so the strict gate must honor either file on its own.
	for _, kind := range []string{"publication", "writers"} {
		t.Run(kind, func(t *testing.T) {
			m := &Manager{
				publicationGates: map[int64]*publicationGate{}, writerGates: map[int64]*publicationGate{},
				publicationLockDir: t.TempDir(),
			}
			// An independent file description stands in for another process.
			release, _, err := acquireFileLockContext(context.Background(), m.lockPath(1, kind), unix.LOCK_EX, kind)
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, err = m.TryAcquireCompatibleConsumerBootGate(1)
			release()
			if !errors.Is(err, ErrConsumerBootBusy) || time.Since(start) > time.Second {
				t.Fatalf("busy gate: %v", err)
			}
			// Prove the rejected try released every local read side and file.
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			releaseAll, err := m.AcquirePublicationRecoveryFences(ctx, []int64{1})
			if err != nil {
				t.Fatal(err)
			}
			releaseAll()
		})
	}
}

// timerFirstContext ends the moment a wait asks for its Done channel, and lets
// that wait's next poll come before the cancellation is noticed.
type timerFirstContext struct {
	context.Context
	end func()
}

func (c timerFirstContext) Done() <-chan struct{} {
	c.end()
	return nil
}

// Shutdown abandons a completed run that still waits for a starting consumer.
// If that consumer lets go right afterwards, the wait can win the lock, and the
// run would publish although shutdown has already reported it as abandoned.
func TestAwaitStartingConsumersRejectsALockWonAfterTheWaitEnded(t *testing.T) {
	m := &Manager{
		publicationGates: map[int64]*publicationGate{}, writerGates: map[int64]*publicationGate{},
		publicationLockDir: t.TempDir(),
	}
	gate := m.publicationGateFor(1)
	gate.RLock()
	releaseFiles, file, err := m.acquirePublicationFileLockContext(context.Background(), 1, unix.LOCK_SH)
	if err != nil {
		t.Fatal(err)
	}
	w := &publicationWriter{
		shared: true, gate: gate, publicationFile: file,
		unlockGate: gate.RUnlock, releaseFiles: releaseFiles, releaseWriter: func() {},
	}
	// An independent file description stands in for a consumer in another process.
	releaseConsumer, _, err := m.acquirePublicationFileLockContext(context.Background(), 1, unix.LOCK_SH)
	if err != nil {
		t.Fatal(err)
	}
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = w.awaitStartingConsumers(timerFirstContext{Context: parent, end: func() { cancel(); releaseConsumer() }})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("wait that ended before the lock was won = %v, want %v", err, context.Canceled)
	}
	w.release()
	ctx, cancelFences := context.WithTimeout(context.Background(), time.Second)
	defer cancelFences()
	releaseAll, err := m.AcquirePublicationRecoveryFences(ctx, []int64{1})
	if err != nil {
		t.Fatalf("abandoned wait kept a fence: %v", err)
	}
	releaseAll()
}

// Startup holds these fences for every app at once, so an app may cost no more
// descriptors than it needs. The writer lock is only the way in: the publication
// lock alone keeps out writers and consumers, of this process and of others.
func TestRecoveryFencesHoldTwoFilesPerApp(t *testing.T) {
	dir := t.TempDir()
	newManager := func() *Manager {
		return &Manager{
			publicationGates: map[int64]*publicationGate{}, writerGates: map[int64]*publicationGate{},
			publicationLockDir: dir,
		}
	}
	m, other := newManager(), newManager()
	release, err := m.AcquirePublicationRecoveryFences(context.Background(), []int64{1})
	if err != nil {
		t.Fatal(err)
	}
	held := func(kind string) bool {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // one attempt, no waiting
		free, _, err := acquireFileLockContext(ctx, m.lockPath(1, kind), unix.LOCK_EX, kind)
		if err == nil {
			free()
			return false
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		return true
	}
	for kind, want := range map[string]bool{"jobs": true, "publication": true, "writers": false} {
		if got := held(kind); got != want {
			t.Errorf("%s lock held = %v, want %v", kind, got, want)
		}
	}
	for name, manager := range map[string]*Manager{"same process": m, "other process": other} {
		if _, err := manager.TryAcquireCompatibleConsumerBootGate(1); !errors.Is(err, ErrConsumerBootBusy) {
			t.Errorf("%s: consumer start during recovery: %v, want busy", name, err)
		}
	}
	release()
	for _, kind := range []string{"jobs", "publication", "writers"} {
		if held(kind) {
			t.Errorf("%s lock is still held after release", kind)
		}
	}
	again, err := m.AcquirePublicationRecoveryFences(context.Background(), []int64{1})
	if err != nil {
		t.Fatal(err)
	}
	again()
}
