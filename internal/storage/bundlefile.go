package storage

import (
	"os"
	"path/filepath"

	"github.com/rvben/shinyhub/internal/fsx"
)

// OpenBundleFile opens the regular file called name in the bundle at
// bundleDir for reading.
//
// An app can change the version it runs from, so what the server reads there
// after the app has run is the app's choice. In the server's layout
// (<appsDir>/<slug>/versions/<version>) a link that leaves the bundle is an
// error: an upload cannot contain one, and following it would hand the app a
// file that it may not be able to read itself. A bundle anywhere else is the
// project directory of the user who runs the command, whose links are theirs.
func OpenBundleFile(bundleDir, name string) (*os.File, error) {
	if filepath.Base(filepath.Dir(bundleDir)) != "versions" {
		return fsx.OpenRegular(filepath.Join(bundleDir, name))
	}
	bundle, err := os.OpenRoot(bundleDir)
	if err != nil {
		return nil, err
	}
	defer bundle.Close()
	return fsx.OpenRegularIn(bundle, name)
}

// ReadBundleFile reads the file OpenBundleFile opens, which may hold at most
// limit bytes.
func ReadBundleFile(bundleDir, name string, limit int64) ([]byte, error) {
	f, err := OpenBundleFile(bundleDir, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return fsx.ReadLimited(f, limit)
}
