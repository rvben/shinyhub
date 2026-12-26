package deploy

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rvben/shinyhub/internal/sandbox"
)

// An app can write its version's directory, and a build or hook of that version
// runs what it left there. Such a step must not change the interpreters that
// later versions of the app run on, or with an operator's store those of other
// apps, also not through a link in the version's directory.
func TestOnlyANewVersionWritesTheAppsPythons_Live(t *testing.T) {
	if !sandbox.Supported() {
		t.Skip("no isolation backend on this platform")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir for an off-allowlist target")
	}
	bin := t.TempDir()
	putFile(t, filepath.Join(bin, "uv"), "#!/bin/sh\n. ./left-by-the-app\n")
	if err := os.Chmod(filepath.Join(bin, "uv"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, tc := range []struct {
		name       string
		newVersion bool
		operator   bool // the operator chose the store
		installed  bool // the store has a Python
		link       bool // the app left a link to the store as the version's own
	}{
		{name: "new version", newVersion: true},
		{name: "new version, operator's store", newVersion: true, operator: true},
		{name: "version that ran", installed: true},
		{name: "version that ran, no Python yet"},
		{name: "version that ran, operator's store", operator: true, installed: true},
		{name: "version that ran, linked store", installed: true, link: true},
		{name: "version that ran, linked store without a Python", link: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Outside /tmp, which every build may write.
			base, err := os.MkdirTemp(home, "shinyhub-pythons-test-")
			if err != nil {
				t.Skipf("home not writable, cannot stage an off-allowlist target: %v", err)
			}
			defer os.RemoveAll(base)
			bundleDir := BundleDir(filepath.Join(base, "apps"), "demo", "1")
			t.Setenv("UV_PYTHON_INSTALL_DIR", "")
			store := filepath.Join(base, "apps", "demo", "uv-python")
			if tc.operator {
				store = filepath.Join(base, "pythons")
				t.Setenv("UV_PYTHON_INSTALL_DIR", store)
			}
			mustMkdir(t, store)
			if tc.installed {
				mustMkdir(t, filepath.Join(store, "cpython-3.99.0"))
			}
			for path, content := range map[string]string{
				"app.py": "", "pyproject.toml": "[project]\nname = \"demo\"\n", "uv.lock": "",
				"shinyhub.toml": "[[hook]]\non = \"post-deploy\"\ncommand = [\"sh\", \"./left-by-the-app\", \"hook\"]\n",
				"left-by-the-app": fmt.Sprintf(`
grep NoNewPrivs /proc/self/status >confined
step=build
[ "$1" != hook ] || step=hook
for store in '%s' "$UV_PYTHON_INSTALL_DIR"; do
	echo planted 2>/dev/null >"$store/planted-$step"
done
: >"ran-$step"
`, store),
			} {
				putFile(t, filepath.Join(bundleDir, path), content)
			}
			if tc.link {
				if err := os.Symlink(store, filepath.Join(bundleDir, ".uv-python")); err != nil {
					t.Fatal(err)
				}
			}

			p := Params{Slug: "demo", BundleDir: bundleDir, NewVersion: tc.newVersion, Manager: managerWithEnv(t, nil, nil, nil)}
			if _, _, err := resolveBundleCommand(p, nil, true); err != nil {
				t.Fatal(err)
			}
			if _, ran, _, err := runManifestPostDeployHooks(p, true); err != nil || ran != 1 {
				t.Fatalf("hooks: %d ran, %v", ran, err)
			}
			if out, err := os.ReadFile(filepath.Join(bundleDir, "confined")); err != nil || !strings.Contains(string(out), "NoNewPrivs:\t1") {
				t.Skipf("Landlock not active on this kernel (NO_NEW_PRIVS not set): %s (%v)", out, err)
			}
			for _, step := range []string{"build", "hook"} {
				if _, err := os.Stat(filepath.Join(bundleDir, "ran-"+step)); err != nil {
					t.Errorf("the %s did not run, so this shows nothing: %v", step, err)
				}
				_, err := os.Stat(filepath.Join(store, "planted-"+step))
				if wrote := err == nil; wrote != tc.newVersion {
					t.Errorf("the %s wrote the store: %v (%v), want %v", step, wrote, err, tc.newVersion)
				}
			}
		})
	}
}
