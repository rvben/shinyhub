package deploy

import (
	"archive/zip"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rvben/shinyhub/internal/bundle"
	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/deployevent"
	"github.com/rvben/shinyhub/internal/fsx"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
	"github.com/rvben/shinyhub/internal/sandbox"
	"github.com/rvben/shinyhub/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

var portCounter atomic.Int64

// Each process starts to count at a place of its own. An app binds its port some
// time after AllocatePort returned it, after a dependency install in `shinyhub
// dev`, and until then the bind probe of another process finds that port free. The
// first ports stay below 32768, where Linux by default starts to take ports for
// outgoing connections.
func init() {
	portCounter.Store(20000 + rand.Int64N(12000))
}

// deploySandboxShimArg is the magic os.Args[1] value that re-execs this
// binary through the build/hook sandbox shim (see sandboxedCommand below). A
// sandboxed build/hook step is launched as a fresh child process with argv
// `<self> deploySandboxShimArg ... -- <real command...>`; the init() below
// detects it and hands off to sandbox.RunShim.
//
// This is a package init() rather than a cobra subcommand because the
// sandboxed build/hook path must work identically from the
// production binary AND from a `go test` binary, which has no cobra command
// tree at all. Go runs every imported package's init() before
// main()/testing.Main() executes, so checking os.Args here works uniformly
// for both. A magic argv string (rather than an env-var-only trigger) is
// used so ambient environment state can never accidentally divert a normal
// `shinyhub serve` invocation into the shim path — the trigger only fires
// for a process this package itself spawned with that literal argv.
const deploySandboxShimArg = "__deploy_sandbox_shim__"

func init() {
	if len(os.Args) > 1 && os.Args[1] == deploySandboxShimArg {
		// RunShim only returns on error: on success it replaces the process
		// image via syscall.Exec and this line is never reached.
		err := sandbox.RunShim(os.Args[2:])
		fmt.Fprintln(os.Stderr, "deploy sandbox shim:", err)
		os.Exit(1)
	}
}

// sandboxBuildLevel is the isolation tier applied to the dependency-build and
// post-deploy-hook exec phases when the platform supports Landlock. Fixed at
// "standard" (the only implemented tier) regardless of the app's own runtime
// isolation setting: a build/hook step only needs to write its own project
// tree plus the shared scratch areas, the same confinement
// internal/process/native.go applies to the running app process.
const sandboxBuildLevel = sandbox.LevelStandard

// sandboxedCommand resolves what runs argv confined to dir and the app's
// managed-Python dir (read+write) plus the shared /tmp and /dev scratch areas
// (write), with the rest of the filesystem read-only: the argv with an absolute
// executable, the environment it needs there, and the policy, which confine
// applies. This is the same "standard" tier and re-exec-and-Landlock shim that
// NativeRuntime.launchCommand (internal/process/native.go) uses for the app
// process, applied to the dependency-build (`uv sync` / `renv::restore`) and
// post-deploy-hook phases, which run deployer-controlled code too. See the
// "standard" isolation level's doc comment in internal/sandbox for the general
// blast-radius rationale.
//
// Network access for package downloads is unaffected: Landlock here is
// filesystem-only (see internal/sandbox.Apply), so uv/renv can still reach
// PyPI/CRAN. PATH lookups still work: the "standard" tier's read-only "/"
// grants read+execute everywhere, only write is confined.
//
// Without a sandbox backend (every non-Linux platform) it returns argv
// unchanged with a policy that restricts nothing, so the build/hook still runs,
// unsandboxed, rather than failing outright.
//
// cache is the build cache the step uses (stepBuildCache), which stays writable
// for it, and appEnv the app's own environment (see buildConfinement).
func sandboxedCommand(dir string, argv []string, cache *buildCache, appEnv []string) (resolved, extraEnv []string, spec sandbox.Spec, err error) {
	return sandboxedCommandFor(dir, argv, func(absDir string) (sandbox.Spec, []string) {
		return buildConfinement(absDir, cache, appEnv)
	})
}

func sandboxedCommandFor(dir string, argv []string, confinement func(string) (sandbox.Spec, []string)) (resolved, extraEnv []string, spec sandbox.Spec, err error) {
	none := sandbox.Spec{Level: sandbox.LevelOff}
	if !buildSandboxApplies() {
		return argv, nil, none, nil
	}
	if len(argv) == 0 {
		return nil, nil, none, fmt.Errorf("sandboxed command must not be empty")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, none, fmt.Errorf("resolve build dir %q: %w", dir, err)
	}
	bin, err := resolveBuildExecutable(argv[0], absDir)
	if err != nil {
		return nil, nil, none, fmt.Errorf("resolve command %q: %w", argv[0], err)
	}
	process.SeparatePackageFiles(absDir)
	spec, extraEnv = confinement(absDir)
	return append([]string{bin}, argv[1:]...), extraEnv, spec, nil
}

// confine makes cmd, whose environment is complete, start through the re-exec
// shim under spec. release must be called once the command has started or has
// failed to. A spec that restricts nothing leaves cmd as it is.
func confine(cmd *exec.Cmd, spec sandbox.Spec) (release func(), err error) {
	if !spec.Level.Enabled() {
		return func() {}, nil
	}
	launch, err := sandbox.Wrap(cmd, deploySandboxShimArg, spec, false)
	if err != nil {
		return nil, err
	}
	return launch.Started, nil
}

// buildConfinement resolves the sandbox policy and tool-redirect environment
// for a build/hook step in absDir. Pure policy plus one deliberate side
// effect: the managed-Python dir is created here, because the Landlock write
// rule for a missing dir is silently dropped (IgnoreIfMissing) and the dir's
// parent is not writable inside the sandbox, so uv could never create it
// itself.
//
// Writable trees beyond the shared scratch areas:
//   - absDir, the build/bundle dir (.venv, .cache, .renv-cache, .cargo, and
//     .uv-cache for a build without a build cache);
//   - the app's build cache, when cache is not nil: uv's cache and renv's cache
//     of installed packages, which later versions install from (see buildCache);
//   - the managed-Python dir, where uv provisions a downloaded interpreter
//     when no system Python satisfies the bundle's requires-python. That store
//     is a DATA dir (UV_PYTHON_INSTALL_DIR / XDG_DATA_HOME), not a cache, so
//     the cache redirects alone leave uv writing $HOME/.local/share/uv/python
//     — denied under the read-only root, failing every build on a host
//     without a bundle-compatible system Python. Default: per-app (see
//     pythonInstallDir). An operator-set UV_PYTHON_INSTALL_DIR overrides it,
//     trading cross-app interpreter isolation for a shared download; the
//     value is re-exported so it survives the SanitizedEnv scrub.
//
// A package cache the operator or the app chose for renv (RENV_PATHS_CACHE, in
// the service environment or in appEnv) is left in place.
func buildConfinement(absDir string, cache *buildCache, appEnv []string) (sandbox.Spec, []string) {
	pyDir := managedPythonDir(absDir)
	if err := os.MkdirAll(pyDir, 0o755); err != nil {
		// Keep the redirect and the (missing-dir, so dropped) write rule: uv
		// then reports the real create failure, annotated by sandboxDenialHint.
		slog.Warn("managed-Python dir unavailable; uv cannot provision interpreters for this build",
			"dir", pyDir, "err", err)
	}
	writable := []string{absDir, pyDir}
	uvCache := filepath.Join(absDir, uvCacheDirName)
	if cache != nil {
		uvCache = cache.uv
		writable = append(writable, cache.uv, cache.renv)
	}
	spec := sandbox.ComputeSpec(sandboxBuildLevel, writable...)
	env := []string{
		// uv/renv/Cargo default to per-user caches outside dir; under the standard
		// tier's read-only root that write would be denied and dependency
		// resolution would fail even with network access, so these tools'
		// caches are redirected into the writable build dir.
		"UV_CACHE_DIR=" + uvCache,
		"XDG_CACHE_HOME=" + filepath.Join(absDir, ".cache"),
		"RENV_PATHS_ROOT=" + filepath.Join(absDir, renvRootDirName),
		// Native Python dependencies can invoke Cargo when no wheel matches.
		"CARGO_HOME=" + filepath.Join(absDir, ".cargo"),
		"UV_PYTHON_INSTALL_DIR=" + pyDir,
	}
	if cache != nil {
		// Installed packages are copies: a link would give the running app a
		// writable path to the cached file, and would break when the cache is
		// dropped.
		env = append(env, process.UVCopyPackages)
		if !envSets(append(process.SanitizedEnv(), appEnv...), "RENV_PATHS_CACHE") {
			env = append(env, "RENV_PATHS_CACHE="+cache.renv, "RENV_CONFIG_CACHE_SYMLINKS=FALSE")
		}
	}
	// The renv policy (see process.RenvPolicyEnv) applies to the build for the
	// same reason it applies to the launch: renv reads it while sourcing the
	// project profile, and the sandbox it would otherwise create is a 0555
	// tree inside the version dir that later blocks the app's own deletion.
	env = append(env, process.RenvPolicyEnv()...)
	return spec, env
}

// managedPythonDir is where uv installs the interpreters of builds in absDir:
// the directory the operator chose, or the app's own (pythonInstallDir).
func managedPythonDir(absDir string) string {
	pyDir := os.Getenv("UV_PYTHON_INSTALL_DIR")
	if pyDir == "" {
		return pythonInstallDir(absDir)
	}
	if abs, err := filepath.Abs(pyDir); err == nil {
		return abs
	}
	return pyDir
}

// sandboxDenialHint annotates a failed build step whose output carries a
// permission-denied signature with the sandbox's writable roots, turning a
// raw EACCES (e.g. uv's "failed to create directory ...: Permission denied")
// into something an operator can act on. Errors without that signature, and
// nil, pass through unchanged.
func sandboxDenialHint(out []byte, err error, writePaths []string) error {
	if err == nil || !strings.Contains(strings.ToLower(string(out)), "permission denied") {
		return err
	}
	return fmt.Errorf("%w (the step ran under the ShinyHub build sandbox: writable paths are %s; writes elsewhere are denied)",
		err, strings.Join(writePaths, ", "))
}

// resolveBuildExecutable mirrors internal/process's own executable
// resolution rule (NativeRuntime.sandboxed / resolveExecutable in
// internal/process/native.go): a name containing a path separator resolves
// against workDir (or is used as-is when already absolute); a bare name
// (e.g. "uv", "Rscript") is looked up on the server's PATH. Resolving here,
// before the shim re-execs, keeps command lookup identical to the
// unsandboxed path and fails fast — before ever forking — when the
// executable is missing.
func resolveBuildExecutable(name, workDir string) (string, error) {
	if strings.ContainsRune(name, filepath.Separator) {
		path := name
		if !filepath.IsAbs(path) {
			path = filepath.Join(workDir, path)
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		if info.IsDir() || info.Mode().Perm()&0o111 == 0 {
			return "", fmt.Errorf("%s is not an executable file", path)
		}
		return path, nil
	}
	return exec.LookPath(name)
}

// runSandboxedBuildStep runs argv in dir under the same confinement
// sandboxedCommand documents, and returns its combined stdout+stderr. It is
// the shared plumbing behind sandboxedPythonSync and sandboxedRSync.
func runSandboxedBuildStep(ctx context.Context, dir string, argv []string, appEnv []string) ([]byte, error) {
	return runSandboxedBuildStepWith(ctx, dir, argv, appEnv, func(absDir string) (sandbox.Spec, []string) {
		spec, env := buildConfinement(absDir, stepBuildCache(ctx), appEnv)
		if store, ok := ctx.Value(pythonStoreKey{}).(string); ok {
			env = append(env, "UV_PYTHON_INSTALL_DIR="+store)
		}
		return spec, env
	})
}

func runSandboxedBuildStepWith(ctx context.Context, dir string, argv []string, appEnv []string, confinement func(string) (sandbox.Spec, []string)) ([]byte, error) {
	argv, extraEnv, spec, err := sandboxedCommandFor(dir, argv, confinement)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	// The build backend / configure script is deployer-controlled code, so the
	// env base is scrubbed of server secrets via SanitizedEnv, matching
	// process.uvSyncCmd / process.renvRestoreCmd. The app's own stored env
	// (including decrypted secrets, e.g. private package-index credentials) is
	// layered on top - the build sees what the app will see at start - and the
	// sandbox's redirects go last so they always win under os/exec's
	// last-occurrence-wins dedup. The host build interpreter policy goes after
	// all of them so it is authoritative over an app-set UV_PYTHON_* (its keys
	// are disjoint from the sandbox redirects). UVCopyPackages is as final: a step
	// without a sandbox installs from the uv cache that all apps share.
	env := append(process.WithBuildInterpreterPolicy(append(append(process.SanitizedEnv(), appEnv...), extraEnv...)), process.UVCopyPackages)
	cmd.Env = env
	release, err := confine(cmd, spec)
	if err != nil {
		return nil, err
	}
	defer release()
	out, err := process.HostCombinedOutput(ctx, cmd)
	if len(spec.WritePaths) > 0 {
		err = sandboxDenialHint(out, err, spec.WritePaths)
	}
	if err != nil {
		err = indexResolutionHint(out, err, env, requirementsRedactor(dir, env))
	}
	err = interpreterResolutionHint(out, err)
	return out, err
}

// sandboxedPythonSync is pythonSyncFn's production default. It duplicates
// process.Sync's no-pyproject.toml guard and error-wrapping exactly, but
// routes the actual `uv sync` exec through runSandboxedBuildStep instead of
// calling process.Sync directly, so uv's project build backend — arbitrary
// deployer-controlled Python code executed at package-build time — runs
// confined the same way the app process itself does (SEC-A1), instead of
// unconfined on the host with access to every app's bundle/data and the
// control-plane DB.
//
// This duplicates process.Sync rather than adding a seam there because
// process.uvSyncCmd builds its own unwrapped *exec.Cmd with no injectable
// hook. Both apply the package-index options of a synthesized project's
// requirements.txt through process.ReadRequirementsBuild, since `uv sync`
// does not read that file, and mask the values it expanded in uv's output.
// Both install a shipped uv.lock as-is (--frozen) unless it is stale against
// pyproject.toml; see process.LockSyncFlags. A newly uploaded bundle never
// gets here with a stale lock: the deploy handler refuses it first.
//
// A requirements.txt-only app becomes a project first, through
// sandboxedEnsureProject.
func sandboxedPythonSync(ctx context.Context, dir string, appEnv []string) error {
	if _, err := os.Stat(filepath.Join(dir, "pyproject.toml")); os.IsNotExist(err) {
		return nil
	}
	build, err := process.ReadRequirementsBuild(dir, appEnv)
	if err != nil {
		return err
	}
	lockFlags := process.LockSyncFlags(dir)
	argv := append(append([]string{"uv", "sync"}, lockFlags...), build.Flags...)
	run := buildStepRunner
	if len(lockFlags) == 0 {
		run = runResolvingStep
	}
	out, err := run(ctx, dir, argv, build.Env)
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

// sandboxedEnsureProject is ensureProjectFn's production default. It runs the uv
// steps of the conversion as build steps, with the sync's uv cache (see
// process.EnsureProject). Only the first `uv add` asks the index again: the next
// one adds a package to the versions that one just resolved.
func sandboxedEnsureProject(ctx context.Context, dir string, appEnv []string) error {
	resolved := false
	return process.EnsureProject(ctx, dir, appEnv, func(ctx context.Context, dir string, argv, env []string) ([]byte, error) {
		if argv[1] != "add" {
			return runPythonChoosingStep(ctx, dir, argv, env)
		}
		if resolved {
			return buildStepRunner(ctx, dir, argv, env)
		}
		resolved = true
		return runResolvingStep(ctx, dir, argv, env)
	})
}

// runPythonChoosingStep runs a uv step that chooses the Python of a
// requirements.txt app. The service user's Pythons come first: they are there
// without a download, and the apps that run on one share its compiled standard
// library (see compileUserPython). The step can read that store, not write it. If
// it has no Python for the app, uv installs one in the app's own store.
func runPythonChoosingStep(ctx context.Context, dir string, argv, env []string) ([]byte, error) {
	if store := userPythonStore(); store != "" && buildSandboxApplies() && os.Getenv("UV_PYTHON_INSTALL_DIR") == "" {
		out, err := buildStepRunner(withPythonStore(ctx, store), dir, append(slices.Clone(argv), "--no-python-downloads"), env)
		if err == nil || ctx.Err() != nil {
			return out, err
		}
	}
	return buildStepRunner(ctx, dir, argv, env)
}

type pythonStoreKey struct{}

// withPythonStore makes the build steps that run with the returned context look
// for managed Pythons in store instead of in managedPythonDir.
func withPythonStore(ctx context.Context, store string) context.Context {
	return context.WithValue(ctx, pythonStoreKey{}, store)
}

// runResolvingStep runs a uv step that resolves versions instead of following a
// lock. The build cache keeps earlier index answers, which can hide a version
// published since, so uv asks the index again. A cached package is downloaded
// again only when the index cannot tell that it is current.
func runResolvingStep(ctx context.Context, dir string, argv, env []string) ([]byte, error) {
	if stepBuildCache(ctx) == nil {
		return buildStepRunner(ctx, dir, argv, env)
	}
	out, err := buildStepRunner(ctx, dir, append(slices.Clone(argv), "--refresh"), env)
	if err != nil && refusesRefresh(out) {
		return buildStepRunner(ctx, dir, argv, env)
	}
	return out, err
}

// refusesRefresh reports whether uv rejected --refresh because the project or
// the environment keeps it offline. There is no index to ask then, so the step
// is right without it.
func refusesRefresh(out []byte) bool {
	s := strings.ToLower(string(out))
	return strings.Contains(s, "cannot be used with") && strings.Contains(s, "--refresh") && strings.Contains(s, "offline")
}

// sandboxedRSync is rSyncFn's production default: process.SyncR's no-lockfile
// guard and error-wrapping, routing the actual `Rscript -e renv::restore(...)`
// exec through the same build sandbox as sandboxedPythonSync. renv evaluates
// the project's renv profile plus each package's configure/.onLoad scripts —
// also deployer-controlled code — so the same SEC-A1 rationale applies. See
// sandboxedPythonSync for why this duplicates process.SyncR instead of
// adding a seam there.
func sandboxedRSync(ctx context.Context, dir string, appEnv []string) error {
	lockfile := filepath.Join(dir, "renv.lock")
	if _, err := os.Stat(lockfile); errors.Is(err, fs.ErrNotExist) {
		return nil // no renv.lock — nothing to restore
	}
	lib, err := process.EnsureInterposedRLibrary(dir)
	if err != nil {
		return err
	}
	argv := process.RenvRestoreArgv(lib)
	indexEnv, restored := stepBuildCache(ctx).reuseRepositoryIndex(lockfile, appEnv)
	// The plain-output policy goes after the app's own env so an app-set
	// NO_COLOR cannot re-enable renv's escape sequences in output this function
	// embeds in a structured error (os/exec is last-occurrence-wins).
	buildEnv := slices.Concat(appEnv, indexEnv, process.RenvPlainOutputEnv())
	out, err := buildStepRunner(ctx, dir, argv, buildEnv)
	if err != nil {
		switch ctx.Err() {
		case context.DeadlineExceeded:
			return fmt.Errorf("build exceeded the build timeout: %w", ctx.Err())
		case context.Canceled:
			return fmt.Errorf("build canceled: %w", ctx.Err())
		}
		return fmt.Errorf("%w\n%s", err, process.StripANSI(out))
	}
	restored()
	return nil
}

// pythonSyncFn / rSyncFn are package-level indirections so tests can observe
// (or replace) host-side dependency installation. Production code always
// goes through sandboxedEnsureProject / sandboxedPythonSync / sandboxedRSync
// (SEC-A1: confined the same way the app process is, instead of running
// straight on the host).
var (
	pythonSyncFn    = sandboxedPythonSync
	rSyncFn         = sandboxedRSync
	ensureProjectFn = sandboxedEnsureProject
	// buildStepRunner is the same kind of indirection one level down, so a test
	// can supply the build output an interpreter would have produced without
	// requiring uv or Rscript on the machine running the test.
	buildStepRunner = runSandboxedBuildStep
)

// autoInstrumentPackages is the built-in overlay layered into a Python app's
// environment (uv run --with) when auto-instrumentation is on. distro wires
// the SDK and OTLP auto-configuration from the injected OTEL_* env;
// opentelemetry-instrument activates the installed instrumentors at startup.
// Coverage is the transport layer: inbound ASGI requests (Shiny for Python
// runs on Starlette) and outbound requests/httpx calls. Shiny for Python 1.6+
// emits its own session, reactive and output spans (scope
// co.posit.python-package.shiny) through the same SDK. The overlay never
// touches the app's venv or lockfile.
var autoInstrumentPackages = []string{
	"opentelemetry-distro",
	"opentelemetry-exporter-otlp",
	"opentelemetry-instrumentation-starlette",
	"opentelemetry-instrumentation-requests",
	"opentelemetry-instrumentation-httpx",
}

// instrumentOverlay returns the packages layered into the app's environment
// when auto-instrumentation is on (the built-in set, then operator extras),
// or nil when it is off. A nil overlay means an uninstrumented launch.
func instrumentOverlay(auto bool, extra []string) []string {
	if !auto {
		return nil
	}
	return append(slices.Clone(autoInstrumentPackages), extra...)
}

// buildCommandFn is a package-level indirection so tests can observe the
// auto-instrument decision and substitute runnable commands.
var buildCommandFn = buildShinyCommand

// AllocatePort returns an unused TCP port in the 20000–60000 range.
//
// Each candidate is verified with a short-lived bind on 127.0.0.1 so we never
// hand back a port already held by a survivor process from a prior shinyhub
// run (the counter starts anew on every startup; without the probe a
// restart could happily re-issue an in-use port and the spawned app would
// bind-fail). On range exhaustion the counter wraps; if no probed port in
// the range is bindable within maxAllocateProbes attempts, the OS is asked
// for any free port via :0.
func AllocatePort() int {
	for attempt := 0; attempt < maxAllocateProbes; attempt++ {
		p := portCounter.Add(1)
		if p > 60000 {
			// Another goroutine may have already reset; use CompareAndSwap to
			// let exactly one resetter win and avoid a thundering-herd reset.
			portCounter.CompareAndSwap(p, 20000)
			continue
		}
		if portIsBindable(int(p)) {
			return int(p)
		}
	}
	// Range fully saturated or every probe lost a race: defer to the kernel.
	if p := osAssignedPort(); p > 0 {
		return p
	}
	// Last resort: surface whatever the counter is on so the spawned process
	// fails loudly instead of this loop spinning forever.
	return int(portCounter.Load())
}

// maxAllocateProbes caps AllocatePort's bind-probe loop. The 20000–60000
// range holds 40 000 candidate ports, so 1 000 attempts is generous for any
// realistic deploy load and bounds the worst-case latency.
const maxAllocateProbes = 1000

// defaultHealthTimeout is the readiness deadline the deploy health check allows
// per boot attempt before declaring the app crashed on startup. A bundle can
// override it via [app] startup_timeout_seconds in shinyhub.toml.
const defaultHealthTimeout = 120 * time.Second

// defaultBuildTimeout bounds the host-side environment build (uv sync /
// renv::restore) when the bundle does not set [app] build_timeout_seconds.
// Generous: a cold first build of heavy native deps can take many minutes.
const defaultBuildTimeout = 900 * time.Second

// buildProgressInterval is how often a long build emits a heartbeat log. A var
// (not const) so tests can shrink it without timing flakiness.
var buildProgressInterval = 15 * time.Second

// portIsBindable is a package-level indirection (not a plain func) so tests
// can make AllocatePort's wraparound logic deterministic without depending
// on real OS port state: a real bind probe can spuriously fail when the test
// machine happens to have a candidate port held by an unrelated process,
// which previously made the wraparound test flaky. Production always uses
// realPortIsBindable.
var portIsBindable = realPortIsBindable

// realPortIsBindable returns true if a TCP listener can be opened on
// 127.0.0.1:port right now. The probe listener is closed immediately; the
// caller is responsible for reserving the port via the actual app process
// before another concurrent allocation re-probes the same value.
func realPortIsBindable(port int) bool {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// osAssignedPort asks the kernel for any free TCP port on 127.0.0.1.
// Returns 0 if even that fails (host is out of ephemeral ports).
func osAssignedPort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0
	}
	defer l.Close()
	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		return 0
	}
	return addr.Port
}

// Params controls a deploy operation.
type Params struct {
	Slug string
	// AppID is the owning app's numeric DB id, threaded onto each replica's
	// StartParams so a runtime can namespace per-app external resources (e.g.
	// Fargate secret store names and task-def families) without a slug collision
	// across a delete-then-recreate. Zero is allowed for local-only deploys.
	AppID     int64
	BundleDir string
	// Command overrides auto-detection. If empty, the app type is detected from
	// the bundle and the appropriate runtime command is built per replica.
	Command  []string
	Env      []string
	Workers  int
	Replicas int // 0 → 1 (single-replica fallback); also the fallback total when Placement is empty
	// Placement maps tier name → replica count. Empty means "all Replicas on the
	// default tier", reproducing single-tier behavior. When set, the sum of its
	// counts is the authoritative replica total and Replicas is ignored.
	Placement map[string]int
	// TierOrder is the config-declared tier order used to lay out placement
	// counts deterministically over a single global replica index space. Empty
	// is treated as just the default tier.
	TierOrder []string
	// DefaultTier is the tier a replica runs under when Placement is empty or a
	// tier is otherwise unresolved. Empty falls back to process.DefaultTier.
	DefaultTier     string
	Manager         *process.Manager
	Proxy           *proxy.Proxy
	HealthTimeout   time.Duration // 0 means defaultHealthTimeout (or [app] startup_timeout_seconds)
	MemoryLimitMB   int           // 0 = no limit
	CPUQuotaPercent int           // 0 = no limit; 100 = 1 full core
	// MaxSessionsPerReplica caps the per-replica active connection count the
	// proxy will route cookie-less requests to; saturated pools shed with
	// 503 + Retry-After. 0 = unlimited (caller should resolve the runtime
	// default before calling).
	MaxSessionsPerReplica int
	// IdentityHeaders is the app's resolved effective identity-forwarding
	// flag (ResolveIdentityHeaders over the app column + global config).
	// Run pushes it to the proxy pool alongside the session cap.
	IdentityHeaders bool
	// HealthCheck is called after each replica starts to verify it is ready.
	// It receives the runtime-returned endpoint URL (e.g. http://127.0.0.1:PORT).
	// If nil, the default HTTP health poller (waitHealthy) is used.
	HealthCheck func(endpointURL string, timeout time.Duration, transport http.RoundTripper) error
	// StartupSampler observes the replica's full process-group RSS from runtime
	// start until readiness succeeds or fails. The largest successful-start
	// sample is returned in Result and can be persisted for future surge sizing.
	// Nil disables startup memory telemetry without affecting deployment.
	StartupSampler process.Sampler
	// ContentDigest, DeploymentID, and AppVersion travel with the launch so a
	// remote runtime can pull-by-digest and stamp recovery labels. Empty/zero is
	// allowed for local-only deploys but every API launch path now populates them.
	ContentDigest string
	DeploymentID  int64
	AppVersion    string
	// GenerationScoped stages a complete fixed-replica generation beside the
	// active pool. It is never visible until the caller explicitly activates it.
	GenerationScoped bool
	// GroupedHandoff stages one healthy worker in the existing monotonic slot space.
	GroupedHandoff bool
	// GroupedSlotFloor fences sparse grouped slots from all old runtime identities.
	GroupedSlotFloor int
	// RecordRuntimePolicy durably binds the resolved isolation before boot.
	RecordRuntimePolicy func() error
	// Preparation selects how the deploy-time preparation phase behaves. The
	// zero value (PrepareRequired) is normal promotion. Callers bringing an
	// already-promoted bundle back up set an activation mode so recovery neither
	// re-runs app-controlled hooks nor fails on a rebuild.
	Preparation PreparationMode
	// NewVersion says that the bundle was just uploaded and nothing of it has
	// run. Only then may its build and hooks write the app's build cache, which
	// later versions install from: an app can write its version's directory, so a
	// build of a version that has run executes what the app left there.
	NewVersion bool
	// ColocateWorkers pins every replica of this pool to one of the named worker
	// node ids, overriding least-loaded placement. The control plane sets it for
	// a shared-mount consumer so each replica lands on a worker that also hosts
	// its source's provisioned data. Empty means unconstrained placement. Only
	// worker-routing tiers honor it; a tier whose runtime ignores TargetWorker
	// (the native local tier) is unaffected.
	ColocateWorkers []string
	// WorkerIsolation is the per-app isolation mode stored in the DB (may be
	// empty, meaning "inherit fleet default"). DefaultWorkerIsolation is the
	// fleet-level fallback from config. Both are set by withTierPlacement and
	// drive SetPoolMode inside Run.
	WorkerIsolation        string
	DefaultWorkerIsolation string
	// WorkerGroupedSize, WorkerMaxWorkers, and WorkerWarmSpares configure the elastic pool when
	// mode is grouped or per_session; ignored for multiplex.
	WorkerGroupedSize int
	WorkerMaxWorkers  int
	WorkerWarmSpares  int
	// PrepareOnly builds the bundle and runs its post-deploy hooks without
	// booting anything and without registering a pool with the proxy. It is how
	// a deploy to an app the operator stopped still rejects a broken bundle at
	// deploy time while leaving the app down. The returned PoolResult carries no
	// replicas.
	PrepareOnly bool
	// PreparationIntent describes the serving state during a prepare-only run.
	// Its zero value makes no claim about whether an app is serving or stopped.
	PreparationIntent PreparationIntent
	// Progress receives safe, user-facing lifecycle updates. Run may call it
	// concurrently while replicas boot; callers must serialize their sink.
	Progress func(deployevent.Event)
	// ReplicaStarted runs immediately after the runtime returns a concrete PID /
	// container and endpoint, before the potentially long health check. Schedule
	// activation uses it to durably record ownership of an in-flight replacement
	// so startup recovery can reap or retry it after a control-plane crash.
	ReplicaStarted func(Result) error
	// LaunchReservationHeld is activation-specific. GuardUntilAcknowledged is
	// used by every durable API launch so native app code cannot exec before
	// ReplicaStarted persists its runtime identity. See process.StartParams.
	LaunchReservationHeld  bool
	GuardUntilAcknowledged bool
	// Tracer records the deploy's phase spans (deploy.run, deploy.build,
	// deploy.post_deploy_hooks, deploy.replica and its start/health children).
	// Nil records nothing and adds no work.
	Tracer trace.Tracer
	// TraceCtx carries the span the phase spans parent under, typically the
	// deploy request's server span. It is read for span parentage only, never
	// for cancellation: every phase keeps deriving its own deadline from
	// context.Background(), so a client that disconnects cannot abort a deploy.
	// Nil makes deploy.run a root span.
	TraceCtx context.Context
	// runSpan is the deploy.run span while Run executes, so a decision made deep
	// in the boot path (reusing a prepared environment) is recorded on it.
	runSpan trace.Span
}

func (p Params) report(event deployevent.Event) {
	if p.Progress != nil {
		p.Progress(event)
	}
}

// Result contains identifiers for a single successfully deployed replica.
type Result struct {
	Index               int
	PID                 int
	Port                int
	EndpointURL         string
	Tier                string
	Provider            string
	WorkerID            string
	StartupPeakRSSBytes int64
}

// ReplicaStartError reports a failure after the runtime returned a concrete
// replica identity. CleanupConfirmed is true only when the manager proved that
// exact runtime instance stopped. Activation callers use that proof to clear
// the durable pre-health identity before retrying; without it, the identity
// must remain quarantined for repair.
type ReplicaStartError struct {
	Cause            error
	CleanupError     error
	CleanupConfirmed bool
}

func (e *ReplicaStartError) Error() string {
	if e == nil {
		return "replica start failed"
	}
	if e.CleanupError != nil {
		return fmt.Sprintf("%v; replacement cleanup: %v", e.Cause, e.CleanupError)
	}
	return e.Cause.Error()
}

func (e *ReplicaStartError) Unwrap() []error {
	if e == nil {
		return nil
	}
	if e.CleanupError != nil {
		return []error{e.Cause, e.CleanupError}
	}
	return []error{e.Cause}
}

func stoppedReplicaStartError(cause, cleanupErr error) error {
	return &ReplicaStartError{
		Cause:            cause,
		CleanupError:     cleanupErr,
		CleanupConfirmed: cleanupErr == nil || errors.Is(cleanupErr, process.ErrReplicaNotFound),
	}
}

// PoolResult contains the full set of replicas that were successfully booted.
// Failed lists the indices whose boot failed in a partial-success deploy, so
// the caller can persist them as crashed and let the watcher reconcile the
// pool back up to the desired replica count.
type PoolResult struct {
	Replicas []Result
	Failed   []int
	// HooksDeclared and HooksRun make a successful preparation auditable. A
	// zero HooksSkipped value alone cannot distinguish "no hooks configured"
	// from "all configured hooks ran".
	HooksDeclared int
	HooksRun      int
	// HooksSkipped counts post-deploy hooks declared in the manifest that were
	// not run because the runtime prepares dependencies inside a container
	// (the host has no view of the app's environment). 0 when hooks ran or none
	// were declared. The API relays this so the developer learns their hooks
	// did not execute instead of finding out only from the server log.
	HooksSkipped int
}

// distinctTiers returns the unique tiers present in an assignment set, in first
// appearance order.
func distinctTiers(asn []process.TierAssignment) []string {
	seen := make(map[string]struct{}, len(asn))
	var out []string
	for _, a := range asn {
		if _, ok := seen[a.Tier]; ok {
			continue
		}
		seen[a.Tier] = struct{}{}
		out = append(out, a.Tier)
	}
	return out
}

// effectiveDefaultTier returns the tier a replica runs under when placement is
// empty or a tier is unresolved.
func (p Params) effectiveDefaultTier() string {
	if p.DefaultTier != "" {
		return p.DefaultTier
	}
	return process.DefaultTier
}

// assignments expands this deploy's placement into deterministic (index, tier)
// assignments over a single global index space. An empty placement assigns
// max(Replicas, 1) replicas to the default tier, reproducing single-tier
// behavior exactly.
func (p Params) assignments() ([]process.TierAssignment, error) {
	fallback := p.Replicas
	if fallback <= 0 {
		fallback = 1
	}
	return process.ExpandPlacement(p.Placement, p.TierOrder, fallback, p.effectiveDefaultTier())
}

// TierForIndex returns the tier assigned to the given global replica index.
// Indices outside the expanded assignment set (e.g. a watchdog restarting a
// replica beyond the current placement total) fall back to the default tier so
// recovery never wedges.
func (p Params) TierForIndex(index int) string {
	asn, err := p.assignments()
	if err != nil {
		return p.effectiveDefaultTier()
	}
	for _, a := range asn {
		if a.Index == index {
			return a.Tier
		}
	}
	return p.effectiveDefaultTier()
}

// hostPreparesDeps reports whether host-side dependency installation should run
// for a boot touching the given tiers. It returns true if the Manager is nil
// (test/no-runtime path) or if any of the named tiers prepares deps on the
// host: the bundle's host venv is shared, so a single host sync serves every
// native replica while container replicas ignore it.
func (p Params) hostPreparesDeps(tiers ...string) bool {
	if p.Manager == nil {
		return true
	}
	for _, t := range tiers {
		if p.Manager.HostPreparesDepsFor(t) {
			return true
		}
	}
	return false
}

// resolveBootParams resolves Command defaults, HealthCheck defaults, and
// HealthTimeout defaults for a pool/replica boot. hostDeps reports whether
// host-side dependency installation should run (false under container-only
// tiers). Returns the resolved base command, detected app type, the effective
// auto-instrumentation setting (meaningful only for inferred-command Python
// boots), the effective health-check func, and the effective timeout.
//
// Command resolution order:
//  1. Params.Command (API-supplied override) — skip manifest and type detection.
//  2. shinyhub.toml [app] command — manifest absent = nil manifest, inferred path;
//     manifest present but unparseable = fatal (deploys already reject bad manifests,
//     so an unreadable on-disk one is a pre-validation bundle or a hand-edit, and
//     silently ignoring a declared command could boot the wrong server).
//  3. Type detection (app.py / app.R) — falls through when no manifest command.

// resolveBuildTimeout returns the per-bundle build budget: manifest
// [app] build_timeout_seconds, else the platform default.
func resolveBuildTimeout(m *Manifest) time.Duration {
	if m != nil && m.App.BuildTimeoutSeconds != nil {
		return time.Duration(*m.App.BuildTimeoutSeconds) * time.Second
	}
	return defaultBuildTimeout
}

// buildEnvironment runs the host-side dependency build under one timeout covering
// the whole phase, with periodic progress logs. It owns the single uv sync: /
// renv restore: error prefix that deployfail.Classify keys on, so a build failure
// (including project preparation or a timeout) is reported build_failed before
// any candidate replicas are started.
func buildEnvironment(p Params, appType string, buildTimeout time.Duration, overlay []string) (err error) {
	buildTool := "uv sync"
	if appType == "r" {
		buildTool = "renv::restore"
	}
	p, end := p.startPhase("deploy.build",
		attribute.String("shinyhub.deploy.app_type", appType),
		attribute.String("shinyhub.deploy.build_tool", buildTool))
	defer func() { end(err) }()

	// The build executes deployer-controlled code that must see the same
	// per-app env the app process receives at start (e.g. private
	// package-index credentials stored as app env vars). A resolver failure
	// fails the build closed: building without the app's variables would
	// surface as a misleading downstream error (missing index credentials
	// read as "package not found").
	appEnv, err := p.Manager.ResolveBundleAppEnv(p.Slug, p.BundleDir)
	if err != nil {
		return fmt.Errorf("resolve app env: %w", err)
	}

	// Only a bounded number of builds run on the host at once. A build that
	// finds the gate full waits its turn and says so in the deploy's progress
	// stream, so the operator sees "queued", not a stalled deploy. The wait is
	// its own phase: every consumer already renders a phase's start, heartbeat
	// and completion, so the queue shows up in a terminal spinner, in CI logs
	// and in the dashboard without any of them learning a new event shape.
	gate := activeBuildGate.Load()
	queued := time.Now()
	waitedAtGate := false
	release, err := gate.acquire(context.Background(), buildProgressInterval, func(running, waiting int, waited time.Duration) {
		slog.Info("deploy: waiting for a build slot", "slug", p.Slug, "running", running, "limit", gate.limit(), "waiting", waiting, "waited", waited.Round(time.Second))
		occupancy := fmt.Sprintf("(%d of %d running, %d queued)", running, gate.limit(), waiting)
		if !waitedAtGate {
			waitedAtGate = true
			p.report(deployevent.Phase("build_queue", deployevent.StatusStarted, "Waiting for a build slot "+occupancy))
			return
		}
		e := deployevent.Phase("build_queue", deployevent.StatusProgress, "Still waiting for a build slot "+occupancy)
		e.ElapsedSeconds = int64(waited.Seconds())
		p.report(e)
	})
	if err != nil {
		return fmt.Errorf("wait for build slot: %w", err)
	}
	defer release()
	if waitedAtGate {
		waited := time.Since(queued)
		slog.Info("deploy: build slot acquired", "slug", p.Slug, "waited", waited.Round(time.Second))
		message := "Build slot acquired"
		if waited >= time.Second {
			message += fmt.Sprintf(" after %s", waited.Round(time.Second))
		}
		e := deployevent.Phase("build_queue", deployevent.StatusCompleted, message)
		e.ElapsedSeconds = int64(waited.Seconds())
		p.report(e)
	}

	// The build deadline is its own, never TraceCtx's: a deploy outlives the
	// request that started it. It starts here, once the gate has opened, so
	// time spent queued behind other builds never counts against the budget.
	ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
	defer cancel()

	start := time.Now()
	p.report(deployevent.Phase("dependencies", deployevent.StatusStarted,
		fmt.Sprintf("Building %s dependencies (budget %s)", appType, buildTimeout)))
	slog.Info("deploy: building environment", "slug", p.Slug, "type", appType, "budget_s", buildTimeout.Seconds())
	// State the effective package-index configuration up front (redacted) so
	// the build log answers "which indexes did this build see" - the silent
	// absence of an expected index var is otherwise diagnosable only from a
	// downstream "not found in the package registry".
	// A Python bundle's requirements.txt index options are part of that
	// configuration; an unreadable file is left for the build step to report.
	logEnv := appEnv
	var redact func(string) string
	if appType == "python" {
		redact = requirementsRedactor(p.BundleDir, append(process.SanitizedEnv(), appEnv...))
		if build, err := process.ReadRequirementsBuild(p.BundleDir, appEnv); err == nil {
			logEnv = build.Env
			if len(build.Flags) > 0 {
				slog.Info("deploy: requirements.txt disables package indexes", "slug", p.Slug, "flags", strings.Join(build.Flags, " "))
			}
		}
	}
	if indexes := collectIndexEnv(effectiveEnv(append(process.SanitizedEnv(), logEnv...)), redact); len(indexes) > 0 {
		slog.Info("deploy: package index configuration", "slug", p.Slug, "indexes", strings.Join(indexes, ", "))
	}
	stop := startBuildProgress(p, start)
	defer stop()
	// Held open over all steps: a later one installs what an earlier one
	// fetched, and may not be able to fetch it again. uv add leaves the
	// credentials of a Git requirement out of the project that uv sync reads.
	cache := p.openBuildCache()
	defer cache.close()
	ctx = withBuildCache(ctx, cache)
	if cache == nil && !hostEnvironmentPresent(p.BundleDir, appType) {
		seedBuildCaches(ctx, p.BundleDir)
	}

	switch appType {
	case "python":
		if cerr := ensureProjectFn(ctx, p.BundleDir, appEnv); cerr != nil {
			p.report(deployevent.Phase("dependencies", deployevent.StatusFailed, "Python project preparation failed"))
			return fmt.Errorf("uv sync: prepare Python project: %w", cerr)
		}
		if err := pythonSyncFn(ctx, p.BundleDir, appEnv); err != nil {
			p.report(deployevent.Phase("dependencies", deployevent.StatusFailed, "Python dependency build failed"))
			return fmt.Errorf("uv sync: %w", err)
		}
		if err := preparePythonOverlay(ctx, p.BundleDir, overlay, appEnv); err != nil {
			slog.Warn("deploy: Python instrumentation environment unavailable", "slug", p.Slug, "err", err)
			p.report(deployevent.Phase("dependencies", deployevent.StatusWarning, "Python auto-instrumentation unavailable"))
		}
		precompileModules(ctx, p.BundleDir)
	case "r":
		if err := requireRDependencies(ctx, p.BundleDir); err != nil {
			p.report(deployevent.Phase("dependencies", deployevent.StatusFailed, "R dependency build failed"))
			return fmt.Errorf("renv restore: %w", err)
		}
		if err := rSyncFn(ctx, p.BundleDir, appEnv); err != nil {
			p.report(deployevent.Phase("dependencies", deployevent.StatusFailed, "R dependency build failed"))
			return fmt.Errorf("renv restore: %w", err)
		}
	}
	slog.Info("deploy: environment built", "slug", p.Slug, "elapsed", time.Since(start).Round(time.Second))
	e := deployevent.Phase("dependencies", deployevent.StatusCompleted, "Dependencies ready")
	e.ElapsedSeconds = int64(time.Since(start).Seconds())
	p.report(e)
	return nil
}

// requireRDependencies fails an inferred R build that has no path to shiny.
//
// renv::restore has nothing to restore without renv.lock, so the build phase
// installed nothing and still completed - and the deploy reported "Dependencies
// ready" before dying two minutes later in the readiness window with a generic
// "it likely crashed on startup", while the real cause sat in the app log as
// `there is no package called 'shiny'`. The assumption behind the no-op holds
// for Python, where a bundle can legitimately run against an ambient
// interpreter, and does not hold for R without qualification: shiny is in no
// base R installation.
//
// It IS reachable from a site library the operator installed, which
// RLibPathsExpr deliberately keeps on the search path behind the bundle's own.
// A missing lockfile therefore is not by itself the fault, so the ambient
// library is probed before failing and a host carrying shiny keeps deploying
// lockfile-free bundles exactly as before.
//
// The check is scoped to the inferred path. A bundle that declares its own
// [app] command manages its packages itself and never reaches here, because
// resolveBundleCommand returns an empty appType for it.
func requireRDependencies(ctx context.Context, bundleDir string) error {
	// Plumber APIs use R without Shiny. Keep their dependency preparation
	// independent of this Shiny-specific missing-package check.
	if m, err := LoadManifest(bundleDir); err == nil && m != nil && m.App.Framework == "plumber" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "renv.lock")); err == nil {
		return nil
	}
	if rShinyInstalledFn(ctx) {
		return nil
	}
	return errors.New("no renv.lock in the bundle and no shiny package in the host R library, so " +
		"nothing installs shiny and the app cannot load it at startup. Run renv::init() then " +
		"renv::snapshot() in the app directory and redeploy, install shiny into the server's R " +
		"library, or declare `[app] command` in shinyhub.toml if the app installs its own packages")
}

// rShinyInstalledFn is the seam that lets the check run on a machine without R.
var rShinyInstalledFn = rShinyInstalled

// rShinyInstalled reports whether shiny resolves anywhere on the ambient R
// library search path. A host with no Rscript at all answers false, which is
// the honest answer: that host cannot run the app either.
func rShinyInstalled(ctx context.Context) bool {
	probe, cancel := context.WithTimeout(ctx, rProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probe, "Rscript", "-e",
		"quit(status = if (length(find.package('shiny', quiet = TRUE)) > 0) 0 else 1)")
	cmd.Env = process.SanitizedEnv()
	return cmd.Run() == nil
}

// rProbeTimeout bounds the shiny probe. Loading a bare R session is
// sub-second; anything longer is a sick host, and waiting on it would spend
// the build budget to reach the same failure the health check reaches anyway.
const rProbeTimeout = 30 * time.Second

// startBuildProgress emits a heartbeat every buildProgressInterval until the
// returned stop func is called, so a long build is visibly alive in the log.
// stop blocks until the goroutine has exited, so no heartbeat can fire after
// buildEnvironment returns (keeps the slog default and tests deterministic).
func startBuildProgress(p Params, start time.Time) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(buildProgressInterval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				elapsed := time.Since(start)
				slog.Info("deploy: still building environment", "slug", p.Slug, "elapsed", elapsed.Round(time.Second))
				e := deployevent.Phase("dependencies", deployevent.StatusProgress, "Still building dependencies")
				e.ElapsedSeconds = int64(elapsed.Seconds())
				p.report(e)
			}
		}
	}()
	return func() { close(done); <-finished }
}

func resolveBootParams(p Params, hostDeps bool) (baseCmd []string, appType string, autoInstrument bool, hc func(string, time.Duration, http.RoundTripper) error, timeout time.Duration, err error) {
	// One manifest load per boot, shared by the command override, the [tracing]
	// auto override, and the [app] startup_timeout_seconds. File absent = nil
	// manifest (inferred path, fleet defaults, platform-default timeout).
	// Present but unparseable = fatal: deploys already reject bad manifests, so
	// an unreadable on-disk manifest is a pre-validation bundle or a hand-edit,
	// and silently ignoring it could boot the wrong server or apply the wrong
	// readiness deadline.
	m, merr := LoadManifest(p.BundleDir)
	if merr != nil {
		return nil, "", false, nil, 0, fmt.Errorf("read manifest: %w", merr)
	}

	baseCmd, appType, err = resolveBundleCommand(p, m, hostDeps)
	if err != nil {
		return nil, "", false, nil, 0, err
	}
	// Only inferred-command Python boots resolve auto-instrumentation:
	// opentelemetry-instrument is Python-only, and user-supplied commands are
	// never rewritten. appType is set only on the inferred path.
	if appType == "python" {
		autoInstrument = resolveAutoInstrument(p, m)
	}
	// baseCmd remains nil for inferred-command boots — bootReplica constructs
	// the per-replica command using the real port once it is allocated.

	hc = p.HealthCheck
	if hc == nil {
		readyPath := defaultReadinessPath(m)
		readyStatus := 0
		if m != nil {
			if m.App.ReadinessPath != "" {
				readyPath = m.App.ReadinessPath
			}
			if m.App.ReadinessStatus != nil {
				readyStatus = *m.App.ReadinessStatus
			}
		}
		hc = func(endpointURL string, timeout time.Duration, transport http.RoundTripper) error {
			return waitHealthyContract(endpointURL, readyPath, readyStatus, timeout, transport, nil)
		}
	}
	timeout = p.HealthTimeout
	if timeout == 0 {
		// A bundle can lengthen (or shorten) its own readiness deadline via
		// [app] startup_timeout_seconds for an app that legitimately warms up
		// slowly at import; otherwise fall back to the platform default.
		if m != nil && m.App.StartupTimeoutSeconds != nil {
			timeout = time.Duration(*m.App.StartupTimeoutSeconds) * time.Second
		} else {
			timeout = defaultHealthTimeout
		}
	}
	return baseCmd, appType, autoInstrument, hc, timeout, nil
}

// PreparationMode selects how a deploy treats the preparation phase: the
// host-side dependency build and the manifest's post-deploy hooks.
//
// Promoting a new bundle and re-activating one that already served are
// different operations. A promotion must prepare, and must fail when
// preparation fails, or the app serves without its declared build steps. An
// activation restores a bundle whose hooks already ran; re-running
// app-controlled hooks there is wrong, and failing the whole operation because
// a rebuild hiccuped turns an unattended safety net into a way to lose the app.
type PreparationMode int

const (
	// PrepareRequired is normal promotion: build, run hooks, fail on either.
	PrepareRequired PreparationMode = iota
	// PrepareSkip activates a deployment already recorded as prepared. Its
	// environment is built and its hooks have run, so neither is repeated.
	PrepareSkip
	// PrepareBestEffort activates a deployment whose preparation state is
	// unknown - typically one predating the record, including an elastic bundle
	// from before elastic apps were prepared at all. The build is attempted so a
	// never-built bundle can still come up, but a failure is logged and the
	// activation continues. Hooks are not run: they are app-controlled and this
	// is a recovery path.
	PrepareBestEffort
)

// ActivationPreparation picks the preparation mode for bringing an
// already-promoted bundle back up on a path with someone waiting on the result:
// restart, rollback, a settings change, and a replica booted on demand (a wake
// from hibernation, a crash restart).
//
// A bundle recorded as prepared has a built environment and has already run its
// post-deploy hooks, so repeating either is wrong: hooks are app-controlled and
// nothing guarantees a second run is safe, and a rebuild puts a full `uv sync`
// or `renv::restore` in front of every boot. PrepareSkip still verifies the
// environment is on disk and rebuilds it when it is not. A bundle whose
// preparation state predates the record gets the full treatment, which is
// exactly what it has been getting until now.
//
// It differs from the restore path in the fallback only. Restore is unattended
// recovery and must never fail, so it degrades to PrepareBestEffort. Here a
// preparation failure should surface rather than be swallowed.
func ActivationPreparation(prepared bool) PreparationMode {
	if prepared {
		return PrepareSkip
	}
	return PrepareRequired
}

// runsHooks reports whether this mode should execute post-deploy hooks. Only a
// promotion does.
func (m PreparationMode) runsHooks() bool { return m == PrepareRequired }

// buildsDeps reports whether this mode should attempt the dependency build.
func (m PreparationMode) buildsDeps() bool { return m != PrepareSkip }

// buildIsFatal reports whether a failed dependency build should fail the deploy.
func (m PreparationMode) buildIsFatal() bool { return m == PrepareRequired }

// HostEnvironmentReady reports whether a bundle can be launched without first
// building its dependencies. It is the exported form of the check the deploy
// path applies before skipping preparation, for callers that launch a bundle
// outside a deploy - notably the elastic worker spawner, which starts workers on
// demand long after the deploy that prepared them.
//
// appType is the detected type (LaunchPlan.AppType); an empty value means the
// bundle declares its own command and manages its own environment, so there is
// nothing to verify.
func HostEnvironmentReady(bundleDir, appType string) bool {
	if appType == "" {
		return true
	}
	return hostEnvironmentPresent(bundleDir, appType)
}

// hostEnvironmentPresent reports whether the built environment that a skipped
// preparation would launch against actually exists in the bundle. It answers
// "can this bundle start without building", not "was this bundle ever built" -
// the `prepared` record answers the latter and cannot see a wiped or
// never-created environment.
//
// A bundle that builds its dependencies at launch (the requirements.txt path,
// `uv run --with-requirements`) needs nothing on disk beforehand, so it reports
// true: there is no environment to miss.
func hostEnvironmentPresent(bundleDir, appType string) bool {
	isDir := func(parts ...string) bool {
		fi, err := os.Stat(filepath.Join(append([]string{bundleDir}, parts...)...))
		return err == nil && fi.IsDir()
	}
	switch appType {
	case "python":
		// hostDeps is true here by construction (the caller gates on it), which
		// is the same value buildCommand uses to choose `--frozen --no-sync`.
		if !useProjectMode(bundleDir, true) {
			return true
		}
		if !isDir(".venv") {
			return false
		}
		// The directory existing is not enough. A venv's interpreter is a symlink
		// to a system or managed Python; upgrading or removing that Python leaves
		// the venv in place with a dangling link, which is the common way a
		// previously-good environment stops working across a host change. Stat
		// follows symlinks, so a broken one fails here and we rebuild instead of
		// launching a venv that cannot start. A venv that is present and resolvable
		// but subtly corrupt is out of scope: detecting that means executing it,
		// and the boot health check is the backstop.
		for _, interp := range [][]string{{".venv", "bin", "python"}, {".venv", "Scripts", "python.exe"}} {
			if _, err := os.Stat(filepath.Join(append([]string{bundleDir}, interp...)...)); err == nil {
				return true
			}
		}
		return false
	case "r":
		// renv::restore is a no-op without a lockfile, so a bundle without one
		// manages its own packages and has no restored library to check.
		if _, err := os.Stat(filepath.Join(bundleDir, "renv.lock")); err != nil {
			return true
		}
		// Where the restored packages live depends on who owns the project
		// library: renv's own activation puts it under renv/library, while a
		// bundle with a bare lockfile gets the one ShinyHub interposed.
		if lib := process.InterposedRLibrary(bundleDir); lib != "" {
			return isDir(lib)
		}
		return isDir("renv", "library")
	}
	return true
}

// resolveBundleCommand resolves a bundle's base launch command and, for
// inferred-command bundles, builds its host-side environment. It is the single
// place that decides both "what does this bundle launch" and "does the host
// build it", shared by the fixed-replica boot and the elastic prepare path so
// the two cannot drift apart.
//
// baseCmd is nil for inferred-command bundles: bootReplica constructs the
// per-replica command once a port is allocated. appType is set only on that
// inferred path, and is the caller's signal that the bundle was type-detected.
func resolveBundleCommand(p Params, m *Manifest, hostDeps bool) (baseCmd []string, appType string, err error) {
	if len(p.Command) == 0 && m != nil && m.App.Framework != "" {
		if _, err := ResolveLaunch(p.BundleDir, LaunchOptions{Port: 1}); err != nil {
			return nil, "", err
		}
	}
	switch {
	case len(p.Command) > 0:
		return p.Command, "", nil
	case m != nil && len(m.App.Command) > 0:
		// Boot-time re-validation covers rollbacks to bundles deployed before
		// stricter rules. The template is stored UNSUBSTITUTED: {port} is
		// per-replica and substituted in bootReplicaAttempt.
		if verr := validateCommandTemplate(m.App.Command); verr != nil {
			return nil, "", fmt.Errorf("manifest [app] command: %w", verr)
		}
		return m.App.Command, "", nil
	default:
		appType = DetectAppType(p.BundleDir)
		// Detection is silent by construction, so an ambiguous bundle is reported
		// here - the one place every inferred boot passes through - rather than
		// left for the operator to infer from the runtime the app ended up on.
		for _, warning := range AppTypeWarnings(p.BundleDir) {
			slog.Warn("deploy: ambiguous app type", "slug", p.Slug, "detail", warning)
			p.report(deployevent.Phase("bundle", deployevent.StatusWarning, warning))
		}
		if appType == "python" {
			reportRequirementsIndexOverride(p)
		}
		// Container runtimes prepare dependencies inside the image/container, so
		// running uv sync / renv::restore on the host would leak host state into
		// what is supposed to be an isolated boot path (and fail outright on
		// hosts where uv/Rscript aren't installed). hostDeps is resolved by the
		// caller from the tiers this boot touches.
		switch appType {
		case "python", "r":
			// Convert a requirements.txt-only Python app into a uv project (best-
			// effort), then sync deps - all under one build_timeout_seconds budget
			// (default 900s) so a hung build cannot block the deploy forever. On a
			// promotion a build failure exits here, before any process starts, so
			// it is reported build_failed, distinct from the readiness window; on
			// an activation it is logged and the bundle comes back up anyway.
			build, fatal := p.Preparation.buildsDeps(), p.Preparation.buildIsFatal()
			// PrepareSkip is an optimization, not a promise. The `prepared` record
			// says preparation once succeeded, not that its output still exists:
			// the venv can be wiped, the apps dir can be tmpfs-backed across a
			// host reboot, a managed interpreter can break under a host upgrade,
			// and a deployment prepared under a container runtime never built a
			// host environment at all - switching that app to the native runtime
			// leaves `prepared` true with nothing on disk. An inferred host launch
			// is `uv run --frozen --no-sync`, which does no repair, so skipping
			// here would boot against nothing and surface as an unexplained
			// readiness failure. Verify, and rebuild when the environment is
			// actually absent.
			//
			// The recovery build is never fatal: the boot health check is the real
			// gate, and making it fatal would re-break the unattended restore path
			// this mode exists to protect.
			if hostDeps && !build {
				if hostEnvironmentPresent(p.BundleDir, appType) {
					p.markBuildReused()
				} else {
					slog.Warn("activation: prepared environment is missing; rebuilding it",
						"slug", p.Slug, "deployment_id", p.DeploymentID, "version", p.AppVersion)
					build, fatal = true, false
				}
			}
			if hostDeps && build {
				var overlay []string
				if appType == "python" && resolveAutoInstrument(p, m) {
					overlay = instrumentOverlay(true, p.Manager.AutoInstrumentExtraPackages())
				}
				if berr := buildEnvironment(p, appType, resolveBuildTimeout(m), overlay); berr != nil {
					if fatal {
						return nil, "", berr
					}
					slog.Warn("activation: dependency build failed; continuing with the existing environment",
						"slug", p.Slug, "deployment_id", p.DeploymentID, "version", p.AppVersion, "err", berr)
				}
			}
			return nil, appType, nil
		default:
			return nil, "", fmt.Errorf("no app entrypoint found in %s (add app.py, app.R, or ui.R and server.R, or declare [app] command in shinyhub.toml)", p.BundleDir)
		}
	}
}

// prepareElasticPool runs the once-per-deploy preparation for an elastic
// (grouped / per_session) pool, which has no fixed replicas to boot.
//
// Preparation cannot be deferred to the workers. They spawn on demand, minutes
// or days after the deploy returns, and they launch with `uv run --frozen
// --no-sync`, which performs no dependency work of its own: a build skipped here
// never happens at all. A post-deploy hook skipped here is worse still, because
// the app then serves without whatever the hook was declared to produce, and the
// deploy that dropped it reported success. Running both here is also the only
// way a failure can still fail the deploy rather than surfacing as a worker that
// mysteriously never becomes healthy on a user's first request.
//
// The returned PoolResult carries no replicas: the caller marks the app running
// and the proxy spawns workers on demand.
func prepareElasticPool(p Params, hostDeps bool, mode config.WorkerIsolationMode) (*PoolResult, error) {
	res, err := prepareBundle(p, hostDeps)
	if err != nil {
		return nil, err
	}
	slog.Info("deploy: elastic mode prepared; workers spawn on demand",
		"slug", p.Slug, "mode", mode,
		"hooks_declared", res.HooksDeclared, "hooks_run", res.HooksRun,
		"hooks_skipped", res.HooksSkipped)
	return res, nil
}

// prepareBundle runs the once-per-deploy preparation - dependency build,
// command validation, post-deploy hooks - and returns a PoolResult with no
// replicas. Shared by the elastic path (whose workers spawn later, on demand)
// and the prepare-only path (where nothing is meant to spawn at all), so a
// bundle that cannot be built fails the deploy in both.
func prepareBundle(p Params, hostDeps bool) (*PoolResult, error) {
	m, err := LoadManifest(p.BundleDir)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	// Discards the command: elastic workers re-resolve it per spawn via
	// ResolveLaunch, and a prepare-only deploy resolves it again at start.
	// Called for its build and its validation, so a bad command template fails
	// the deploy instead of every future worker spawn.
	if _, _, err := resolveBundleCommand(p, m, hostDeps); err != nil {
		return nil, err
	}
	hooksDeclared, hooksRun, hooksSkipped, err := runManifestPostDeployHooks(p, hostDeps)
	if err != nil {
		return nil, err
	}
	return &PoolResult{HooksDeclared: hooksDeclared, HooksRun: hooksRun, HooksSkipped: hooksSkipped}, nil
}

// resolveAutoInstrument resolves the effective auto-instrumentation setting
// for a boot: the fleet default carried on the Manager, overridden in either
// direction by the bundle manifest's [tracing] auto. The caller supplies the
// already-loaded manifest (nil when the bundle has none).
func resolveAutoInstrument(p Params, m *Manifest) bool {
	auto := false
	if p.Manager != nil {
		auto = p.Manager.AutoInstrumentAppsDefault()
	}
	if m != nil && m.Tracing.Auto != nil {
		auto = *m.Tracing.Auto
	}
	return auto
}

// Run orchestrates a parallel pool deploy: spawns N replicas concurrently,
// health-checks each, and registers surviving replicas with the reverse proxy.
// Partial failure (some replicas healthy, some not) is accepted and logged.
// All-fail returns an error.
func Run(p Params) (res *PoolResult, err error) {
	if p.RecordRuntimePolicy != nil {
		if err := p.RecordRuntimePolicy(); err != nil {
			return nil, fmt.Errorf("record generation worker isolation: %w", err)
		}
	}
	asn, err := p.assignments()
	if err != nil {
		return nil, fmt.Errorf("expand placement: %w", err)
	}
	total := len(asn)
	p, end := p.startPhase("deploy.run",
		attribute.Int("shinyhub.deploy.replicas", total),
		attribute.Bool("shinyhub.deploy.prepare_only", p.PrepareOnly))
	if p.Tracer != nil {
		p.runSpan = trace.SpanFromContext(p.TraceCtx)
	}
	defer func() { end(err) }()

	// A prepare-only deploy stops here: build the bundle, run its hooks, boot
	// nothing. The proxy pool is deliberately left as the caller deregistered
	// it, so no request can reach a worker for an app that is meant to be down;
	// the pool is rebuilt by the start that brings the app back up.
	if p.PrepareOnly {
		res, perr := prepareBundle(p, p.hostPreparesDeps(distinctTiers(asn)...))
		if perr != nil {
			return nil, perr
		}
		message := p.PreparationIntent.message()
		p.report(deployevent.Phase("replicas", deployevent.StatusCompleted, message))
		slog.Info("deploy: bundle prepared without starting it",
			"slug", p.Slug,
			"hooks_declared", res.HooksDeclared, "hooks_run", res.HooksRun,
			"hooks_skipped", res.HooksSkipped)
		return res, nil
	}

	p.Proxy.SetPoolAppID(p.Slug, p.AppID)
	resolvedMode := config.WorkerIsolationMode(ResolveWorkerIsolation(p.WorkerIsolation, p.DefaultWorkerIsolation))
	if p.GenerationScoped {
		policy := proxy.GenerationPolicy{Mode: resolvedMode, GroupedSize: p.WorkerGroupedSize, MaxWorkers: p.WorkerMaxWorkers, WarmSpares: p.WorkerWarmSpares}
		slot, err := p.Proxy.StageGenerationWithPolicy(p.Slug, p.DeploymentID, total, policy, p.GroupedSlotFloor)
		if err != nil {
			return nil, err
		}
		if p.GroupedHandoff {
			asn = []process.TierAssignment{{Index: slot, Tier: p.effectiveDefaultTier()}}
			total = 1
			p.annotate(attribute.Int("shinyhub.deploy.replicas", total))
		}
	} else {
		p.Proxy.SetPoolSize(p.Slug, total)
	}
	if !p.GenerationScoped {
		p.Proxy.SetPoolCap(p.Slug, p.MaxSessionsPerReplica)
		p.Proxy.SetPoolIdentityHeaders(p.Slug, p.IdentityHeaders)
	}
	// SetPoolMode propagates the worker-isolation strategy so the proxy can
	// apply the correct routing algorithm for this pool's sessions.
	if !p.GenerationScoped {
		p.Proxy.SetPoolMode(p.Slug, resolvedMode, p.WorkerGroupedSize, p.WorkerMaxWorkers)
		p.Proxy.SetPoolWarmSpares(p.Slug, p.WorkerWarmSpares)
	}

	// Host-side dep prep and post-deploy hooks are pool-wide: run them once if
	// any assigned tier prepares deps on the host.
	hostDeps := p.hostPreparesDeps(distinctTiers(asn)...)

	// Phase 1: elastic apps (grouped or per_session) are demand-driven. Workers
	// are spawned on first request via the proxy spawn callback; there are no
	// fixed replicas to boot, so boot errors surface at session time. The
	// preparation phase still runs here, because the deploy is the only moment
	// that happens exactly once, before any worker can serve a request, and that
	// can still fail the deploy.
	if !p.GroupedHandoff && (resolvedMode == config.IsolationGrouped || resolvedMode == config.IsolationPerSession) {
		res, err := prepareElasticPool(p, hostDeps, resolvedMode)
		if err == nil {
			p.Proxy.ReconcileElasticWarmSpares(p.Slug)
			p.report(deployevent.Phase("replicas", deployevent.StatusCompleted, "Workers ready on demand; warm spares provisioning"))
		}
		return res, err
	}

	baseCmd, appType, autoInstrument, hc, timeout, err := resolveBootParams(p, hostDeps)
	if err != nil {
		return nil, err
	}

	hooksDeclared, hooksRun, hooksSkipped, err := runManifestPostDeployHooks(p, hostDeps)
	if err != nil {
		return nil, err
	}

	// Pre-plan each replica's target worker before launching the pool so a
	// concurrent boot spreads across a tier's workers. Planning per-replica
	// inside the goroutines would have every replica read the same pre-deploy
	// load snapshot and stack onto the lowest-loaded worker; planning the whole
	// batch up front folds each assignment into the next pick.
	targets := planPoolWorkers(p, asn)

	type bootResult struct {
		idx int
		res Result
		err error
	}
	results := make(chan bootResult, total)
	var wg sync.WaitGroup
	var finished atomic.Int64
	started := deployevent.Phase("replicas", deployevent.StatusStarted, fmt.Sprintf("Starting %d replica(s)", total))
	started.Total = total
	p.report(started)

	for _, a := range asn {
		wg.Add(1)
		go func(a process.TierAssignment) {
			defer wg.Done()
			r, err := bootReplica(p, a.Index, a.Tier, targets[a.Index], baseCmd, appType, autoInstrument, hc, timeout)
			current := int(finished.Add(1))
			replica := a.Index + 1
			message := fmt.Sprintf("Replica %d ready", replica)
			if err != nil {
				message = fmt.Sprintf("Replica %d failed readiness", replica)
			}
			e := deployevent.Phase("replicas", deployevent.StatusProgress, message)
			e.Current, e.Total, e.Replica = current, total, &replica
			p.report(e)
			results <- bootResult{idx: a.Index, res: r, err: err}
		}(a)
	}
	wg.Wait()
	close(results)

	ok := make([]Result, 0, total)
	var failed []int
	var bootErrs []error
	for br := range results {
		if br.err != nil {
			bootErrs = append(bootErrs, fmt.Errorf("replica %d: %w", br.idx, br.err))
			failed = append(failed, br.idx)
			continue
		}
		ok = append(ok, br.res)
	}
	sort.Slice(ok, func(a, b int) bool { return ok[a].Index < ok[b].Index })
	sort.Ints(failed)

	if len(ok) == 0 {
		if p.GenerationScoped {
			p.Proxy.AbortGeneration(p.Slug, p.DeploymentID)
		}
		p.report(deployevent.Phase("replicas", deployevent.StatusFailed, "No replicas became ready"))
		return nil, fmt.Errorf("all replicas failed health check: %w", errors.Join(bootErrs...))
	}
	if p.GenerationScoped && len(failed) > 0 {
		if stopErr := p.Manager.StopGeneration(p.Slug, p.DeploymentID); stopErr != nil {
			bootErrs = append(bootErrs, fmt.Errorf("stop incomplete candidate: %w", stopErr))
		}
		p.Proxy.AbortGeneration(p.Slug, p.DeploymentID)
		p.report(deployevent.Phase("replicas", deployevent.StatusFailed, "Candidate generation was not completely ready"))
		return nil, fmt.Errorf("candidate generation incomplete: %w", errors.Join(bootErrs...))
	}
	for _, e := range bootErrs {
		slog.Warn("replica boot failed", "slug", p.Slug, "err", e)
	}
	status := deployevent.StatusCompleted
	message := fmt.Sprintf("%d/%d replicas ready", len(ok), total)
	if len(failed) > 0 {
		status = deployevent.StatusWarning
	}
	e := deployevent.Phase("replicas", status, message)
	e.Current, e.Total = len(ok), total
	p.report(e)
	return &PoolResult{
		Replicas: ok, Failed: failed,
		HooksDeclared: hooksDeclared, HooksRun: hooksRun, HooksSkipped: hooksSkipped,
	}, nil
}

// runManifestPostDeployHooks loads shinyhub.toml from the bundle and runs any
// post-deploy hooks before the replicas start. Hooks run only when the
// runtime prepares dependencies on the host: in docker mode, dependency
// installation happens inside the container and the host has no view of the
// app's venv, so running hooks here would observe the wrong environment.
// Docker-runtime users should bake setup steps into their image entrypoint
// instead.
//
// Hook output is written to a per-app deploy log under the bundle dir
// (./deploy-hooks.log) so operators can inspect what ran without needing
// the parent process's stdout. A best-effort tail is also slog-emitted on
// failure to make the cause obvious in the server log.
// runManifestPostDeployHooks returns declared/run/skipped counts so a caller
// can distinguish a manifest with no hooks from one whose hooks all ran.
// skipped is non-zero only under a container runtime; a returned error means
// an executed hook failed.
func runManifestPostDeployHooks(p Params, hostDeps bool) (declared, run, skipped int, err error) {
	p, end := p.startPhase("deploy.post_deploy_hooks")
	defer func() {
		if p.Tracer != nil {
			p.annotate(
				attribute.Int("shinyhub.deploy.hooks.declared", declared),
				attribute.Int("shinyhub.deploy.hooks.run", run),
				attribute.Int("shinyhub.deploy.hooks.skipped", skipped))
		}
		end(err)
	}()
	manifest, err := LoadManifest(p.BundleDir)
	if err != nil {
		return 0, 0, 0, err
	}
	hooks := manifest.PostDeploy()
	if len(hooks) == 0 {
		return 0, 0, 0, nil
	}
	declared = len(hooks)
	// An activation brings back a bundle whose hooks already ran when it was
	// promoted. They are app-controlled code with app-controlled side effects,
	// so re-running them on a recovery path is not safe to assume idempotent -
	// and this path exists to get the app serving again, not to rebuild it.
	if !p.Preparation.runsHooks() {
		slog.Info("activation: skipping post-deploy hooks for an already-promoted bundle",
			"slug", p.Slug, "deployment_id", p.DeploymentID, "version", p.AppVersion, "hooks", len(hooks))
		return declared, 0, 0, nil
	}
	if !hostDeps {
		slog.Warn("skipping post-deploy hooks under non-host runtime; bake them into the image entrypoint instead",
			"slug", p.Slug, "hooks", len(hooks))
		e := deployevent.Phase("hooks", deployevent.StatusWarning,
			fmt.Sprintf("Skipped %d post-deploy hook(s): this runtime prepares inside its container", len(hooks)))
		e.Total = len(hooks)
		p.report(e)
		return declared, 0, declared, nil
	}

	// Hooks are app-controlled code that must see the same per-app env the app
	// process receives at start (RunPostDeployHooks layers extraEnv between the
	// sanitized server base and the sandbox vars). Merge the caller-supplied
	// Env (localrun --env) with the app's stored env; a resolver failure fails
	// the hook phase closed, matching buildEnvironment.
	appEnv, err := p.Manager.ResolveBundleAppEnv(p.Slug, p.BundleDir)
	if err != nil {
		return declared, 0, 0, fmt.Errorf("resolve app env: %w", err)
	}
	hookEnv := p.Manager.PlatformDefaultEnvFor(process.StartParams{
		Slug: p.Slug, Index: -1, DeploymentID: p.DeploymentID,
		AppVersion: p.AppVersion, ContentDigest: p.ContentDigest,
	})
	hookEnv = append(append(hookEnv, p.Env...), appEnv...)
	hookEnv, _ = tracing.MergeResourceAttributes(hookEnv, nil)
	if p.TraceCtx != nil && p.Tracer != nil {
		carrier := propagation.MapCarrier{}
		propagation.TraceContext{}.Inject(p.TraceCtx, carrier)
		if tp := carrier.Get("traceparent"); tp != "" {
			hookEnv = append(hookEnv, "TRACEPARENT="+tp, "TRACESTATE="+carrier.Get("tracestate"))
		}
	}

	logPath := filepath.Join(p.BundleDir, "deploy-hooks.log")
	// Build code of the app has run in the bundle, so whatever it left at the
	// log's name is replaced rather than opened.
	logFile, ferr := createInBundle(p.BundleDir, filepath.Base(logPath))
	if ferr != nil {
		return declared, 0, 0, fmt.Errorf("create %s: %w", logPath, ferr)
	}
	defer logFile.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = context.WithValue(ctx, hookInstrumentationKey{}, hookInstrumentation{
		overlay:  instrumentOverlay(resolveAutoInstrument(p, manifest), p.Manager.AutoInstrumentExtraPackages()),
		hostDeps: hostDeps,
	})
	started := time.Now()
	e := deployevent.Phase("hooks", deployevent.StatusStarted, fmt.Sprintf("Running %d post-deploy hook(s)", len(hooks)))
	e.Total = len(hooks)
	p.report(e)
	// Held open over all hooks and the copy below: a later one may need what an
	// earlier one fetched, without a way to fetch it again.
	cache := p.openBuildCache()
	defer cache.close()
	ctx = withBuildCache(ctx, cache)
	err = runPostDeployHooks(ctx, p.BundleDir, hooks, hookEnv, logFile, func(index int, hook Hook, completed bool) {
		status := deployevent.StatusProgress
		message := fmt.Sprintf("Running hook %d/%d", index+1, len(hooks))
		if completed {
			message = fmt.Sprintf("Hook %d/%d completed", index+1, len(hooks))
		}
		e := deployevent.Phase("hooks", status, message)
		e.Current, e.Total = index+1, len(hooks)
		p.report(e)
	})
	if err == nil && cache != nil {
		// A hook can link files from the build cache, with ln or a link mode of
		// its own. The app can write to its version's files, and through such a
		// link it would change what later versions install.
		if err = process.SeparateFiles(p.BundleDir); err != nil {
			err = fmt.Errorf("give the version its own copy of files that a post-deploy hook linked: %w", err)
		}
	}
	if err != nil {
		slog.Warn("post-deploy hook failed", "slug", p.Slug, "log", logPath, "err", err)
		p.report(deployevent.Phase("hooks", deployevent.StatusFailed, "Post-deploy hook failed"))
		return declared, 0, 0, err
	}
	// An app that brings its own command prepares its environment when it
	// starts, with the version's own uv cache. Put what the hooks fetched there,
	// so the start does not download it again while its health check runs.
	if len(p.Command) > 0 || len(manifest.App.Command) > 0 {
		SeedUVCache(ctx, p.BundleDir)
	}
	e = deployevent.Phase("hooks", deployevent.StatusCompleted, fmt.Sprintf("%d post-deploy hook(s) completed", len(hooks)))
	e.Current, e.Total, e.ElapsedSeconds = len(hooks), len(hooks), int64(time.Since(started).Seconds())
	p.report(e)
	return declared, declared, 0, nil
}

// createInBundle creates a server-owned file at the top of a bundle directory,
// replacing whatever has the name.
func createInBundle(bundleDir, name string) (*os.File, error) {
	bundle, err := fsx.OpenDir(bundleDir)
	if err != nil {
		return nil, err
	}
	defer bundle.Close()
	return fsx.CreateFile(bundle, name, 0o644)
}

// planPoolWorkers maps each assignment's replica index to the worker the
// Manager planned for it, grouping the pool by tier (in first-appearance order)
// so each tier's batch is planned together and spreads across that tier's
// workers. Tiers whose runtime does not route to workers (the native local
// tier) return no targets and their replicas self-place, which is a no-op for a
// runtime that ignores TargetWorker. A nil Manager (test/no-runtime path) yields
// no targets.
func planPoolWorkers(p Params, asn []process.TierAssignment) map[int]string {
	out := map[int]string{}
	if p.Manager == nil {
		return out
	}
	byTier := map[string][]int{}
	var tierOrder []string
	for _, a := range asn {
		if _, seen := byTier[a.Tier]; !seen {
			tierOrder = append(tierOrder, a.Tier)
		}
		byTier[a.Tier] = append(byTier[a.Tier], a.Index)
	}
	for _, tier := range tierOrder {
		indices := byTier[tier]
		// A shared-mount consumer is confined to the workers hosting its source
		// data; pin its replicas across that set (round-robin) instead of letting
		// the runtime spread them least-loaded across the whole tier. Tiers whose
		// runtime ignores TargetWorker (native local) drop the pin harmlessly.
		if len(p.ColocateWorkers) > 0 {
			for i, idx := range indices {
				out[idx] = p.ColocateWorkers[i%len(p.ColocateWorkers)]
			}
			continue
		}
		nodes := p.Manager.PlanPlacement(tier, p.Slug, len(indices))
		for i, idx := range indices {
			if i < len(nodes) {
				out[idx] = nodes[i]
			}
		}
	}
	return out
}

// bootReplica starts a single replica, retrying once with an uninstrumented
// fallback command if the instrumented launch fails to start or pass its health
// check. A bad overlay (dependency conflict with the app's pins, a broken
// instrumentor) is an observability regression, not an outage: the uv resolution
// error is visible in the app's own log, and the fallback is flagged in the server
// log.
//
// Each attempt obtains its launch command via bootReplicaAttempt, which calls the
// shared ResolveLaunch seam. The retry passes AutoInstrumentDefault:false to get
// the uninstrumented command, re-deriving it cleanly through the seam.
func bootReplica(p Params, idx int, tier, targetWorker string, baseCmd []string, appType string, autoInstrument bool, hc func(string, time.Duration, http.RoundTripper) error, timeout time.Duration) (res Result, err error) {
	p, end := p.startPhase("deploy.replica", attribute.Int("shinyhub.replica", idx))
	defer func() { end(err) }()
	var attemptedInstrumentation bool
	res, attemptedInstrumentation, err = bootReplicaAttempt(p, idx, tier, targetWorker, baseCmd, autoInstrument, hc, timeout)
	// A launch cancelled by a concurrent stop is not a failed launch: the stop
	// asked for the replica to be gone, so relaunching it would undo the stop.
	if err != nil && attemptedInstrumentation && baseCmd == nil && appType == "python" && !errors.Is(err, process.ErrStartCancelled) {
		// The instrumented launch failed; retry with the uninstrumented fallback.
		// bootReplicaAttempt calls ResolveLaunch with AutoInstrumentDefault:false,
		// re-deriving the uninstrumented command through the shared seam.
		slog.Warn("deploy: instrumented launch failed; retrying without auto-instrumentation",
			"slug", p.Slug, "index", idx, "err", err)
		p.annotate(attribute.Bool("shinyhub.deploy.instrumented_fallback", true))
		res, _, err = bootReplicaAttempt(p, idx, tier, targetWorker, baseCmd, false, hc, timeout)
	}
	return res, err
}

// bootReplicaAttempt starts a single replica: allocates a port, builds the
// launch command via ResolveLaunch (the shared seam), starts the process,
// health-checks it, and registers it with the proxy. baseCmd is the
// already-resolved base command template from resolveBootParams (nil means
// the command is inferred from the bundle type). instrument controls whether
// the OTEL overlay is applied to inferred Python commands.
// targetWorker pins the replica to a pre-planned worker (empty means the runtime
// self-places, e.g. a single-replica watchdog restart or a worker-agnostic tier).
func bootReplicaAttempt(p Params, idx int, tier, targetWorker string, baseCmd []string, instrument bool, hc func(string, time.Duration, http.RoundTripper) error, timeout time.Duration) (Result, bool, error) {
	port := AllocatePort()

	bindHost := "127.0.0.1"
	var extraPackages []string
	if p.Manager != nil {
		bindHost = p.Manager.AppBindHostFor(tier)
		extraPackages = p.Manager.AutoInstrumentExtraPackages()
	}

	// Build the launch command via the shared ResolveLaunch seam. Dep-prep
	// already ran pool-wide in Run; PrepHostDeps:false so no prep steps are
	// added here. CommandHostDeps gates project-mode for synthesized projects.
	// autoInstrument carries the per-attempt value (false on the retry).
	// HonorManifestTracing is false: resolveBootParams already applied the
	// manifest [tracing] override when computing autoInstrument.
	// AutoInstrumentExtraPackages rides the fleet-wide config regardless of
	// the per-attempt instrument value: instrumentOverlay drops it anyway
	// when auto resolves false.
	plan, err := ResolveLaunch(p.BundleDir, LaunchOptions{
		AppPath:                     "/app/" + p.Slug,
		CommandOverride:             baseCmd,
		Port:                        port,
		Workers:                     p.Workers,
		BindHost:                    bindHost,
		AutoInstrumentExtraPackages: extraPackages,
		PrepHostDeps:                false,
		CommandHostDeps:             p.hostPreparesDeps(tier),
		AutoInstrumentDefault:       instrument,
		HonorManifestTracing:        false,
	})
	if err != nil {
		return Result{}, false, fmt.Errorf("resolve launch: %w", err)
	}
	cmd := plan.Command

	// plan.Env carries the launch-coupled environment (PORT, plus anything the
	// bundle requires, e.g. the renv policy when it can activate renv). It goes
	// after the deploy-supplied env so the plan wins on duplicate keys, matching the
	// elastic spawner and `shinyhub run`, which consume plan.Env directly.
	env := append(append([]string{}, p.Env...), plan.Env...)

	_, endStart := p.startPhase("deploy.replica.start")
	info, err := p.Manager.Start(process.StartParams{
		Slug:                         p.Slug,
		AppID:                        p.AppID,
		Index:                        idx,
		Tier:                         tier,
		Dir:                          p.BundleDir,
		Command:                      cmd,
		Port:                         port,
		Env:                          env,
		MemoryLimitMB:                p.MemoryLimitMB,
		CPUQuotaPercent:              p.CPUQuotaPercent,
		AppVersion:                   p.AppVersion,
		DeploymentID:                 p.DeploymentID,
		GenerationScoped:             p.GenerationScoped && !p.GroupedHandoff,
		ContentDigest:                p.ContentDigest,
		TargetWorker:                 targetWorker,
		MaxSessions:                  p.MaxSessionsPerReplica,
		LaunchReservationHeld:        p.LaunchReservationHeld,
		GuardUntilAcknowledged:       p.GuardUntilAcknowledged,
		PythonInstrumentationMissing: plan.AppType == "python" && !plan.Instrumented,
	})
	endStart(err)
	if err != nil {
		return Result{}, plan.Instrumented, fmt.Errorf("start: %w", err)
	}
	startedResult := Result{
		Index: idx, PID: info.PID, Port: port, EndpointURL: info.EndpointURL,
		Tier: info.Tier, Provider: info.Provider, WorkerID: info.WorkerID,
	}
	if p.ReplicaStarted != nil {
		if err := p.ReplicaStarted(startedResult); err != nil {
			stopErr := stopDeployReplica(p, idx, true)
			if stopErr != nil {
				slog.Warn("deploy: confirmed stop after start-persistence failure", "slug", p.Slug, "index", idx, "err", stopErr)
			}
			return Result{}, plan.Instrumented, stoppedReplicaStartError(fmt.Errorf("record started replica: %w", err), stopErr)
		}
	}
	if err := acknowledgeDeployReplica(p, idx); err != nil {
		stopErr := stopDeployReplica(p, idx, true)
		if stopErr != nil {
			slog.Warn("deploy: confirmed stop after start-acknowledgement failure", "slug", p.Slug, "index", idx, "err", stopErr)
		}
		return Result{}, plan.Instrumented, stoppedReplicaStartError(fmt.Errorf("acknowledge started replica: %w", err), stopErr)
	}
	finishStartupRSSObservation := observeStartupRSSForDeploy(p, idx)
	startupRSSObservationFinished := false
	defer func() {
		if !startupRSSObservationFinished {
			_ = finishStartupRSSObservation()
		}
	}()
	replica := idx + 1
	e := deployevent.Phase("replicas", deployevent.StatusProgress, fmt.Sprintf("Replica %d started; checking readiness", replica))
	e.Replica = &replica
	p.report(e)

	// Resolve the route transport for the worker Start actually placed on, so a
	// replica on any of a tier's workers is dialed with that worker's mTLS
	// transport. Empty for the local tier (no remote transport).
	transport := p.Manager.TransportForWorker(tier, info.WorkerID)

	// Run the health check. The default poller also watches process liveness via
	// the Manager so a crash on startup fails fast (and clearly) instead of
	// burning the full health timeout polling a dead endpoint. A custom hc
	// (injected in tests) is used as-is.
	var healthErr error
	_, endHealth := p.startPhase("deploy.replica.health",
		attribute.Int64("shinyhub.deploy.health_timeout_ms", timeout.Milliseconds()))
	if p.HealthCheck != nil {
		healthErr = hc(info.EndpointURL, timeout, transport)
	} else {
		healthErr = waitHealthyContract(info.EndpointURL, plan.ReadyPath, plan.ReadyStatus, timeout, transport, func() bool {
			i, ok := getDeployReplica(p, idx)
			return ok && i.Status == process.StatusRunning
		})
	}
	endHealth(healthErr)
	startupPeakRSSBytes := finishStartupRSSObservation()
	startupRSSObservationFinished = true
	if healthErr != nil {
		serr := stopDeployReplica(p, idx, p.GuardUntilAcknowledged)
		if serr != nil {
			slog.Warn("deploy: stop replica after failed health check", "slug", p.Slug, "index", idx, "err", serr)
		}
		return Result{}, plan.Instrumented, stoppedReplicaStartError(fmt.Errorf("health: %w", healthErr), serr)
	}
	startedResult.StartupPeakRSSBytes = startupPeakRSSBytes

	var registerErr error
	if p.GenerationScoped && p.AppID > 0 {
		registerErr = p.Proxy.RegisterGenerationReplica(p.Slug, p.DeploymentID, idx, info.EndpointURL, transport, p.AppID)
	} else if p.GenerationScoped {
		registerErr = p.Proxy.RegisterGenerationReplica(p.Slug, p.DeploymentID, idx, info.EndpointURL, transport)
	} else if p.AppID > 0 {
		registerErr = p.Proxy.RegisterReplica(p.Slug, idx, info.EndpointURL, transport, p.DeploymentID, p.AppID)
	} else {
		registerErr = p.Proxy.RegisterReplica(p.Slug, idx, info.EndpointURL, transport, p.DeploymentID)
	}
	if registerErr != nil {
		serr := stopDeployReplica(p, idx, p.GuardUntilAcknowledged)
		if serr != nil {
			slog.Warn("deploy: stop replica after failed proxy register", "slug", p.Slug, "index", idx, "err", serr)
		}
		return Result{}, plan.Instrumented, stoppedReplicaStartError(fmt.Errorf("register: %w", registerErr), serr)
	}
	return startedResult, plan.Instrumented, nil
}

func acknowledgeDeployReplica(p Params, index int) error {
	if p.GenerationScoped {
		return p.Manager.AcknowledgeGenerationReplicaStart(p.Slug, p.DeploymentID, index)
	}
	return p.Manager.AcknowledgeReplicaStart(p.Slug, index)
}

func getDeployReplica(p Params, index int) (*process.ProcessInfo, bool) {
	if p.GenerationScoped {
		return p.Manager.GetGenerationReplica(p.Slug, p.DeploymentID, index)
	}
	return p.Manager.GetReplica(p.Slug, index)
}

func stopDeployReplica(p Params, index int, confirmed bool) error {
	if p.GenerationScoped {
		return p.Manager.StopGenerationReplica(p.Slug, p.DeploymentID, index, confirmed)
	}
	if confirmed {
		return p.Manager.StopReplicaConfirmed(p.Slug, index)
	}
	return p.Manager.StopReplica(p.Slug, index)
}

func observeStartupRSSForDeploy(p Params, index int) func() int64 {
	if p.StartupSampler == nil || p.Manager == nil {
		return func() int64 { return 0 }
	}
	var (
		handle process.RunHandle
		ok     bool
	)
	if p.GenerationScoped {
		handle, ok = p.Manager.HandleGenerationReplica(p.Slug, p.DeploymentID, index)
	} else {
		handle, ok = p.Manager.HandleReplica(p.Slug, index)
	}
	if !ok {
		return func() int64 { return 0 }
	}
	return observeStartupRSSHandle(p.StartupSampler, handle)
}

func observeStartupRSSHandle(sampler process.Sampler, handle process.RunHandle) func() int64 {
	stop := make(chan struct{})
	result := make(chan int64, 1)
	go func() {
		var peak int64
		sample := func() {
			stats, err := sampler.Sample(handle)
			if err == nil && stats.RSSBytes > peak {
				peak = stats.RSSBytes
			}
		}
		sample()
		ticker := time.NewTicker(startupRSSSampleInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				sample()
			case <-stop:
				sample()
				result <- peak
				return
			}
		}
	}()
	return func() int64 {
		close(stop)
		return <-result
	}
}

const startupRSSSampleInterval = 200 * time.Millisecond

// observeStartupRSS samples one stable runtime handle until the returned
// function is called. The final call takes one last sample, which captures the
// ready boundary even when startup finishes between ticks. Sampling errors are
// telemetry gaps, never deployment failures.
func observeStartupRSS(sampler process.Sampler, manager *process.Manager, slug string, index int) func() int64 {
	if sampler == nil || manager == nil {
		return func() int64 { return 0 }
	}
	handle, ok := manager.HandleReplica(slug, index)
	if !ok {
		return func() int64 { return 0 }
	}

	stop := make(chan struct{})
	result := make(chan int64, 1)
	go func() {
		var peak int64
		sample := func() {
			stats, err := sampler.Sample(handle)
			if err == nil && stats.RSSBytes > peak {
				peak = stats.RSSBytes
			}
		}
		sample()
		ticker := time.NewTicker(startupRSSSampleInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				sample()
			case <-stop:
				sample()
				result <- peak
				return
			}
		}
	}()

	return func() int64 {
		close(stop)
		return <-result
	}
}

// RunReplica boots a single replica at the given index. The proxy pool size
// must already be set to at least index+1 before calling this function.
// Used by the watchdog's per-replica crash-restart path.
func RunReplica(p Params, index int) (*Result, error) {
	if p.RecordRuntimePolicy != nil {
		if err := p.RecordRuntimePolicy(); err != nil {
			return nil, fmt.Errorf("record generation worker isolation: %w", err)
		}
	}
	tier := p.TierForIndex(index)
	baseCmd, appType, autoInstrument, hc, timeout, err := resolveBootParams(p, p.hostPreparesDeps(tier))
	if err != nil {
		return nil, err
	}
	// A shared-mount consumer is confined to the workers hosting its source data,
	// so a restarted replica must pin to one of them; index-keyed selection keeps
	// the choice deterministic and spreads restarts across the set. Without a
	// colocation pin the restart self-places against live load (empty target), so
	// the runtime picks the least-loaded worker.
	target := ""
	if len(p.ColocateWorkers) > 0 {
		target = p.ColocateWorkers[index%len(p.ColocateWorkers)]
	}
	r, err := bootReplica(p, index, tier, target, baseCmd, appType, autoInstrument, hc, timeout)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// resumeProbeTimeout bounds the abbreviated readiness probe after a resume. A
// resumed process may briefly fault its working set back from swap/zram; a short
// check avoids routing into a fault storm without paying the full cold-boot
// health timeout.
const resumeProbeTimeout = 15 * time.Second

// ResumeReplica restores a single suspended replica via the Manager's Snapshotter
// path, runs an abbreviated readiness probe, and registers the route. It mirrors
// RunReplica's post-start steps (health check + proxy register) but skips the
// cold boot and dependency prep. It returns a wrapped sentinel
// (ErrRuntimeNotSnapshotter / ErrReplicaNotSuspended / ErrReplicaNotFound) when
// the slot cannot be resumed, so the caller falls back to RunReplica.
func ResumeReplica(p Params, index int) (res *Result, err error) {
	if p.RecordRuntimePolicy != nil {
		if err := p.RecordRuntimePolicy(); err != nil {
			return nil, fmt.Errorf("validate generation worker isolation: %w", err)
		}
	}
	p, end := p.startPhase("deploy.replica",
		attribute.Int("shinyhub.replica", index),
		attribute.Bool("shinyhub.deploy.resume", true))
	unavailable := false
	defer func() {
		if unavailable {
			end(nil)
			return
		}
		end(err)
	}()
	ep, err := p.Manager.Resume(p.Slug, index)
	if err != nil {
		if resumeUnavailable(err) {
			// Nothing to resume, so the caller falls back to a cold boot: an
			// expected outcome, recorded on the span but not as an error. The
			// caller still receives err to choose that fallback.
			unavailable = true
			p.annotate(attribute.Bool("shinyhub.deploy.resume_unavailable", true))
		}
		return nil, err
	}
	// Prefer the tier the replica actually runs on (from the live entry) over the
	// placement-derived tier, so the route transport matches the resumed worker.
	tier := p.TierForIndex(index)
	port := 0
	if info, ok := p.Manager.GetReplica(p.Slug, index); ok {
		if info.Tier != "" {
			tier = info.Tier
		}
		port = info.Port
	}
	transport := p.Manager.TransportForWorker(tier, ep.WorkerID)

	hc := p.HealthCheck
	if hc == nil {
		m, err := LoadManifest(p.BundleDir)
		if err != nil {
			return nil, fmt.Errorf("resume readiness manifest: %w", err)
		}
		readyPath, readyStatus := defaultReadinessPath(m), 0
		if m != nil {
			if m.App.ReadinessPath != "" {
				readyPath = m.App.ReadinessPath
			}
			if m.App.ReadinessStatus != nil {
				readyStatus = *m.App.ReadinessStatus
			}
		}
		hc = func(endpoint string, timeout time.Duration, tr http.RoundTripper) error {
			return waitHealthyContract(endpoint, readyPath, readyStatus, timeout, tr, nil)
		}
	}
	if err := hc(ep.URL, resumeProbeTimeout, transport); err != nil {
		return nil, fmt.Errorf("resume readiness: %w", err)
	}
	var registerErr error
	if p.AppID > 0 {
		registerErr = p.Proxy.RegisterReplica(p.Slug, index, ep.URL, transport, p.DeploymentID, p.AppID)
	} else {
		registerErr = p.Proxy.RegisterReplica(p.Slug, index, ep.URL, transport, p.DeploymentID)
	}
	if registerErr != nil {
		return nil, fmt.Errorf("register: %w", registerErr)
	}
	return &Result{
		Index:       index,
		PID:         ep.Handle.PID,
		Port:        port,
		EndpointURL: ep.URL,
		Tier:        tier,
		Provider:    ep.Provider,
		WorkerID:    ep.WorkerID,
	}, nil
}

// resumeUnavailable reports whether a Manager.Resume error only means there is
// nothing to resume (no replica, a replica that is not suspended, or a runtime
// without snapshots), as opposed to a resume that was attempted and failed.
func resumeUnavailable(err error) bool {
	return errors.Is(err, process.ErrReplicaNotSuspended) ||
		errors.Is(err, process.ErrRuntimeNotSnapshotter) ||
		errors.Is(err, process.ErrReplicaNotFound)
}

// DetectAppType returns the runtime a bundle launches under: "python" for
// app.py, "r" for either R Shiny layout, or "" when neither is recognized.
//
// R has two ordinary layouts. app.R is the single-file form; ui.R plus
// server.R is the classic split form, which predates app.R and is still what
// most published Shiny examples and RStudio's own "New Shiny App" scaffold
// produce. shiny::runApp on a directory accepts either, so the launch command
// is identical and only detection has to tell them apart. server.R is the file
// that decides it, because a ui.R on its own cannot be run.
func DetectAppType(bundleDir string) string {
	return DetectAppTypeIn(bundleDir, func(name string) bool {
		_, err := os.Stat(filepath.Join(bundleDir, name))
		return err == nil
	})
}

// DetectAppTypeIn is DetectAppType for a bundle that is not yet on disk in
// its final form: present reports whether a root-level file will be in the
// bundle. A client assembling an upload uses it with the upload's own file
// list, so an entrypoint contributed by a shared input or excluded by an
// ignore file is judged as the server will judge the extracted bundle. The
// manifest is still read from bundleDir, which no input can replace.
func DetectAppTypeIn(bundleDir string, present func(name string) bool) string {
	if m, err := LoadManifest(bundleDir); err == nil && m != nil {
		switch m.App.Framework {
		case "fastapi":
			return "python"
		case "plumber":
			return "r"
		}
	}
	if present("app.py") {
		return "python"
	}
	if present("app.R") || present("server.R") {
		return "r"
	}
	return ""
}

// AppTypeWarnings reports what DetectAppType had to decide silently. Detection
// is first-match-wins over a fixed order, so a bundle carrying entrypoints for
// two runtimes deploys as the first one with nothing said - and a leftover
// app.py (an abandoned prototype, an editor scaffold, a merge artifact) then
// takes over an R developer's deploy, which surfaces only as an app that runs
// the wrong code. The warning names the winner and the loser so the fix is
// obvious. It is advisory: the precedence itself is unchanged, since bundles
// already deployed under it must keep deploying the same way.
//
// It returns nil for a bundle that declares its own [app] command; that bundle
// never reaches detection, so there is nothing ambiguous about it.
func AppTypeWarnings(bundleDir string) []string {
	if m, err := LoadManifest(bundleDir); err == nil && m != nil && len(m.App.Command) > 0 {
		return nil
	}
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(bundleDir, name))
		return err == nil
	}
	// The R entrypoint is named rather than assumed: a classic bundle loses to a
	// stray app.py exactly as a single-file one does, and an operator told to
	// look for "app.R" in a bundle that has none learns nothing.
	rEntrypoint := ""
	switch {
	case exists("app.R"):
		rEntrypoint = "app.R"
	case exists("server.R"):
		rEntrypoint = "server.R"
	}
	if exists("app.py") && rEntrypoint != "" {
		return []string{fmt.Sprintf("both app.py and %s found; app.py takes precedence and this deploys as a Python app. "+
			"Remove app.py, or declare `[app] command` in shinyhub.toml, to deploy the R app.", rEntrypoint)}
	}
	return nil
}

// rLaunchFlags are the Rscript flags every R app launches with. They are
// --vanilla minus --no-init-file: the workspace and host-environment isolation
// --vanilla provides is kept, but the bundle's own .Rprofile is sourced.
//
// Sourcing it is what makes an renv app work. renv installs into a project
// library under renv/library/<platform>/R-<ver>/<arch>, and the only thing that
// puts that path on .libPaths() is the .Rprofile renv::init() writes, which
// sources renv/activate.R. With the init file disabled the app starts against
// the system library alone and dies at its first library() call on a package
// the deploy just restored.
//
// A bundle that ships renv.lock without those files gets its project library
// from ShinyHub instead (process.InterposedRLibrary), put on the search path by
// rscriptCommand.
var rLaunchFlags = []string{"--no-save", "--no-restore", "--no-site-file", "--no-environ"}

// BuildRCommand returns the command to start an R Shiny app on the given port.
// bindHost is the address the app listens on inside its execution environment
// (the host for native, the container for Docker bridge mode).
func BuildRCommand(bundleDir string, port int, bindHost string) []string {
	expr := fmt.Sprintf(
		`shiny::runApp('.', host='%s', port=%d, launch.browser=FALSE)`, bindHost, port)
	return rscriptCommand(bundleDir, RResultCacheExpr+" "+expr)
}

// RResultCacheExpr makes the app's result cache directory Shiny's default
// cache, so bindCache results are shared across the app's sessions and
// processes and survive restarts, instead of living in one process's memory.
//
// It runs before runApp and only when ShinyHub provided SHINYHUB_CACHE_DIR.
// A cache the app chose itself wins: its .Rprofile runs before this and is
// detected by the is.null check, and a shinyOptions(cache = ...) in app.R or
// global.R runs later, inside runApp, and replaces this one. A directory that
// is missing or not writable, or a failure to open the cache, leaves the app
// on Shiny's in-memory cache, because a cache is never worth refusing to serve
// the app. The writability check matters: cachem opens a read-only directory
// without complaint and then fails every write, which surfaces in the app as
// an error from each bindCache.
const RResultCacheExpr = `local({ d <- Sys.getenv("SHINYHUB_CACHE_DIR"); ` +
	`if (nzchar(d) && is.null(shiny::getShinyOption("cache"))) ` +
	`if (!dir.exists(d) || file.access(d, 2) != 0) message("shinyhub: result cache unavailable: ", d, " is not a writable directory") else tryCatch(` +
	`shiny::shinyOptions(cache = cachem::cache_disk(d, max_size = as.numeric(Sys.getenv("SHINYHUB_CACHE_MAX_MB", "1024")) * 1024^2)), ` +
	`error = function(e) message("shinyhub: result cache unavailable: ", conditionMessage(e))) });`

// rscriptCommand assembles an Rscript invocation for expr under rLaunchFlags,
// so every R launch path shares one flag set. When ShinyHub supplied the
// bundle's project library at build time, the same library is put first on the
// search path here - the restore is worthless if the launch cannot see it.
func rscriptCommand(bundleDir, expr string) []string {
	if lib := process.InterposedRLibrary(bundleDir); lib != "" {
		expr = process.RLibPathsExpr(lib) + " " + expr
	}
	argv := append([]string{"Rscript"}, rLaunchFlags...)
	return append(argv, "-e", expr)
}

// useProjectMode reports whether to launch in uv project mode. An author-shipped
// pyproject.toml is project mode everywhere (it ships with the bundle). A
// pyproject SYNTHESIZED from requirements by this host is project mode only where
// this host prepared the deps and synced the .venv - a container/worker replica
// gets the bundle but not the .venv, so it falls back to requirements.txt.
func useProjectMode(bundleDir string, hostDeps bool) bool {
	if _, err := os.Stat(filepath.Join(bundleDir, "pyproject.toml")); err != nil {
		return false
	}
	if process.IsSynthesizedProject(bundleDir) {
		return hostDeps
	}
	return true
}

// buildCommand constructs the uv launch command for a bundle directory.
// In project mode (a pyproject.toml, author-shipped or synthesized by
// EnsureProject) the launch shape depends on where dependency prep happens:
//
// On-host (hostDeps true, the native runtime): the uv sync in resolveBootParams
// prepares the locked .venv BEFORE the per-replica health-check window, so the
// launch is `uv run --frozen --no-sync`, a pure exec against that .venv.
// --no-sync skips the implicit environment sync and --frozen skips lockfile
// resolution; a plain `uv run` would redo that work on start, and on a cold
// first boot the uncached resolve/download/build can stall past the health
// timeout and fail the boot. Keeping the on-host launch dependency-work-free
// moves that cost entirely into prep (untimed) and makes the boot itself
// deterministic, cold or warm.
//
// Off-host (hostDeps false: container and worker tiers): no prep ever runs and
// bundles never carry a .venv, so the launch itself must build the environment.
// With a shipped uv.lock that is `uv run --frozen` (sync from the lockfile,
// no resolution); without one it is a plain `uv run` (--frozen errors when the
// lockfile is absent). First-boot dependency work inside the health window is
// the existing off-host contract (the requirements path below behaves the same).
//
// Otherwise we pass --with-requirements so uv installs deps into an ephemeral
// environment. Instrumented starts use the prepared overlay on the native
// host and uv's --with overlay when dependencies are resolved at launch.
// bindHost has the same meaning as in BuildRCommand. hostDeps gates project
// mode for a synthesized project (see useProjectMode).
func buildShinyCommand(prefix []string, port int, bindHost string, _ bool) []string {
	return append(prefix, "shiny", "run", "app.py", "--host", bindHost, "--port", fmt.Sprintf("%d", port))
}

func pythonEnvironmentPrefix(bundleDir string, overlay []string, hostDeps bool) []string {
	base := []string{"uv", "run", "--no-project"}
	if useProjectMode(bundleDir, hostDeps) {
		switch _, lockErr := os.Stat(filepath.Join(bundleDir, "uv.lock")); {
		case hostDeps:
			base = []string{"uv", "run", "--frozen", "--no-sync"}
		case lockErr == nil:
			base = []string{"uv", "run", "--frozen"}
		default:
			base = []string{"uv", "run"}
		}
	} else if _, err := os.Stat(filepath.Join(bundleDir, "requirements.txt")); err == nil {
		// `uv run --with-requirements` ignores the file's index options. The
		// indexes arrive as env at process start; --no-index has no variable,
		// so it goes here. A file that cannot be read safely fails the launch
		// in process.Manager.Start, so an error is not handled twice.
		idx, _ := process.ReadRequirementsIndex(bundleDir, nil)
		base = append(append(base, idx.Args()...), "--with-requirements", "requirements.txt")
	}
	if len(overlay) > 0 {
		for _, pkg := range overlay {
			base = append(base, "--with", pkg)
		}
	}
	return base
}

// waitHealthy polls the app's root endpoint until it responds with a 2xx/3xx
// status or the deadline is exceeded. Each HTTP attempt is capped at 5 seconds.
// When transport is non-nil it is installed on the client (required for mTLS endpoints).
func waitHealthy(endpointURL string, timeout time.Duration, transport http.RoundTripper) error {
	return waitHealthyContract(endpointURL, "/", 0, timeout, transport, nil)
}

// waitHealthyOrExit polls the app's root endpoint until it responds with a
// 2xx/3xx status, the deadline is exceeded, or - when alive is non-nil - the
// process has exited before becoming healthy. Detecting the exit via alive()
// lets a crash-on-startup fail fast with a clear error instead of burning the
// full health timeout polling a dead endpoint (and muddying the failure as a
// timeout). A nil alive disables the liveness check (the plain HTTP poller).
func waitHealthyOrExit(endpointURL string, timeout time.Duration, transport http.RoundTripper, alive func() bool) error {
	return waitHealthyContract(endpointURL, "/", 0, timeout, transport, alive)
}

// Readiness poll pacing. A visitor waits for a waking app until a probe finds it
// ready, so the pause between probes is a tenth of the time already waited: the
// app is noticed at most about that much later than it could be. Probes of an app
// that does not listen yet are cheap refused connections. The upper bound keeps a
// slow boot from waiting on ever longer pauses, the lower one from being hammered.
const (
	healthPollMin = 20 * time.Millisecond
	healthPollMax = 200 * time.Millisecond
)

// healthPollDelay returns the pause after a failed probe, given the time waited
// since the first one.
func healthPollDelay(waited time.Duration) time.Duration {
	return min(max(waited/10, healthPollMin), healthPollMax)
}

// waitHealthyContract polls a bundle-declared path and status contract. A
// readyStatus of zero accepts 2xx/3xx. This rejects false-positive 4xx roots
// while still allowing redirects for frameworks with a canonical landing URL.
func waitHealthyContract(endpointURL, readyPath string, readyStatus int, timeout time.Duration, transport http.RoundTripper, alive func() bool) error {
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if transport != nil {
		client.Transport = transport
	}
	if readyPath == "" {
		readyPath = "/"
	}
	healthURL := strings.TrimSuffix(endpointURL, "/") + "/" + strings.TrimPrefix(readyPath, "/")
	started := time.Now()
	deadline := started.Add(timeout)
	lastStatus := 0
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
		if err != nil {
			cancel()
			return fmt.Errorf("build request for %s: %w", healthURL, err)
		}
		resp, err := client.Do(req)
		cancel()
		if err == nil {
			resp.Body.Close()
			lastStatus = resp.StatusCode
			if readyStatus > 0 && resp.StatusCode == readyStatus || readyStatus == 0 && resp.StatusCode >= 200 && resp.StatusCode < 400 {
				return nil
			}
		}
		if alive != nil && !alive() {
			return fmt.Errorf("app at %s crashed on startup before becoming healthy", endpointURL)
		}
		time.Sleep(healthPollDelay(time.Since(started)))
	}
	if lastStatus != 0 {
		return fmt.Errorf("app at %s did not become healthy within %s (last readiness status %d)", healthURL, timeout, lastStatus)
	}
	return fmt.Errorf("app at %s did not become healthy within %s", healthURL, timeout)
}

// ErrBundleTooLarge is returned by ExtractBundle when a single entry, or the
// combined size of all entries, exceeds the configured limits. Zip-bomb
// protection: uncompressed sizes in the zip header are attacker-controlled, so
// we also enforce the caps while streaming bytes to disk.
var ErrBundleTooLarge = errors.New("bundle exceeds extracted size limit")

// ErrBundleRejected is returned by ExtractBundle when a bundle entry violates
// the content policy (data dirs, forbidden extensions, etc.). Callers can use
// errors.Is to map this to a 422 Unprocessable Entity response.
var ErrBundleRejected = errors.New("bundle rejected")

// sanitizeFSError rewrites a filesystem error raised while handling an
// uploaded bundle so its message never contains a host path. os.MkdirAll,
// os.Open and os.OpenFile all fail with an *fs.PathError whose Path field is
// the absolute path under the operator's configured apps_dir, not something
// the deployer supplied or is entitled to see; label replaces it with context
// the deployer already has (a bundle-relative entry name, or a fixed phrase
// when no entry is in scope yet). The underlying cause (permission denied, no
// space left on device, ...) is kept via %w, so errors.Is against
// fs.ErrPermission, fs.ErrExist, fs.ErrNotExist, or a specific syscall errno
// still works; only the path is dropped. An error that is not a *fs.PathError
// carries no host path to begin with (a corrupt zip entry, say) and is
// returned unchanged.
func sanitizeFSError(label string, err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return fmt.Errorf("%s: %w", label, pathErr.Err)
	}
	return err
}

const (
	// DefaultMaxEntrySize caps the extracted size of a single file inside the
	// bundle. Matches the upload size cap — a single file can never be larger
	// than the full archive.
	DefaultMaxEntrySize int64 = 128 << 20
	// DefaultMaxBundleSize caps the combined extracted size of all entries.
	DefaultMaxBundleSize int64 = 512 << 20
	// maxBundleEntries caps the number of entries in a bundle. The size caps
	// bound total bytes but not entry count; a bundle of hundreds of thousands
	// of tiny entries would still explode inodes on the destination filesystem.
	maxBundleEntries = 10000
)

// safeFileMode strips group/other write bits and any setuid/setgid/sticky bits
// from a zip-declared file mode, preserving only the read/execute intent.
// Extracted bundle files are never group- or world-writable.
func safeFileMode(m os.FileMode) os.FileMode {
	if m.Perm()&0o100 != 0 {
		return 0o755
	}
	return 0o644
}

// ExtractBundle unzips src into destDir with the default size limits.
func ExtractBundle(src, destDir string) error {
	return ExtractBundleWithLimits(src, destDir, DefaultMaxEntrySize, DefaultMaxBundleSize)
}

// ExtractBundleWithLimits unzips src into destDir, rejecting any entry whose
// resolved path would escape destDir (zip-slip protection) and enforcing both
// a per-entry and aggregate size cap (zip-bomb protection). A zero or negative
// limit means unlimited.
func ExtractBundleWithLimits(src, destDir string, maxEntrySize, maxTotalSize int64) error {
	r, err := zip.OpenReader(src)
	if err != nil {
		if invalidArchiveError(err) {
			return fmt.Errorf("%w: upload a valid ZIP bundle; the archive is invalid or damaged", ErrBundleRejected)
		}
		return sanitizeFSError("open uploaded bundle", err)
	}
	defer r.Close()

	if len(r.File) > maxBundleEntries {
		return fmt.Errorf("%w: bundle has %d entries (limit %d)", ErrBundleTooLarge, len(r.File), maxBundleEntries)
	}

	if err := os.MkdirAll(destDir, 0755); err != nil {
		return sanitizeFSError("prepare extraction directory", err)
	}

	// Resolve destDir to its real absolute path once so comparisons are stable.
	absDestDir, err := filepath.Abs(destDir)
	if err != nil {
		return sanitizeFSError("resolve extraction directory", err)
	}
	// Entries are created through the open directory. Under per-app users,
	// code of a running version can write to the directory that holds the
	// versions, so a path would not keep naming the same directory.
	root, err := fsx.OpenDir(absDestDir)
	if err != nil {
		return sanitizeFSError("open extraction directory", err)
	}
	defer root.Close()

	rules := bundle.DefaultRules()
	seen := make(map[string]struct{})

	var total int64
	for _, f := range r.File {
		// filepath.Join cleans the path, which resolves any ".." components.
		target := filepath.Join(absDestDir, filepath.Clean(f.Name))

		// Verify the resolved path is still inside destDir.
		// filepath.Rel returns a path starting with ".." when target is outside
		// absDestDir. The separator-aware check catches both ".." and "../foo".
		rel, err := filepath.Rel(absDestDir, target)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: bundle entry %q escapes the destination directory", ErrBundleRejected, f.Name)
		}

		// Reject symlink entries outright: a bundle is application code, not a
		// place for links. Even though the path check above already blocks
		// traversal via the entry name, a materialized symlink could later be
		// followed to escape the bundle dir.
		if f.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: bundle entry %q is a symlink; symlinks are not allowed", ErrBundleRejected, f.Name)
		}

		// Apply bundle filter rules before any disk side effects. Cache dirs are
		// silently skipped; data dirs and disallowed extensions are hard errors.
		decision := rules.Inspect(f.Name, int64(f.UncompressedSize64))
		switch decision {
		case bundle.FilterAccept:
			// proceed with extraction
		case bundle.FilterSkipCacheDir:
			continue
		case bundle.FilterRejectDataDir,
			bundle.FilterRejectDatasetDir,
			bundle.FilterRejectExtension,
			bundle.FilterRejectFileSize:
			return fmt.Errorf("%w: bundle entry %q: %s", ErrBundleRejected, f.Name, decision)
		default:
			return fmt.Errorf("bundle entry %q: unhandled filter decision %v", f.Name, decision)
		}

		if f.FileInfo().IsDir() {
			if err := makeBundleDir(root, rel); err != nil {
				return sanitizeFSError(fmt.Sprintf("create directory for bundle entry %q", f.Name), err)
			}
			continue
		}
		if _, duplicate := seen[rel]; duplicate {
			return fmt.Errorf("%w: bundle entry %q has duplicate destination %q", ErrBundleRejected, f.Name, rel)
		}
		seen[rel] = struct{}{}

		// Trust-but-verify: reject up front when the declared size is already
		// over budget so we avoid any extraction work for obviously malicious
		// archives.
		if maxEntrySize > 0 && int64(f.UncompressedSize64) > maxEntrySize {
			return fmt.Errorf("%w: %q declared %d bytes", ErrBundleTooLarge, f.Name, f.UncompressedSize64)
		}

		written, err := extractFile(f, root, rel, maxEntrySize)
		if err != nil {
			return err
		}
		total += written
		if maxTotalSize > 0 && total > maxTotalSize {
			return fmt.Errorf("%w: extracted %d bytes exceeds %d", ErrBundleTooLarge, total, maxTotalSize)
		}
	}
	return nil
}

// Archive failures are input validation errors. Filesystem failures still need
// their original classification so operators can distinguish storage trouble.
func invalidArchiveError(err error) bool {
	var corrupt flate.CorruptInputError
	return errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrAlgorithm) ||
		errors.Is(err, zip.ErrChecksum) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &corrupt)
}

// makeBundleDir creates the directory name in root, and its parents. A file in
// the way is reported as what it is not, which os.Root calls "file exists".
func makeBundleDir(root *os.Root, name string) error {
	err := root.MkdirAll(name, 0755)
	if errors.Is(err, fs.ErrExist) {
		return &fs.PathError{Op: "mkdir", Path: name, Err: syscall.ENOTDIR}
	}
	return err
}

// extractFile streams f into the file dest in root, capped at maxEntrySize
// bytes. Returns the number of bytes written. If the entry produces more bytes
// than the cap, the copy is aborted and ErrBundleTooLarge is returned; the
// partially-written file is removed so caller cleanup logic isn't needed.
func extractFile(f *zip.File, root *os.Root, dest string, maxEntrySize int64) (int64, error) {
	entryLabel := fmt.Sprintf("write bundle entry %q", f.Name)
	if err := makeBundleDir(root, filepath.Dir(dest)); err != nil {
		return 0, sanitizeFSError(fmt.Sprintf("create directory for bundle entry %q", f.Name), err)
	}
	rc, err := f.Open()
	if err != nil {
		if invalidArchiveError(err) {
			return 0, fmt.Errorf("%w: bundle entry %q cannot be read; upload a valid ZIP bundle", ErrBundleRejected, f.Name)
		}
		return 0, sanitizeFSError(fmt.Sprintf("read bundle entry %q", f.Name), err)
	}
	defer rc.Close()
	out, err := root.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, safeFileMode(f.Mode()))
	if err != nil {
		return 0, sanitizeFSError(entryLabel, err)
	}

	var src io.Reader = rc
	if maxEntrySize > 0 {
		// Read one extra byte so we can detect an overflow.
		src = io.LimitReader(rc, maxEntrySize+1)
	}
	n, copyErr := io.Copy(out, src)
	closeErr := out.Close()
	if copyErr != nil {
		root.Remove(dest)
		if invalidArchiveError(copyErr) {
			return 0, fmt.Errorf("%w: bundle entry %q is damaged; upload a valid ZIP bundle", ErrBundleRejected, f.Name)
		}
		return 0, sanitizeFSError(entryLabel, copyErr)
	}
	if closeErr != nil {
		root.Remove(dest)
		return 0, sanitizeFSError(entryLabel, closeErr)
	}
	if maxEntrySize > 0 && n > maxEntrySize {
		root.Remove(dest)
		return 0, fmt.Errorf("%w: %q expanded past %d bytes", ErrBundleTooLarge, f.Name, maxEntrySize)
	}
	return n, nil
}

// ResolveMemoryLimitMB returns perAppMB if non-nil, otherwise defaultMB.
// Zero means no limit in both cases.
func ResolveMemoryLimitMB(perAppMB *int, defaultMB int) int {
	if perAppMB != nil {
		return *perAppMB
	}
	return defaultMB
}

// ResolveCPUQuotaPercent returns perAppPct if non-nil, otherwise defaultPct.
// Zero means no limit in both cases.
func ResolveCPUQuotaPercent(perAppPct *int, defaultPct int) int {
	if perAppPct != nil {
		return *perAppPct
	}
	return defaultPct
}

// Resource-limit bounds shared across the manifest, the CLI/API, and the UI so
// every surface agrees on the same contract. 0 means "explicit unlimited";
// positive values map to cgroup v2 memory.max / cpu.max per replica.
const (
	// MinMemoryLimitMB is the smallest enforceable per-app memory ceiling; below
	// this no R/Python runtime can start, so a value in 1..15 is rejected as a
	// likely typo. The API PATCH endpoint keeps its historical >=0 floor for
	// backward compatibility; this stricter floor applies to the manifest + UI.
	MinMemoryLimitMB = 16
	// MaxMemoryLimitMB caps the memory ceiling at 1 TiB as a sanity bound.
	MaxMemoryLimitMB = 1024 * 1024
	// MaxCPUQuotaPercent caps the CPU ceiling at 64 cores. The bound is
	// host-independent so a bundle validates identically everywhere; the host
	// enforces only the cores it physically has.
	MaxCPUQuotaPercent = 6400
)

// ValidateMemoryLimitMB enforces the manifest/UI memory contract: 0 (explicit
// unlimited) or MinMemoryLimitMB..MaxMemoryLimitMB.
func ValidateMemoryLimitMB(v int) error {
	if v != 0 && (v < MinMemoryLimitMB || v > MaxMemoryLimitMB) {
		return fmt.Errorf("memory_limit_mb must be 0 or between %d and %d, got %d", MinMemoryLimitMB, MaxMemoryLimitMB, v)
	}
	return nil
}

// ValidateCPUQuotaPercent enforces the shared CPU contract used by the manifest,
// the API PATCH endpoint, and the UI: 0 (inherit/unlimited) or 1..MaxCPUQuotaPercent.
func ValidateCPUQuotaPercent(v int) error {
	if v < 0 || v > MaxCPUQuotaPercent {
		return fmt.Errorf("cpu_quota_percent must be 0 or between 1 and %d, got %d", MaxCPUQuotaPercent, v)
	}
	return nil
}

// ResolveIdentityHeaders resolves an app's effective identity-forwarding
// flag: the global config false is a hard kill switch a manifest cannot
// override; otherwise the per-app column applies (nil = inherit = on).
func ResolveIdentityHeaders(col *bool, globalEnabled bool) bool {
	return globalEnabled && (col == nil || *col)
}

// ResolveMaxSessionsPerReplica returns perApp if non-zero, otherwise defaultVal.
// Unlike the memory/CPU helpers, perApp is a plain int because the DB column is
// NOT NULL DEFAULT 0 and 0 explicitly means "fall back to the runtime default".
func ResolveMaxSessionsPerReplica(perApp, defaultVal int) int {
	if perApp > 0 {
		return perApp
	}
	return defaultVal
}

// ResolveWorkerIsolation returns perApp if non-empty, otherwise def. An empty
// stored value means "inherit the fleet default".
func ResolveWorkerIsolation(perApp, def string) string {
	if perApp != "" {
		return perApp
	}
	if def == "" {
		return "multiplex"
	}
	return def
}

// ObserveWorkerStartupRSS shares the cold-start sampler with demand-spawned
// grouped workers. The returned function must be called exactly once.
func ObserveWorkerStartupRSS(sampler process.Sampler, manager *process.Manager, slug string, index int) func() int64 {
	if sampler == nil || manager == nil {
		return func() int64 { return 0 }
	}
	handle, ok := manager.HandleReplica(slug, index)
	if !ok {
		return func() int64 { return 0 }
	}
	return observeStartupRSSHandle(sampler, handle)
}
