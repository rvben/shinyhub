package deploy

import (
	"path/filepath"

	"github.com/rvben/shinyhub/internal/storage"
)

// BundleDir is the canonical extracted-bundle directory for an app version:
// <appsDir>/<slug>/versions/<version>. The single source of truth for this path,
// used at deploy time and by the legacy bundle_dir backfill.
func BundleDir(appsDir, slug, version string) string {
	return filepath.Join(appsDir, slug, "versions", version)
}

// versionPythonDirName is the managed-Python store in a version's directory.
const versionPythonDirName = ".uv-python"

// pythonInstallDir is the managed-Python store (uv's UV_PYTHON_INSTALL_DIR) that
// the builds and hooks of new versions fill (see stepPythonStore for the others).
// In the canonical server layout it is <appsDir>/<slug>/uv-python: a sibling of versions/ and
// bundles/, so one interpreter download serves every version of the app,
// survives PruneOldVersions, is reclaimed by OnAppDelete with the rest of the
// slug dir, and - deliberately per-app, not shared - never becomes writable to
// another app's build, whose deployer-controlled build backend could otherwise
// backdoor an interpreter this app executes. A bundle outside that layout
// (`shinyhub run` on an arbitrary project dir) gets a self-contained
// .uv-python inside the bundle, next to .venv and .uv-cache.
func pythonInstallDir(bundleDir string) string {
	if parent := filepath.Dir(bundleDir); filepath.Base(parent) == "versions" {
		return filepath.Join(filepath.Dir(parent), "uv-python")
	}
	return filepath.Join(bundleDir, versionPythonDirName)
}

// buildCacheDir is the app's build cache for builds and hooks running against
// bundleDir: <appsDir>/<slug>/build-cache, next to uv-python, so it outlives
// the version it was filled by and goes with the slug dir on delete. A bundle
// outside the server layout has none (""), and its builds keep their caches in
// the bundle.
func buildCacheDir(bundleDir string) string {
	if parent := filepath.Dir(bundleDir); filepath.Base(parent) == "versions" {
		return filepath.Join(filepath.Dir(parent), storage.BuildCacheDirName)
	}
	return ""
}

// appBuildCacheDir is buildCacheDir for an app that is known by its slug.
func appBuildCacheDir(appsDir, slug string) string {
	return filepath.Join(appsDir, slug, storage.BuildCacheDirName)
}
