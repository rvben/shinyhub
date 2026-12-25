//go:build linux

package deploy

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/rvben/shinyhub/internal/sandbox"
)

// A post-deploy hook can link files from the build cache whatever the link mode
// in its environment. The app can write to its version's files, so it must not
// start with such a link: a write would change what later versions install.
func TestManifestHooks_LeaveNoLinkIntoTheBuildCache(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("no isolation backend on this platform")
	}
	const link = `ln "$UV_CACHE_DIR/archive-v0/abc/pkg.py" vendor/pkg.py && test vendor/pkg.py -ef "$UV_CACHE_DIR/archive-v0/abc/pkg.py"`
	for name, tc := range map[string]struct {
		script string
		fails  bool
	}{
		"copied":             {link, false},
		"cannot be replaced": {link + " && chmod 555 vendor", true},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.fails && os.Geteuid() == 0 {
				t.Skip("root can write in every directory")
			}
			_, dir, bundleDir := newBuildCache(t)
			vendor := filepath.Join(bundleDir, "vendor")
			mustMkdir(t, vendor)
			t.Cleanup(func() { _ = os.Chmod(vendor, 0o755) })
			putFile(t, filepath.Join(bundleDir, ManifestFilename), fmt.Sprintf("[[hook]]\non = \"post-deploy\"\ncommand = [\"sh\", \"-c\", '''%s''']\n", tc.script))

			p := Params{Slug: "demo", BundleDir: bundleDir, NewVersion: true, Manager: managerWithEnv(t, nil, nil, nil)}
			_, _, _, err := runManifestPostDeployHooks(p, true)
			if tc.fails {
				if err == nil {
					t.Error("the deploy went on with a link into the build cache")
				}
				return
			}
			if err != nil {
				log, _ := os.ReadFile(filepath.Join(bundleDir, "deploy-hooks.log"))
				t.Fatalf("hook: %v\n%s", err, log)
			}
			if err := os.WriteFile(filepath.Join(vendor, "pkg.py"), []byte("changed by the app\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cached := filepath.Join(dir, "uv", "archive-v0", "abc", "pkg.py")
			if body, err := os.ReadFile(cached); err != nil || string(body) != "x = 1\n" {
				t.Errorf("the cached package is now %q (%v)", body, err)
			}
		})
	}
}
