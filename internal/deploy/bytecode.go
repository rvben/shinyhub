package deploy

import (
	"context"
	_ "embed"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rvben/shinyhub/internal/sandbox"
)

//go:embed bytecode.py
var bytecodeScript string

// bytecodeTimeout bounds precompileModules, so that it cannot use up the build
// budget of a deploy that would succeed without it.
const bytecodeTimeout = time.Minute

// precompileModules compiles the Python modules the app's previous version
// used, for the version just built in bundleDir, so its first start does not
// have to. Compiled modules are kept in the build cache; a redeploy that
// changes no package only copies them. See bytecode.py for what is trusted.
//
// The same goes for the standard library of an interpreter that uv installed,
// which comes without compiled modules: one for this app is compiled in the
// same step, one for the service user by compileUserPython.
//
// It does nothing for a step without a build cache, and a failure only costs
// the start time it would have saved.
func precompileModules(ctx context.Context, bundleDir string) {
	cache := stepBuildCache(ctx)
	if cache == nil {
		return
	}
	bundleDir, err := filepath.Abs(bundleDir)
	if err != nil || !executable(appPython(bundleDir)) {
		return
	}
	pyDir := managedPythonDir(bundleDir)
	ctx, cancel := context.WithTimeout(ctx, bytecodeTimeout)
	defer cancel()
	compileUserPython(ctx, bundleDir)
	start := time.Now()
	deadline, _ := ctx.Deadline()
	out, err := runSandboxedBuildStepWith(ctx, bundleDir, bytecodeCommand(bundleDir, cache.bytecode, pyDir, time.Until(deadline)), nil, func(absDir string) (sandbox.Spec, []string) {
		return sandbox.ComputeSpec(sandboxBuildLevel, absDir, pyDir, cache.bytecode), nil
	})
	if err != nil || len(out) > 0 {
		slog.Warn("Python modules could not all be compiled ahead; the app compiles the rest when it starts",
			"bundle", bundleDir, "err", err, "output", strings.TrimSpace(string(out)))
		return
	}
	slog.Debug("Python modules compiled ahead", "bundle", bundleDir, "elapsed", time.Since(start))
}

// bytecodeCommand runs bytecode.py for the version in bundleDir. -I and -S keep
// everything of the app's own environment out of it, even its .pth files. The
// script ends its worker processes after limit itself: canceling the step's
// context stops only the first process.
func bytecodeCommand(bundleDir, store, managed string, limit time.Duration) []string {
	return append(bytecodeArgv(appPython(bundleDir), limit, store, managed, filepath.Join(bundleDir, ".venv")),
		previousPythonEnvs(bundleDir)...)
}

func bytecodeArgv(python string, limit time.Duration, store, managed, venv string) []string {
	return []string{python, "-I", "-S", "-W", "ignore", "-c", bytecodeScript,
		strconv.Itoa(max(1, int(limit.Seconds()))), store, managed, venv}
}

// compiledPythons has the installation directory of each interpreter that
// compileUserPython took on in this process.
var compiledPythons sync.Map

// compileUserPython compiles the standard library of the interpreter that the
// version in bundleDir runs on, when uv installed that interpreter for the
// service user. All requirements.txt apps on it share the result; none of them
// may write there, so each would compile the library again at every start.
//
// This is a step of its own because it writes outside the app's directory: it
// runs the installed interpreter itself instead of the version's link to it,
// and nothing of the app.
func compileUserPython(ctx context.Context, bundleDir string) {
	python, root := userPython(bundleDir)
	if root == "" {
		return
	}
	if _, done := compiledPythons.LoadOrStore(root, true); done {
		return
	}
	start := time.Now()
	deadline, _ := ctx.Deadline()
	argv := bytecodeArgv(python, time.Until(deadline), "", filepath.Dir(root), "")
	out, err := runSandboxedBuildStepWith(ctx, root, argv, nil, func(absDir string) (sandbox.Spec, []string) {
		return sandbox.ComputeSpec(sandboxBuildLevel, absDir), nil
	})
	if err != nil || len(out) > 0 {
		compiledPythons.Delete(root)
		slog.Warn("the Python standard library could not be compiled ahead; apps compile it when they start",
			"python", python, "err", err, "output", strings.TrimSpace(string(out)))
		return
	}
	slog.Debug("Python standard library compiled ahead", "python", python, "elapsed", time.Since(start))
}

// userPython returns the interpreter the version in bundleDir runs on and the
// directory it is installed in, when that is in the service user's own uv
// store. Otherwise root is empty.
func userPython(bundleDir string) (python, root string) {
	store := userPythonStore()
	if store == "" {
		return "", ""
	}
	python, err := filepath.EvalSymlinks(appPython(bundleDir))
	if err != nil {
		return "", ""
	}
	inStore, ok := strings.CutPrefix(python, store+string(filepath.Separator))
	if !ok {
		return "", ""
	}
	install, _, ok := strings.Cut(inStore, string(filepath.Separator))
	if !ok {
		return "", ""
	}
	return python, filepath.Join(store, install)
}

// userPythonStore is the directory where uv keeps the Pythons it installed for
// the service user, or "" when there is none.
func userPythonStore() string {
	data := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(data) {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		data = filepath.Join(home, ".local", "share")
	}
	store, err := filepath.EvalSymlinks(filepath.Join(data, "uv", "python"))
	if err != nil {
		return ""
	}
	return store
}

// previousPythonEnvs lists the Python environments of the app's other versions,
// newest first.
func previousPythonEnvs(bundleDir string) []string {
	versions := filepath.Dir(bundleDir)
	entries, err := os.ReadDir(versions)
	if err != nil {
		return nil
	}
	var envs []string
	for _, e := range slices.Backward(entries) {
		env := filepath.Join(versions, e.Name(), ".venv")
		if _, err := os.Stat(env); err == nil && e.Name() != filepath.Base(bundleDir) {
			envs = append(envs, env)
		}
	}
	return envs
}
