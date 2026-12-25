package process

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/slug"
)

// TestAppCgroupDir pins the per-app cgroup naming so re-adoption reconstructs
// the exact directory Start created via placeInAppCgroup.
func TestAppCgroupDir(t *testing.T) {
	got := appCgroupDir("/sys/fs/cgroup/system.slice/shinyhub.service", "demo", 0)
	want := "/sys/fs/cgroup/system.slice/shinyhub.service/app-demo-0"
	if got != want {
		t.Fatalf("appCgroupDir = %q, want %q", got, want)
	}
}

// TestCgroupContainsPID verifies the membership check used to confirm an adopted
// PID really lives in the reconstructed cgroup before re-registering it.
func TestCgroupContainsPID(t *testing.T) {
	dir := t.TempDir()
	// Include a whitespace-padded line to exercise the TrimSpace hardening.
	if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte("100\n4242\n  7777  \n200\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ok, err := cgroupContainsPID(dir, 4242)
	if err != nil || !ok {
		t.Fatalf("cgroupContainsPID(present) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, _ := cgroupContainsPID(dir, 7777); !ok {
		t.Fatalf("cgroupContainsPID must match a whitespace-padded PID line")
	}
	ok, err = cgroupContainsPID(dir, 999)
	if err != nil || ok {
		t.Fatalf("cgroupContainsPID(absent) = (%v, %v), want (false, nil)", ok, err)
	}
	// A PID whose decimal is a substring of a member must not match.
	ok, _ = cgroupContainsPID(dir, 42)
	if ok {
		t.Fatalf("cgroupContainsPID(42) matched a substring of 4242; want false")
	}
	// Missing cgroup.procs (cgroup gone) is an error so the caller degrades.
	if _, err := cgroupContainsPID(t.TempDir(), 1); err == nil {
		t.Fatalf("cgroupContainsPID on a missing cgroup.procs must error")
	}
}

// TestGenerationCgroupNameBelongsToOneApp verifies that no app can be named so
// that its replicas land in another app's generation directory. Limits, the
// out-of-memory verdict and teardown all act on the whole directory.
func TestGenerationCgroupNameBelongsToOneApp(t *testing.T) {
	const deploymentID, index = 5, 0
	name := generationCgroupName("demo", deploymentID, index)

	neighbour := "demo-generation-5"
	if !slug.Valid(neighbour) {
		t.Fatalf("%q must be a valid slug for this test to mean anything", neighbour)
	}
	if got := appCgroupName(neighbour, index); got == name {
		t.Fatalf("app %q and a generation of app demo share the directory %q", neighbour, got)
	}

	// The general form: read back as a plain replica name, the part where the
	// slug would be is not a slug.
	rest, ok := strings.CutSuffix(strings.TrimPrefix(name, "app-"), "-0")
	if !ok {
		t.Fatalf("generation name %q does not end in its replica index", name)
	}
	if slug.Valid(rest) {
		t.Fatalf("generation name %q is also the replica directory of an app named %q", name, rest)
	}
}

// TestReadoptDeploymentCgroupFindsEveryLayout verifies that a replica is found
// again after a restart in each directory it can live in, and that a directory
// holding only another process is not taken over.
func TestReadoptDeploymentCgroupFindsEveryLayout(t *testing.T) {
	const pid = 4242
	for _, tc := range []struct {
		name, dir, procs string
		adopted          bool
	}{
		{"generation", "app-demo.generation-5-0", "4242\n", true},
		{"generation of an earlier release", "app-demo-generation-5-0", "4242\n", true},
		{"plain replica", "app-demo-0", "4242\n", true},
		{"another app's process", "app-demo-generation-5-0", "999\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, tc.dir)
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(tc.procs), 0o644); err != nil {
				t.Fatal(err)
			}
			r := &NativeRuntime{
				appCgroups:      make(map[int]string),
				oomBaseline:     make(map[int]uint64),
				oomVerdict:      make(map[int]bool),
				cgroupBaseReady: true,
				cgroupBase:      base,
			}
			// The base is already set up: keep the runtime from probing the host.
			r.cgroupOnce.Do(func() {})

			if err := r.ReadoptDeploymentCgroup("demo", 5, 0, pid); err != nil {
				t.Fatal(err)
			}
			got, ok := r.appCgroups[pid]
			if ok != tc.adopted || (ok && got != dir) {
				t.Fatalf("directory = %q (found %v), want %q (found %v)", got, ok, dir, tc.adopted)
			}
		})
	}
}
