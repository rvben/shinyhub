//go:build linux

package process

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/cgreclaim"
)

// TestCgroupHasField checks the controller-list parser used by
// ensureDelegatedBase to detect a delegated/enabled memory controller. Pure file
// parsing: runs on any linux without root.
func TestCgroupHasField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cgroup.controllers")
	if err := os.WriteFile(path, []byte("cpuset cpu io memory pids\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if !cgroupHasField(path, "memory") {
		t.Error("expected memory present")
	}
	if cgroupHasField(path, "hugetlb") {
		t.Error("hugetlb must be absent")
	}
	if cgroupHasField(filepath.Join(dir, "missing"), "memory") {
		t.Error("missing file must report absent, not panic")
	}
}

// TestReadCgroupProcs checks the cgroup.procs PID parser used by drainCgroupProcs.
// Pure file parsing: runs on any linux without root.
func TestReadCgroupProcs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cgroup.procs")
	if err := os.WriteFile(path, []byte("101\n202\n303\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	pids, err := readCgroupProcs(path)
	if err != nil {
		t.Fatalf("readCgroupProcs: %v", err)
	}
	want := []int{101, 202, 303}
	if len(pids) != len(want) {
		t.Fatalf("pids = %v, want %v", pids, want)
	}
	for i := range want {
		if pids[i] != want[i] {
			t.Fatalf("pids = %v, want %v", pids, want)
		}
	}

	// Empty file: an empty cgroup yields no pids and no error.
	empty := filepath.Join(dir, "empty.procs")
	if err := os.WriteFile(empty, []byte(""), 0o600); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	if pids, err := readCgroupProcs(empty); err != nil || len(pids) != 0 {
		t.Fatalf("empty: pids=%v err=%v", pids, err)
	}
}

// TestNativeAppCgroup_Integration exercises the per-app cgroup helpers
// (setupAppCgroup, teardownAppCgroup) and NativeRuntime.Suspend end to end against
// a hand-built delegated subtree with a 200MB anon hog, asserting that Suspend
// frees the RAM, frees it again for an app that was woken and barely used without
// evicting the memory that app keeps using, and that teardown removes the cgroup. It deliberately does NOT call ensureDelegatedBase
// (which would move the test runner's own cgroup); the self-move is verified in a
// systemd-service context (N5).
//
// Gated: needs root, cgroup v2, swap, python3, and WWC_CGROUP_IT=1, so it never
// runs in normal CI. This is the moxie-verified counterpart of the macOS unit
// tests, which cannot exercise memory.reclaim.
func TestNativeAppCgroup_Integration(t *testing.T) {
	if os.Getenv("WWC_CGROUP_IT") == "" {
		t.Skip("set WWC_CGROUP_IT=1 to run (needs root, cgroup v2, swap, python3)")
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root to write a test cgroup")
	}

	// Build a delegated base by hand: a child of the v2 root with +memory in
	// subtree_control so its app children expose memory.current / memory.reclaim.
	base := filepath.Join(cgroupV2Mount, "wwc-native-gotest")
	if err := os.Mkdir(base, 0o755); err != nil && !os.IsExist(err) {
		t.Fatalf("mkdir base: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(base) })
	if err := writeCgroupFile(filepath.Join(base, "cgroup.subtree_control"), "+memory"); err != nil {
		t.Fatalf("enable +memory on base: %v (root cgroup may not delegate memory)", err)
	}

	// A python3 hog that parks on stdin, allocates + touches 200MB, and from then on
	// uses the first 4MB, the way an app uses the same pages for every page view. Parking
	// first lets us move it into the app cgroup BEFORE it allocates, so the RAM is
	// charged to the app cgroup (not wherever the test runner lives).
	const hogPy = `
import sys, time
sys.stdin.readline()
b = bytearray(200*1024*1024)
for i in range(0, len(b), 4096):
    b[i] = 1
sys.stdout.write('ready\n'); sys.stdout.flush()
end = time.time() + 60
while time.time() < end:
    for i in range(0, 4*1024*1024, 4096):
        b[i] = 1
    time.sleep(0.02)
`
	cmd := exec.Command("python3", "-u", "-c", hogPy)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // isolate the signal group
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start hog: %v", err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	dir, err := setupAppCgroup(base, "app-test-0", pid)
	if err != nil {
		t.Fatalf("setupAppCgroup: %v", err)
	}
	// Release the hog now that it is charged to the app cgroup.
	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatalf("release hog: %v", err)
	}
	time.Sleep(4 * time.Second) // let it allocate + touch

	r := NewNativeRuntime()
	r.SetSnapshot(true, 0.8)
	r.cgroupBaseReady = true
	r.appCgroups[pid] = dir
	majorFaults := func() uint64 {
		t.Helper()
		n, err := cgreclaim.Stat(dir, "pgmajfault")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	for i, round := range []string{"first freeze", "frozen again right after a wake"} {
		pre, err := cgreclaim.Read(dir)
		if err != nil {
			t.Fatalf("%s: read memory (pre): %v", round, err)
		}
		if pre.RAM+pre.Swap < 150*1024*1024 {
			t.Fatalf("%s: memory = %d MB, expected ~200MB (hog under-allocated or mischarged)", round, (pre.RAM+pre.Swap)>>20)
		}
		freed, err := r.Suspend(context.Background(), RunHandle{PID: pid})
		if err != nil || !freed {
			t.Fatalf("%s: Suspend = (%v, %v), want (true, nil); memory before %+v", round, freed, err, pre)
		}
		post, err := cgreclaim.Read(dir)
		if err != nil {
			t.Fatalf("%s: read memory (post): %v", round, err)
		}
		t.Logf("%s: ram %dMB -> %dMB, swap %dMB -> %dMB", round, pre.RAM>>20, post.RAM>>20, pre.Swap>>20, post.Swap>>20)
		faults := majorFaults()
		if _, err := r.Resume(context.Background(), RunHandle{PID: pid}); err != nil {
			t.Fatalf("%s: Resume: %v", round, err)
		}
		time.Sleep(time.Second) // let it use its 4MB again
		faults = majorFaults() - faults
		t.Logf("%s: %d page reads from swap after the wake", round, faults)
		// 4MB is 1024 pages. After the first freeze the kernel cannot tell them from
		// the rest yet; once a wake has used them, they must stay.
		if i > 0 && faults > 50 {
			t.Errorf("%s: the wake read %d pages back from swap; the app's recently used memory was evicted", round, faults)
		}
		if st := settledProcState(pid); st == 'T' {
			t.Fatalf("%s: process still stopped after Resume", round)
		}
	}

	// Teardown must remove the cgroup once the process is gone.
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
	if err := teardownAppCgroup(dir); err != nil {
		t.Fatalf("teardownAppCgroup: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("app cgroup dir still present after teardown: %v", err)
	}
}

// TestEnsureDelegatedBase_Integration verifies the delicate self-move that only
// a real systemd-service context exercises: the process moves itself out of its
// service cgroup so that cgroup can delegate the memory controller to per-app
// children. Run it as a transient service with Delegate=memory, e.g.:
//
//	sudo systemd-run -p Delegate=memory -p Environment=WWC_DELEGATE_IT=1 \
//	    --wait --pipe ./process.test \
//	    -test.run TestEnsureDelegatedBase_Integration -test.v
//
// It asserts ensureDelegatedBase moves this process into base/_supervisor,
// enables +memory on the base, is idempotent, and that a per-app child cgroup
// under the base exposes memory.current. Gated: needs WWC_DELEGATE_IT=1 and a
// memory-delegated cgroup (systemd Delegate=memory or equivalent).
func TestEnsureDelegatedBase_Integration(t *testing.T) {
	if os.Getenv("WWC_DELEGATE_IT") == "" {
		t.Skip("set WWC_DELEGATE_IT=1 and run under systemd Delegate=memory")
	}
	base, delegation, err := ensureDelegatedBase()
	if err != nil {
		t.Fatalf("ensureDelegatedBase: %v", err)
	}
	// This process must now live in base/_supervisor.
	rel, err := cgroupV2RelPath(os.Getpid())
	if err != nil {
		t.Fatalf("cgroupV2RelPath(self): %v", err)
	}
	if !strings.HasSuffix(rel, "/_supervisor") {
		t.Fatalf("self cgroup = %q, want it moved into .../_supervisor", rel)
	}
	// The base must delegate to its children every controller its own parent
	// delegated to it: availability without a subtree_control entry means the
	// matching interface file never appears in an app cgroup.
	subtree := filepath.Join(base, "cgroup.subtree_control")
	if !cgroupHasField(subtree, "memory") {
		t.Fatalf("base %s does not have +memory in subtree_control", base)
	}
	controllers := filepath.Join(base, "cgroup.controllers")
	for _, c := range []struct {
		name      string
		delegated bool
	}{{"cpu", delegation.CPU}, {"pids", delegation.Pids}} {
		avail := cgroupHasField(controllers, c.name)
		if avail != c.delegated {
			t.Errorf("delegation.%s = %v, but cgroup.controllers says %v", c.name, c.delegated, avail)
		}
		if avail && !cgroupHasField(subtree, c.name) {
			t.Errorf("base %s delegates %s but does not enable +%s in subtree_control", base, c.name, c.name)
		}
	}
	// Idempotent: a second call returns the same base without error.
	base2, _, err := ensureDelegatedBase()
	if err != nil || base2 != base {
		t.Fatalf("ensureDelegatedBase not idempotent: base2=%q err=%v", base2, err)
	}
	// A per-app child under the prepared base exposes memory.current.
	dir, err := setupAppCgroup(base, "app-selfmove-it-0", os.Getpid())
	if err != nil {
		t.Fatalf("setupAppCgroup: %v", err)
	}
	if _, err := cgreclaim.Read(dir); err != nil {
		t.Fatalf("read memory: %v", err)
	}
	// The fork-bomb cap must actually land on that child. This is the production
	// symptom in its original form: the write failed with "no such file or
	// directory" because pids.max never existed, on a host whose unit delegated
	// pids. Reading the value back distinguishes a real cap from a write that
	// went somewhere harmless.
	if delegation.Pids {
		if err := setCgroupPidsMax(dir, defaultNativePidsMax); err != nil {
			t.Errorf("setCgroupPidsMax on %s: %v", dir, err)
		} else {
			b, err := os.ReadFile(filepath.Join(dir, "pids.max"))
			if err != nil {
				t.Errorf("read pids.max: %v", err)
			} else if got := strings.TrimSpace(string(b)); got != cgroupPidsMaxValue(defaultNativePidsMax) {
				t.Errorf("pids.max = %q, want %q", got, cgroupPidsMaxValue(defaultNativePidsMax))
			}
		}
	}
	// setupAppCgroup moved this process into the app cgroup; move it back to
	// _supervisor so the now-empty app cgroup can be torn down.
	if err := writeCgroupProc(filepath.Join(base, "_supervisor"), os.Getpid()); err != nil {
		t.Fatalf("move self back to _supervisor: %v", err)
	}
	if err := teardownAppCgroup(dir); err != nil {
		t.Fatalf("teardownAppCgroup: %v", err)
	}
}
