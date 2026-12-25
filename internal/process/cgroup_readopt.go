package process

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// appCgroupName is the per-app cgroup directory name (relative to the delegated
// base) for a replica. It is the single source of truth for the layout, shared
// by Start (placeInAppCgroup) and re-adoption after a restart.
func appCgroupName(slug string, index int) string {
	return fmt.Sprintf("app-%s-%d", slug, index)
}

// appCgroupDir reconstructs the absolute per-app cgroup directory for a replica,
// matching the directory placeInAppCgroup creates at Start, so re-adoption after
// a restart finds the exact directory the prior process life created.
func appCgroupDir(base, slug string, index int) string {
	return filepath.Join(base, appCgroupName(slug, index))
}

// generationCgroupName is the cgroup directory name for a replica that starts
// beside the active pool of its app. Its cap, its suspend measurement and its
// teardown act on the whole directory, so the name must never equal one that
// belongs to another app. The dot guarantees that: a slug cannot contain one,
// while a hyphenated name could be spelled as another app's slug.
func generationCgroupName(slug string, deploymentID int64, index int) string {
	return fmt.Sprintf("app-%s.generation-%d-%d", slug, deploymentID, index)
}

// deploymentCgroupDirs lists the directories that can hold a running replica of
// a deployment, most specific first. The hyphenated generation name covers a
// replica that an earlier release started and that is still running. Callers
// accept a directory only when the replica's pid is a member of it.
func deploymentCgroupDirs(base, slug string, deploymentID int64, index int) []string {
	return []string{
		filepath.Join(base, generationCgroupName(slug, deploymentID, index)),
		filepath.Join(base, fmt.Sprintf("app-%s-generation-%d-%d", slug, deploymentID, index)),
		appCgroupDir(base, slug, index),
	}
}

// jobCgroupName is the cgroup directory name for a one-shot scheduled-job run. It
// is deliberately distinct from appCgroupName so a capped job never lands in (and
// writes its PID into) a live replica's app-<slug>-<index> cgroup. The run id
// makes concurrent runs of the same schedule disjoint.
func jobCgroupName(slug string, runID int64) string {
	return fmt.Sprintf("job-%s-%d", slug, runID)
}

// cgroupContainsPID reports whether pid is a member of the cgroup at dir by
// reading its cgroup.procs (one PID per line). A missing/unreadable file is an
// error so the caller treats the cgroup as gone and degrades to stop-hibernate
// rather than re-registering a stale directory. It is plain file I/O (no
// Linux-only syscall) so it builds and tests on every platform.
func cgroupContainsPID(dir string, pid int) (bool, error) {
	f, err := os.Open(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return false, fmt.Errorf("read cgroup.procs: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if n, perr := strconv.Atoi(strings.TrimSpace(sc.Text())); perr == nil && n == pid {
			return true, nil
		}
	}
	return false, sc.Err()
}
