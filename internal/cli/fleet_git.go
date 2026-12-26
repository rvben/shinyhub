package cli

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/rvben/shinyhub/internal/fleet"
)

// gitCmdError formats a failed git invocation as "<prefix>: <cause>", appending
// the command's (trimmed) output on its own line when non-empty. Trimming
// avoids the trailing blank line a raw "%w\n%s" leaves when git emits nothing;
// the cause stays wrapped so errors.Is/As still work.
func gitCmdError(prefix string, err error, out []byte) error {
	msg := strings.TrimSpace(string(out))
	if msg == "" {
		return fmt.Errorf("%s: %w", prefix, err)
	}
	return fmt.Errorf("%s: %w\n%s", prefix, err, msg)
}

// resolveGitSource clones a git source to a temp dir and returns the working
// directory (the #subdir if any), the human ref label, the resolved commit
// SHA, and a cleanup func the caller MUST defer (temp clones removed on exit).
// It reuses the existing gitClone for the common branch/tag case and falls
// back to a full clone + checkout for refs git cannot use as --branch
// (e.g. a bare SHA).
func resolveGitSource(s fleet.ParsedSource) (dir, ref, commit string, cleanup func(), err error) {
	noop := func() {}
	if s.Kind != fleet.SourceGit {
		return "", "", "", noop, fmt.Errorf("resolveGitSource called for non-git source %q", s.Raw)
	}

	d, root, cerr := gitClone(s.GitURL, s.GitRef, s.GitSubdir)
	if cerr != nil && s.GitRef != "" {
		// --branch could not select the ref (e.g. a full SHA). Full clone,
		// then checkout the ref explicitly.
		d2, root2, ferr := gitCloneCheckout(s.GitURL, s.GitRef, s.GitSubdir)
		if ferr != nil {
			return "", "", "", noop, fmt.Errorf("clone %s@%s: %v; fallback: %w", s.GitURL, s.GitRef, cerr, ferr)
		}
		d, root = d2, root2
	} else if cerr != nil {
		return "", "", "", noop, fmt.Errorf("clone %s: %w", s.GitURL, cerr)
	}

	clean := func() { _ = os.RemoveAll(root) }

	sha, rerr := gitRevParseHEAD(d)
	if rerr != nil {
		clean()
		return "", "", "", noop, fmt.Errorf("resolve commit for %s: %w", s.GitURL, rerr)
	}
	label := s.GitRef
	if label == "" {
		label = "HEAD"
	}
	return d, label, sha, clean, nil
}

// gitCloneCheckout does a non-shallow clone then `git checkout <ref>` so an
// arbitrary commit SHA (not valid for clone --branch) still resolves. It
// returns the same directories as gitClone.
func gitCloneCheckout(url, ref, subdir string) (dir, root string, err error) {
	root, err = os.MkdirTemp("", "shiny-git-*")
	if err != nil {
		return "", "", fmt.Errorf("create temp dir: %w", err)
	}
	if out, e := exec.Command("git", "clone", url, root).CombinedOutput(); e != nil {
		_ = os.RemoveAll(root)
		return "", "", gitCmdError("git clone", e, out)
	}
	co := exec.Command("git", "checkout", ref)
	co.Dir = root
	if out, e := co.CombinedOutput(); e != nil {
		_ = os.RemoveAll(root)
		return "", "", gitCmdError(fmt.Sprintf("git checkout %s", ref), e, out)
	}
	dir, err = cloneSubdir(root, subdir)
	if err != nil {
		_ = os.RemoveAll(root)
		return "", "", err
	}
	return dir, root, nil
}

// gitRevParseHEAD returns the commit the clone's HEAD points at. Only stdout
// is read: git writes diagnostics to stderr, and a combined read would hand
// a warning back as the deployed commit.
func gitRevParseHEAD(dir string) (string, error) {
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", gitCmdError("git rev-parse", err, stderr.Bytes())
	}
	sha := strings.TrimSpace(string(out))
	if !isCommitSHA(sha) {
		return "", fmt.Errorf("git rev-parse: unexpected output %q, want a commit SHA", sha)
	}
	return sha, nil
}

// isCommitSHA reports whether s is a full SHA-1 or SHA-256 object name as
// git prints it: lowercase hex, 40 or 64 characters.
func isCommitSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
