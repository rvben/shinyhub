package deploy

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// pythonStore is where the uv of a build step or hook keeps managed Pythons
// (UV_PYTHON_INSTALL_DIR).
type pythonStore struct {
	dir string
	// granted says that the step may write dir although it is outside the
	// version's directory. The step can write any store inside that directory. It
	// gets no grant for one, because the app can replace it by a link and a grant
	// would follow that.
	granted bool
}

// stepPythonStore is the store for a step that runs with ctx in the version in
// absDir.
//
// Steps of a new version install into the store that later versions of the app
// use too. A version that has run holds files the app could write, and its steps
// execute them. So they can only read that store, and what they install goes to a
// store in the version's directory. uv looks in one store at a time: they use the
// version's own when it has Pythons or the shared one has none.
func stepPythonStore(ctx context.Context, absDir string) pythonStore {
	if store, ok := ctx.Value(pythonStoreKey{}).(pythonStore); ok {
		return store
	}
	shared, own := managedPythonDir(absDir), filepath.Join(absDir, versionPythonDirName)
	if shared != own {
		if preparesNewVersion(ctx) {
			return pythonStore{dir: shared, granted: true}
		}
		if hasPythons(shared) && !hasPythons(own) {
			return pythonStore{dir: shared}
		}
	}
	return pythonStore{dir: own}
}

// hasPythons reports whether uv installed anything in store. uv's own files
// there have names that start with a dot. store can be an app's work: it may be
// a pipe, or a directory with any number of files.
func hasPythons(store string) bool {
	dir, err := os.OpenFile(store, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return false
	}
	defer dir.Close()
	for {
		names, err := dir.Readdirnames(128)
		if slices.ContainsFunc(names, func(name string) bool { return !strings.HasPrefix(name, ".") }) {
			return true
		}
		if err != nil {
			return false
		}
	}
}

type pythonStoreKey struct{}

func withPythonStore(ctx context.Context, store pythonStore) context.Context {
	return context.WithValue(ctx, pythonStoreKey{}, store)
}

// runWithPythonStores runs with run a uv step that may have to install a Python.
// It first looks for one in the stores that the step can only read: preferred,
// unless that is empty, and for a version that has run the one new versions fill.
// If none has a Python for the app, uv installs one where the step can write.
func runWithPythonStores(ctx context.Context, dir string, argv, env []string,
	run func(ctx context.Context, dir string, argv, env []string) ([]byte, error), preferred string,
) ([]byte, error) {
	if !buildSandboxApplies() {
		return run(ctx, dir, argv, env)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	var readOnly []string
	if preferred != "" {
		readOnly = append(readOnly, preferred)
	}
	last := ctx
	if !preparesNewVersion(ctx) {
		own := filepath.Join(absDir, versionPythonDirName)
		if shared := managedPythonDir(absDir); shared != own && hasPythons(shared) {
			readOnly = append(readOnly, shared)
		}
		last = withPythonStore(ctx, pythonStore{dir: own})
	}
	for _, store := range readOnly {
		out, err := run(withPythonStore(ctx, pythonStore{dir: store}), dir, append(slices.Clone(argv), "--no-python-downloads"), env)
		if err == nil || ctx.Err() != nil {
			return out, err
		}
	}
	return run(last, dir, argv, env)
}
