package process

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/rvben/shinyhub/internal/fsx"
	"github.com/rvben/shinyhub/internal/spanerr"
	"github.com/rvben/shinyhub/internal/storage"
)

// CheckUV verifies that the uv binary is available in PATH.
func CheckUV() error {
	if _, err := exec.LookPath("uv"); err != nil {
		return fmt.Errorf("uv not found in PATH: %w", err)
	}
	return nil
}

// uvBuildCmd builds a uv command for a dependency step in dir. uv runs the
// project's build backend, which is deployer-controlled code, so the env base
// is scrubbed of server secrets via SanitizedEnv; env (the app's own variables
// and its requirements index configuration, see ReadRequirementsBuild) is
// layered on top, and the host build interpreter policy stays authoritative.
//
// These commands use the service user's uv cache, which every app on the host
// shares, so UVCopyPackages comes last: neither the app's variables nor a
// uv.toml in the bundle can turn package hardlinks back on.
func uvBuildCmd(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "uv", args...)
	cmd.Dir = dir
	cmd.Env = append(WithBuildInterpreterPolicy(append(SanitizedEnv(), env...)), UVCopyPackages)
	return cmd
}

// UVCopyPackages makes uv install packages as files of their own instead of
// hardlinks into its cache. The build sandbox and the app sandbox check paths,
// not inodes: an app may write anywhere in its own .venv, and a write to a
// hardlinked file there also changes the cache entry and the .venv of every
// app installed from it. On a filesystem with reflinks the copy shares its
// blocks with the cache until one of them is written.
const UVCopyPackages = "UV_LINK_MODE=copy"

// uvSyncCmd builds the `uv sync` command.
func uvSyncCmd(ctx context.Context, dir string, env, flags []string) *exec.Cmd {
	return uvBuildCmd(ctx, dir, env, append([]string{"sync"}, flags...)...)
}

// RequirementsBuild is what a uv dependency step in a bundle needs beyond the
// SanitizedEnv base, derived from the bundle's requirements.txt (see
// RequirementsIndex).
type RequirementsBuild struct {
	// Env is the app's env followed by the package-index configuration the
	// requirements declare, resolved against the server and app environment.
	Env []string
	// Flags are the uv options that configuration needs on the command line.
	Flags []string
	index RequirementsIndex
}

// Output prepares a step's captured output for embedding in an error, as
// uvBuildOutput does, and masks credentials in it: uv hides URL userinfo in
// its errors but quotes an index URL's query string and path verbatim. Every
// URL's query values are masked, which covers a token written literally into
// the requirements, and so is every value a ${NAME} reference expanded,
// wherever it sits.
func (b RequirementsBuild) Output(out []byte) []byte {
	return []byte(b.index.Redact(spanerr.RedactURLs(string(uvBuildOutput(out)))))
}

// ReadRequirementsBuild resolves the RequirementsBuild for dir. It fails when
// the requirements cannot be read safely (an include outside the bundle), so
// a build never resolves without an index its bundle names.
func ReadRequirementsBuild(dir string, appEnv []string) (RequirementsBuild, error) {
	base := append(SanitizedEnv(), appEnv...)
	idx, err := ReadRequirementsIndex(dir, base)
	if err != nil {
		return RequirementsBuild{}, fmt.Errorf("read package-index options from requirements.txt: %w", err)
	}
	return RequirementsBuild{
		Env:   append(append([]string{}, appEnv...), idx.Env(base)...),
		Flags: idx.Args(),
		index: idx,
	}, nil
}

// uvBuildOutput prepares captured build output for embedding in an error that
// ends up in a JSON response. uv writes plain text into a pipe, but the build
// backends it runs are the app author's own code and colour their output
// whether or not anything is reading it from a terminal. The R build path
// (SyncR) strips for the same reason.
func uvBuildOutput(out []byte) []byte { return StripANSI(out) }

// uvPythonInstallCmd builds the `uv python install <version>` command with a
// scrubbed env, for the same reason as uvSyncCmd.
func uvPythonInstallCmd(version string) *exec.Cmd {
	cmd := exec.Command("uv", "python", "install", version)
	cmd.Env = WithBuildInterpreterPolicy(SanitizedEnv())
	return cmd
}

// Sync runs `uv sync` in dir if a pyproject.toml is present, creating/updating
// the .venv. A shipped uv.lock is installed as-is (see LockSyncFlags). For requirements.txt-only projects, dependency installation is
// handled lazily by `uv run --with-requirements` at process start.
func Sync(ctx context.Context, dir string) error {
	if _, err := os.Stat(filepath.Join(dir, "pyproject.toml")); os.IsNotExist(err) {
		return nil
	}
	build, err := ReadRequirementsBuild(dir, nil)
	if err != nil {
		return err
	}
	out, err := HostCombinedOutput(ctx, uvSyncCmd(ctx, dir, build.Env, append(LockSyncFlags(dir), build.Flags...)))
	if err != nil {
		switch ctx.Err() {
		case context.DeadlineExceeded:
			return fmt.Errorf("build exceeded the build timeout: %w", ctx.Err())
		case context.Canceled:
			return fmt.Errorf("build canceled: %w", ctx.Err())
		}
		return fmt.Errorf("%w\n%s", err, build.Output(out))
	}
	return nil
}

// SynthesizedProjectMarker is a sentinel EnsureProject drops next to a
// pyproject.toml it generated from a requirements.txt. It distinguishes a
// synthesized project (valid only where this host prepared the deps and synced
// the .venv) from one the author shipped (valid everywhere).
const SynthesizedProjectMarker = ".shinyhub-synthesized-project"

// BuildStepRunner runs one step of a dependency build, argv in dir, and returns
// its combined output. env holds what the step sees beyond the scrubbed base
// environment. Dependency steps run build backends, which are code of the
// bundle, so the runner is where they are confined.
type BuildStepRunner func(ctx context.Context, dir string, argv, env []string) ([]byte, error)

func uvInitArgv() []string {
	// --bare yields a non-package project (no [build-system]), so `uv sync`
	// installs only the dependencies, never the app directory itself. --name is
	// explicit because the version dir is an all-digits timestamp, which uv
	// would otherwise use as the project name.
	return []string{"uv", "init", "--bare", "--name", "shinyhub-app"}
}

func uvAddRequirementsArgv(flags []string) []string {
	// uv parses the requirements file (including its grammar) and writes the
	// resolved deps into pyproject.toml plus a native uv.lock. It does not
	// apply the file's index options, which arrive through env and flags.
	return append([]string{"uv", "add", "--no-sync", "--requirements", "requirements.txt"}, flags...)
}

func uvAddArgv(flags []string, pkgs ...string) []string {
	return append(append([]string{"uv", "add", "--no-sync"}, flags...), pkgs...)
}

// requirementDistName extracts the lowercased distribution name from one
// requirements.txt line, stripping version specifiers, extras, environment
// markers, comments, and options. Returns "" for blank/comment/option lines.
func requirementDistName(line string) string {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "-") {
		return ""
	}
	name := line
	for _, sep := range []string{" ", "\t", ";", "@", "[", "(", "=", ">", "<", "~", "!", ","} {
		if i := strings.Index(name, sep); i >= 0 {
			name = name[:i]
		}
	}
	return strings.ToLower(strings.TrimSpace(name))
}

// requirementsImplyPydantic reports whether the requirements declare a direct
// dependency on `shiny`. shiny's UI imports `shinychat`, which imports `pydantic`
// unconditionally at module load while declaring it OPTIONAL (shinychat 0.5.0:
// `Requires-Dist: pydantic; extra == 'providers'`). A correct resolver therefore
// omits pydantic, and every shiny app then crashes on `import shiny.ui` with
// ModuleNotFoundError. EnsureProject adds pydantic for shiny apps so they run.
// Remove this once shinychat stops importing an optional dependency.
func requirementsImplyPydantic(requirements string) bool {
	for line := range strings.SplitSeq(requirements, "\n") {
		if requirementDistName(line) == "shiny" {
			return true
		}
	}
	return false
}

// EnsureProject converts a requirements.txt-only Python app into a uv project so
// it gains a native uv.lock (fully pinned, hashed, requires-python-aware) and
// launches in project mode. Reproducibility then comes from one mechanism -
// uv.lock - for both author-provided and requirements-based apps. It installs
// no packages; the `uv sync` that follows does.
//
// run runs every uv step, because each can run code the deployer controls: uv
// executes the Python that the bundle or the app's environment names, and `uv
// add` may have to run a source package's build backend to learn its
// dependencies. A server passes the runner that confines its builds. It has to be
// the one the sync uses: uv does not record the credentials of a Git requirement
// in the project, and the sync can install it only because the uv cache they
// share holds the repository.
//
// It is a no-op when a pyproject.toml is already present (the author's, or a
// prior conversion) or when there is no requirements.txt to convert. When it
// fails it removes the half-built project, so nothing takes an incomplete one
// for the author's.
//
// appEnv is the app's own environment, which the conversion sees as the app
// process does (private index credentials are commonly stored there). The
// package-index options in requirements.txt are applied explicitly, since
// `uv add --requirements` ignores them; see ReadRequirementsBuild.
func EnsureProject(ctx context.Context, dir string, appEnv []string, run BuildStepRunner) error {
	if _, err := os.Stat(filepath.Join(dir, "pyproject.toml")); err == nil {
		return nil
	}
	// Read before uv runs: a build backend can write to the bundle.
	requirements, err := storage.ReadBundleFile(dir, "requirements.txt", maxRequirementsBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read requirements.txt: %w", err)
	}
	build, err := ReadRequirementsBuild(dir, appEnv)
	if err != nil {
		return err
	}
	if out, err := run(ctx, dir, uvInitArgv(), build.Env); err != nil {
		return fmt.Errorf("uv init: %w\n%s", err, build.Output(out))
	}
	// `uv init` and `uv venv` choose the app's Python, and run can look for it in
	// other places than the later steps do. Those use the environment's.
	if _, err := os.Stat(filepath.Join(dir, ".venv")); errors.Is(err, fs.ErrNotExist) {
		if out, err := run(ctx, dir, []string{"uv", "venv"}, build.Env); err != nil {
			removeSynthesizedProject(dir)
			return fmt.Errorf("uv venv: %w\n%s", err, build.Output(out))
		}
	}
	if out, err := run(ctx, dir, uvAddRequirementsArgv(build.Flags), build.Env); err != nil {
		removeSynthesizedProject(dir)
		return fmt.Errorf("uv add requirements: %w\n%s", err, build.Output(out))
	}
	// shiny's UI imports shinychat, which imports pydantic unconditionally while
	// declaring it optional (shinychat 0.5.0). Add pydantic for shiny apps so they
	// do not crash on `import shiny.ui`. See requirementsImplyPydantic.
	if requirementsImplyPydantic(string(requirements)) {
		if out, err := run(ctx, dir, uvAddArgv(build.Flags, "pydantic"), build.Env); err != nil {
			removeSynthesizedProject(dir)
			return fmt.Errorf("uv add pydantic (shiny chat dependency): %w\n%s", err, build.Output(out))
		}
	}
	// Dependency builds have run in dir, so whatever they left at the marker's
	// name is replaced rather than written to.
	if err := writeSynthesizedMarker(dir); err != nil {
		removeSynthesizedProject(dir)
		return fmt.Errorf("mark the generated project: %w", err)
	}
	return nil
}

func writeSynthesizedMarker(dir string) error {
	bundle, err := fsx.OpenDir(dir)
	if err != nil {
		return err
	}
	defer bundle.Close()
	return fsx.WriteFile(bundle, SynthesizedProjectMarker, []byte("1\n"), 0o644)
}

// removeSynthesizedProject removes what a failed conversion left in dir.
func removeSynthesizedProject(dir string) {
	bundle, err := fsx.OpenDir(dir)
	if err != nil {
		slog.Warn("could not remove an incomplete Python project", "dir", dir, "err", err)
		return
	}
	defer bundle.Close()
	for _, name := range []string{"pyproject.toml", "uv.lock", ".venv"} {
		if err := fsx.RemoveAllIn(bundle, name); err != nil {
			slog.Warn("could not remove part of an incomplete Python project", "dir", dir, "name", name, "err", err)
		}
	}
}

// IsSynthesizedProject reports whether the pyproject.toml in dir was generated
// by EnsureProject (rather than shipped by the app author).
func IsSynthesizedProject(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, SynthesizedProjectMarker))
	return err == nil
}

// EnsurePython runs `uv python install <version>` if version is non-empty.
func EnsurePython(version string) error {
	if version == "" {
		return nil
	}
	out, err := uvPythonInstallCmd(version).CombinedOutput()
	if err != nil {
		return fmt.Errorf("uv python install %s: %w\n%s", version, err, uvBuildOutput(out))
	}
	return nil
}
