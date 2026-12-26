package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/fleet"
)

// ERR-5: git command failures must not leak a trailing blank line. With no
// command output, the formatted error is just the prefix + cause; with output,
// the (trimmed) text follows on its own line. The cause stays unwrappable.
func TestGitCmdError_TrimsOutput(t *testing.T) {
	cause := errors.New("exit status 128")

	noOut := gitCmdError("git clone", cause, []byte("   \n\n"))
	if got := noOut.Error(); got != "git clone: exit status 128" {
		t.Fatalf("empty-output error = %q, want no trailing whitespace/newline", got)
	}

	withOut := gitCmdError("git clone", cause, []byte("fatal: repository not found\n"))
	want := "git clone: exit status 128\nfatal: repository not found"
	if got := withOut.Error(); got != want {
		t.Fatalf("with-output error = %q, want %q", got, want)
	}
	if !errors.Is(withOut, cause) {
		t.Fatal("gitCmdError must wrap the underlying cause")
	}
}

// makeLocalGitRepo creates a real local git repo (origin) so the test does no
// network I/O; gitClone clones a file:// URL.
func makeLocalGitRepo(t *testing.T) (url string, headSHA string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	// run returns stdout only: the expected SHA must not pick up whatever a
	// git wrapper on this machine prints to stderr.
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, stderr.String())
		}
		return string(out)
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "app.py"), []byte("print(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-q", "-m", "init")
	sha := run("rev-parse", "HEAD")
	return repo, trimNL(sha)
}

func trimNL(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

func TestResolveGitSource_BranchClone(t *testing.T) {
	url, head := makeLocalGitRepo(t)
	s := fleet.ParsedSource{Kind: fleet.SourceGit, GitURL: url, GitRef: "main"}
	dir, ref, commit, cleanup, err := resolveGitSource(s)
	if err != nil {
		t.Fatalf("resolveGitSource: %v", err)
	}
	defer cleanup()
	if _, statErr := os.Stat(filepath.Join(dir, "app.py")); statErr != nil {
		t.Fatalf("clone missing app.py: %v", statErr)
	}
	if ref != "main" {
		t.Fatalf("ref = %q, want main", ref)
	}
	if commit != head {
		t.Fatalf("commit = %q, want %q", commit, head)
	}
	cleanup()
	if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
		t.Fatalf("cleanup did not remove clone dir %s", dir)
	}
}

func TestResolveGitSource_DefaultRefWhenEmpty(t *testing.T) {
	url, head := makeLocalGitRepo(t)
	s := fleet.ParsedSource{Kind: fleet.SourceGit, GitURL: url}
	dir, ref, commit, cleanup, err := resolveGitSource(s)
	if err != nil {
		t.Fatalf("resolveGitSource: %v", err)
	}
	defer cleanup()
	if dir == "" || commit != head {
		t.Fatalf("dir=%q commit=%q (want commit %q)", dir, commit, head)
	}
	if ref != "HEAD" {
		t.Fatalf("ref = %q, want HEAD (default)", ref)
	}
}

// The resolved commit must come from git's stdout alone. git writes
// diagnostics (trace output, safe.directory and ownership warnings, hook
// chatter) to stderr, and a combined read hands that text back as the commit
// that fleet apply records for the deployment.
func TestResolveGitSource_CommitIgnoresGitStderr(t *testing.T) {
	url, head := makeLocalGitRepo(t)
	// GIT_TRACE makes every git invocation below announce itself on stderr,
	// the way a real warning would.
	t.Setenv("GIT_TRACE", "1")
	s := fleet.ParsedSource{Kind: fleet.SourceGit, GitURL: url, GitRef: "main"}
	_, _, commit, cleanup, err := resolveGitSource(s)
	if err != nil {
		t.Fatalf("resolveGitSource: %v", err)
	}
	defer cleanup()
	if commit != head {
		t.Fatalf("commit = %q, want %q: git's stderr leaked into the resolved commit", commit, head)
	}
}

// A git that prints something other than a commit SHA on stdout (a wrapper
// that echoes a banner, a broken shim) must surface as an error instead of
// being recorded as the deployed commit.
func TestGitRevParseHEAD_RejectsNonSHAOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake git uses /bin/sh")
	}
	bin := t.TempDir()
	fake := "#!/bin/sh\necho 'warning: not a commit'\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	_, err := gitRevParseHEAD(t.TempDir())
	if err == nil {
		t.Fatal("gitRevParseHEAD accepted non-SHA output as the commit")
	}
	if !strings.Contains(err.Error(), "warning: not a commit") {
		t.Fatalf("error %q should quote the unexpected output", err)
	}
}

// gitRepoWithApps creates a repository that holds one app in apps/ui.
func gitRepoWithApps(t *testing.T) (repo, head string) {
	t.Helper()
	repo, _ = makeLocalGitRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "apps", "ui"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "apps", "ui", "app.py"), []byte("print(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, repo, "git", "add", ".")
	mustRun(t, repo, "git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "apps")
	head, err := gitRevParseHEAD(repo)
	if err != nil {
		t.Fatal(err)
	}
	return repo, head
}

// The clone is removed whole, however the subdirectory is written and however
// the ref selects the commit.
func TestResolveGitSource_CleanupRemovesTheWholeClone(t *testing.T) {
	repo, head := gitRepoWithApps(t)
	for _, ref := range []string{"main", head} {
		for _, subdir := range []string{"", "apps/ui", "apps/ui/", "./apps/ui", "apps//ui", "."} {
			t.Run(ref[:4]+" "+subdir, func(t *testing.T) {
				temp := t.TempDir()
				t.Setenv("TMPDIR", temp)
				dir, _, commit, cleanup, err := resolveGitSource(fleet.ParsedSource{
					Kind: fleet.SourceGit, GitURL: "file://" + repo, GitRef: ref, GitSubdir: subdir})
				if err != nil {
					t.Fatalf("resolveGitSource: %v", err)
				}
				if _, err := os.Stat(filepath.Join(dir, "app.py")); err != nil || commit != head {
					t.Fatalf("clone at %s: %v", commit, err)
				}
				cleanup()
				if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
					t.Fatalf("cleanup left %v behind (%v)", left, err)
				}
			})
		}
	}
}

// A source names a directory of the repository, also when the ref needs the
// full clone and the path leads to another repository.
func TestResolveGitSource_SubdirStaysInTheRepository(t *testing.T) {
	repo, head := gitRepoWithApps(t)
	for _, ref := range []string{"main", head} {
		for _, subdir := range []string{"..", "../", "apps/../..", "../neighbour", "/", "missing", "app.py"} {
			t.Run(ref[:4]+" "+subdir, func(t *testing.T) {
				temp := t.TempDir()
				mustRun(t, temp, "git", "clone", "-q", repo, "neighbour")
				t.Setenv("TMPDIR", temp)
				dir, _, _, cleanup, err := resolveGitSource(fleet.ParsedSource{
					Kind: fleet.SourceGit, GitURL: "file://" + repo, GitRef: ref, GitSubdir: subdir})
				if err == nil {
					cleanup()
					t.Fatalf("resolved to %s, want an error", dir)
				}
				if left, err := os.ReadDir(temp); err != nil || len(left) != 1 {
					t.Fatalf("temporary directory after the refusal = %v (%v), want only the neighbour", left, err)
				}
			})
		}
	}
}
