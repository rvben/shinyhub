package deploy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rvben/shinyhub/internal/fsx"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/pythontrace"
	"github.com/rvben/shinyhub/internal/sandbox"
)

// The overlay lives alongside the app's interpreter, so it is retained with
// the deployment and excluded from bundles with the rest of the venv.
func pythonOverlayDir(bundleDir string, packages []string) (string, error) {
	hash := sha256.New()
	_, _ = io.WriteString(hash, strings.Join(packages, "\x00")+"\x00")
	if err := hashLockfile(hash, bundleDir, "uv.lock"); err != nil {
		return "", err
	}
	return filepath.Abs(filepath.Join(bundleDir, ".venv", fmt.Sprintf(".shinyhub-otel-%x", hash.Sum(nil))))
}

func appPython(bundleDir string) string {
	return filepath.Join(bundleDir, ".venv", "bin", "python")
}

func hasPreparedPython(bundleDir string) bool {
	return useProjectMode(bundleDir, true) && executable(appPython(bundleDir))
}

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func preparedInstrumenter(bundleDir string, packages []string) []string {
	dir, err := pythonOverlayDir(bundleDir, packages)
	if err != nil {
		return nil
	}
	python := filepath.Join(dir, "bin", "python")
	if _, err := os.Stat(filepath.Join(dir, "ready")); err != nil || !executable(python) {
		return nil
	}
	// uv sets PATH for the base project. Subprocesses of the instrumented
	// workload should see the overlay's Python and tools first.
	return []string{"/bin/sh", "-c", `PATH="${1%/*}:$PATH" VIRTUAL_ENV="${1%/bin/*}" exec "$@"`, "sh", python, "-c", overlayEntrypoint, python}
}

type pythonInstrumentation struct {
	packages     []string
	prepared     bool
	instrumenter []string
}

func resolvePythonInstrumentation(bundleDir string, packages []string, hostDeps bool) pythonInstrumentation {
	if len(packages) > 0 && hostDeps && hasPreparedPython(bundleDir) {
		return pythonInstrumentation{prepared: true, instrumenter: preparedInstrumenter(bundleDir, packages)}
	}
	return pythonInstrumentation{packages: packages}
}

func (p pythonInstrumentation) modulePrefix(bundleDir string, hostDeps bool) ([]string, bool) {
	prefix := pythonEnvironmentPrefix(bundleDir, p.packages, hostDeps)
	if p.prepared {
		if len(p.instrumenter) == 0 {
			slog.Warn("Python app instrumentation environment unavailable; running without auto-instrumentation", "bundle", bundleDir)
			return prefix, false
		}
		prefix = append(append(prefix, "--offline", "--"), p.instrumenter...)
		return append(prefix, "-c", pythontrace.Bootstrap, "app-module"), true
	}
	if len(p.packages) > 0 {
		return append(prefix, pythontrace.ModulePrefix()...), true
	}
	return prefix, false
}

// uv resolves against distributions installed in its target environment.
// Adding the app's site-packages to Python's sys.path only affects imports.
// Seed metadata so uv can reuse the app's existing versions, including local
// and editable sources, without fetching copies or changing the app's venv.
const seedOverlayMetadata = `
import importlib.metadata
from pathlib import Path
import shutil
import site
import sys

prefix = Path(sys.prefix)
app_prefix = sys.argv[1]
overlay_site = Path(site.getsitepackages()[0])
seeded = set()
for app_site in site.getsitepackages([app_prefix]):
    for metadata in Path(app_site).glob('*.dist-info/METADATA'):
        name = metadata.parent.name
        if name in seeded:
            continue
        target = overlay_site / name
        target.mkdir()
        shutil.copyfile(metadata, target / 'METADATA')
        seeded.add(name)
requirements = {d.metadata['Name'] + '==' + d.version for d in importlib.metadata.distributions(path=[str(overlay_site)])}
(prefix / 'constraints.txt').write_text('\n'.join(sorted(requirements)) + '\n', encoding='utf-8')
(prefix / 'seeded.txt').write_text('\n'.join(sorted(seeded)) + '\n', encoding='utf-8')
`

// Process the app's .pth files too so editable app dependencies and workspace
// packages remain importable. Both virtual environments use the app's Python.
const overlaySitePackages = `
from pathlib import Path
import site
import sys

prefix = Path(sys.prefix)
site_dir = Path(site.getsitepackages()[0])
seeded = prefix / 'seeded.txt'
for name in seeded.read_text(encoding='utf-8').splitlines():
    if not name:
        continue
    dist = site_dir / name
    if list(dist.iterdir()) != [dist / 'METADATA']:
        raise RuntimeError('overlay replaced an app distribution: ' + name)
    (dist / 'METADATA').unlink()
    dist.rmdir()
seeded.unlink()
(prefix / 'constraints.txt').unlink()
line = 'import site; list(map(site.addsitedir, site.getsitepackages([' + repr(sys.argv[1]) + '])))\n'
(site_dir / '_shinyhub_app.pth').write_text(line, encoding='utf-8')
`

// The OTel launcher may have been supplied by the app. Invoke its registered
// entry point with the overlay interpreter either way.
const loadOverlayEntrypoint = `
from importlib.metadata import distributions
import sys

sys.argv[0] = 'opentelemetry-instrument'
instrument = next(
    ep for dist in distributions() for ep in dist.entry_points
    if ep.group == 'console_scripts' and ep.name == sys.argv[0]
).load()
`

const overlayEntrypoint = loadOverlayEntrypoint + "instrument()\n"

func preparePythonOverlay(ctx context.Context, bundleDir string, packages, appEnv []string) error {
	return buildPythonOverlay(ctx, bundleDir, packages, appEnv, func(commit func() error) error { return commit() })
}

// PrepareExistingPythonInstrumentation uses a staging directory distinct from
// the live venv. The caller fences promotion against deployment changes without
// holding the app's lifecycle lock during package resolution.
func PrepareExistingPythonInstrumentation(ctx context.Context, p Params, publish func(func() error) error) error {
	manifest, err := LoadManifest(p.BundleDir)
	if err != nil {
		return err
	}
	packages := instrumentOverlay(resolveAutoInstrument(p, manifest), p.Manager.AutoInstrumentExtraPackages())
	release, err := activeBuildGate.Load().acquire(ctx, buildProgressInterval, nil)
	if err != nil {
		return err
	}
	defer release()
	env, err := p.Manager.ResolveBundleAppEnv(p.Slug, p.BundleDir)
	if err != nil {
		return err
	}
	return buildPythonOverlay(ctx, p.BundleDir, packages, env, publish)
}

// NativePythonInstrumentationState describes preparation for future launches.
// A ready overlay does not establish that an already-running process uses it.
func NativePythonInstrumentationState(bundleDir string, auto bool, extra []string) (string, error) {
	if !hasPreparedPython(bundleDir) {
		return "", nil
	}
	manifest, err := LoadManifest(bundleDir)
	if err != nil {
		return "", err
	}
	if manifest != nil && manifest.Tracing.Auto != nil {
		auto = *manifest.Tracing.Auto
	}
	packages := instrumentOverlay(auto, extra)
	if len(packages) == 0 {
		return "", nil
	}
	if preparedInstrumenter(bundleDir, packages) != nil {
		return "ready", nil
	}
	return "not_prepared", nil
}

func buildPythonOverlay(ctx context.Context, bundleDir string, packages, appEnv []string, publish func(func() error) error) error {
	if len(packages) == 0 || !hasPreparedPython(bundleDir) || preparedInstrumenter(bundleDir, packages) != nil {
		return nil
	}
	dir, err := pythonOverlayDir(bundleDir, packages)
	if err != nil {
		return err
	}
	build, err := process.ReadRequirementsBuild(bundleDir, appEnv)
	if err != nil {
		return err
	}
	appPrefix := filepath.Dir(dir)
	// Code of the app can replace anything below the bundle at any time.
	// Entries are made, published and removed through the open directories.
	venv, err := openVenv(bundleDir)
	if err != nil {
		return err
	}
	defer venv.Close()
	appInfo, err := venv.Stat(".")
	if err != nil {
		return err
	}
	run := buildStepRunner
	isolated := process.HostUserIsolationEnabled()
	staging, err := openOverlayStaging(bundleDir, venv, isolated)
	if err != nil {
		return err
	}
	defer staging.Close()
	buildName := ".shinyhub-otel-build-" + rand.Text()
	buildDir := filepath.Join(staging.path, buildName)
	if isolated {
		// The broker runs as the app user and only writes to that app's
		// trees. Create the temporary directory under its identity with
		// private group access for the controller that publishes it.
		if out, err := run(ctx, bundleDir, []string{"mkdir", "-m", "0770", buildDir}, build.Env); err != nil {
			return fmt.Errorf("create isolated instrumentation staging: %w\n%s", err, build.Output(out))
		}
	} else if err := staging.dir.Mkdir(buildName, 0o700); err != nil {
		return err
	}
	defer fsx.RemoveAllIn(staging.dir, buildName)
	buildRoot, err := fsx.OpenDirIn(staging.dir, buildName)
	if err != nil {
		return err
	}
	defer buildRoot.Close()
	stage, stageName := buildDir, buildName
	if !isolated {
		// The overlay only needs to write to staging, and its uv steps to the
		// app's build cache if they may use it. Resolve uv configuration from the
		// original working directory with the base environment read-only.
		cache := stepBuildCache(ctx)
		run = func(ctx context.Context, dir string, argv, env []string) ([]byte, error) {
			uvCache, writable := filepath.Join(buildDir, "cache"), []string{buildDir}
			if cache != nil && argv[0] == "uv" {
				uvCache = cache.uv
				writable = append(writable, cache.uv)
			}
			env = append(append([]string(nil), env...),
				"UV_CACHE_DIR="+uvCache,
				"XDG_CACHE_HOME="+filepath.Join(buildDir, "cache"),
				"CARGO_HOME="+filepath.Join(buildDir, "cargo"))
			return runSandboxedBuildStepWith(ctx, dir, argv, env, func(string) (sandbox.Spec, []string) {
				return sandbox.ComputeSpec(sandboxBuildLevel, writable...), nil
			})
		}
		// Publish only the venv, not the caches in the staging tree.
		stage, stageName = filepath.Join(stage, "environment"), filepath.Join(buildName, "environment")
		if err := buildRoot.Mkdir("environment", 0o700); err != nil {
			return err
		}
	}
	base, err := filepath.Abs(appPython(bundleDir))
	if err != nil {
		return err
	}
	python := filepath.Join(stage, "bin", "python")
	constraints := filepath.Join(stage, "constraints.txt")
	install := []string{"uv", "pip", "install", "--no-python-downloads", "--python", python, "--link-mode", "copy", "--constraints", constraints}
	install = append(append(install, build.Flags...), packages...)
	for _, argv := range [][]string{
		{"uv", "venv", "--allow-existing", "--relocatable", "--no-python-downloads", "--python", base, stage},
		{python, "-c", seedOverlayMetadata, appPrefix},
		install,
		{python, "-c", overlaySitePackages, appPrefix},
		{python, "-c", loadOverlayEntrypoint},
	} {
		out, err := run(ctx, bundleDir, argv, build.Env)
		if err != nil {
			return fmt.Errorf("%w\n%s", err, build.Output(out))
		}
	}
	if err := markOverlayReady(buildRoot, isolated); err != nil {
		return err
	}
	return publish(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, err := os.Lstat(appPrefix)
		if err != nil {
			return err
		}
		if !os.SameFile(appInfo, current) {
			return fmt.Errorf("app Python environment was replaced during instrumentation preparation")
		}
		if err := staging.publish(stageName, filepath.Base(dir)); err != nil && preparedInstrumenter(bundleDir, packages) == nil {
			return err
		}
		return nil
	})
}

// overlayStaging is where instrumentation environments are built.
type overlayStaging struct {
	dir  *os.Root
	path string // of dir
	// publish moves the entry called name in dir into the bundle's virtual
	// environment.
	publish func(name, newName string) error
	app     *os.Root // the app's directory when dir is outside the bundle
}

func (s *overlayStaging) Close() {
	_ = s.dir.Close()
	if s.app != nil {
		_ = s.app.Close()
	}
}

// openOverlayStaging picks the staging directory. The build steps write to it
// by path and their sandbox is given that path, so a running app must not be
// able to put something else there. In the server layout it is therefore a
// sibling of versions/, which no process of the app can write.
//
// Two cases stage inside venv. With host-user isolation the steps run as the
// app's own user, who can write no other app's directories. A bundle outside
// the server layout is somebody's own project.
func openOverlayStaging(bundleDir string, venv *os.Root, isolated bool) (*overlayStaging, error) {
	abs, err := filepath.Abs(bundleDir)
	if err != nil {
		return nil, err
	}
	versions := filepath.Dir(abs)
	if isolated || filepath.Base(versions) != "versions" {
		dir, err := venv.OpenRoot(".")
		if err != nil {
			return nil, err
		}
		return &overlayStaging{dir: dir, path: filepath.Join(abs, ".venv"), publish: dir.Rename}, nil
	}
	const name = "instrumentation"
	app, err := fsx.OpenDir(filepath.Dir(versions))
	if err != nil {
		return nil, err
	}
	dir, err := fsx.EnsureDirIn(app, name, 0o700)
	if err != nil {
		_ = app.Close()
		return nil, err
	}
	removeAbandonedStaging(dir)
	venvName := filepath.Join("versions", filepath.Base(abs), ".venv")
	return &overlayStaging{
		dir: dir, path: filepath.Join(filepath.Dir(versions), name), app: app,
		// A link in venvName can only lead to another directory of this app,
		// because the move does not leave the directory it starts from.
		publish: func(from, to string) error {
			return app.Rename(filepath.Join(name, from), filepath.Join(venvName, to))
		},
	}, nil
}

// abandonedStagingAge is far beyond what building an environment can take.
const abandonedStagingAge = 24 * time.Hour

// removeAbandonedStaging removes what a server that was killed during a build
// left behind. Builds of other versions of the app can be under way.
func removeAbandonedStaging(dir *os.Root) {
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		slog.Warn("list instrumentation staging", "dir", dir.Name(), "err", err)
		return
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < abandonedStagingAge {
			continue
		}
		if err := fsx.RemoveAllIn(dir, e.Name()); err != nil {
			slog.Warn("remove abandoned instrumentation staging", "dir", dir.Name(), "name", e.Name(), "err", err)
		}
	}
}

// openVenv opens the bundle's virtual environment, which must be a directory
// inside the bundle and not a symlink to one.
func openVenv(bundleDir string) (*os.Root, error) {
	bundle, err := fsx.OpenDir(bundleDir)
	if err != nil {
		return nil, err
	}
	defer bundle.Close()
	return fsx.OpenDirIn(bundle, ".venv")
}

// markOverlayReady records that the environment staged in buildRoot is
// complete. Build steps have written there, so the marker replaces whatever
// has its name.
func markOverlayReady(buildRoot *os.Root, isolated bool) error {
	if isolated {
		return fsx.WriteFile(buildRoot, "ready", nil, 0o644)
	}
	stage, err := fsx.OpenDirIn(buildRoot, "environment")
	if err != nil {
		return err
	}
	defer stage.Close()
	return fsx.WriteFile(stage, "ready", nil, 0o644)
}

// InstrumentPythonCommand resolves schedule instrumentation before the job
// starts. Job exit codes belong to the job and never trigger a fallback.
func InstrumentPythonCommand(bundleDir string, argv []string, auto bool, extra []string, hostDeps bool) ([]string, bool, error) {
	manifest, err := LoadManifest(bundleDir)
	if err != nil {
		return nil, false, err
	}
	if manifest != nil && manifest.Tracing.Auto != nil {
		auto = *manifest.Tracing.Auto
	}
	packages := instrumentOverlay(auto, extra)
	if len(packages) == 0 {
		return argv, false, nil
	}
	plan := resolvePythonInstrumentation(bundleDir, packages, hostDeps)
	if !plan.prepared {
		command, instrumented := pythontrace.Wrap(argv, plan.packages, pythonEnvironmentPrefix(bundleDir, plan.packages, hostDeps))
		return command, instrumented, nil
	}
	projectPrefix := pythonEnvironmentPrefix(bundleDir, nil, hostDeps)
	if command, instrumented, eligible := pythontrace.WrapPrepared(argv, projectPrefix, plan.instrumenter); eligible {
		if !instrumented {
			slog.Warn("Python job instrumentation environment unavailable; running without auto-instrumentation", "bundle", bundleDir)
		}
		return command, instrumented, nil
	}
	// A command that selects its own uv environment keeps its exact argv.
	// Installing the overlay there would add a new dependency on the index.
	if _, instrumented := pythontrace.Wrap(argv, packages, projectPrefix); instrumented {
		slog.Warn("Python job has custom uv options; running without auto-instrumentation", "bundle", bundleDir)
	}
	return argv, false, nil
}
