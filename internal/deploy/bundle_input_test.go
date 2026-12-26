package deploy

import (
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/boundtoml"
)

// An app can change the version it runs from, and the server reads the
// manifest and the lockfiles there again when it starts that version.
func TestReadingAChangedBundleIsBounded(t *testing.T) {
	apps := t.TempDir()
	bundle, other := BundleDir(apps, "app", "v1"), BundleDir(apps, "other", "v1")
	for _, dir := range []string{bundle, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{ManifestFilename, "uv.lock", "renv.lock"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("[app]\nname = 'x'\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for file, read := range map[string]func() error{
		ManifestFilename: func() error { _, err := LoadManifest(bundle); return err },
		"uv.lock":        func() error { _, err := pythonOverlayDir(bundle, nil); return err },
		"renv.lock":      func() error { return hashLockfile(sha256.New(), bundle, "renv.lock") },
	} {
		path := filepath.Join(bundle, file)
		if err := read(); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for name, plant := range map[string]func() error{
			"fifo":               func() error { return syscall.Mkfifo(path, 0o644) },
			"device":             func() error { return os.Symlink("/dev/null", path) },
			"another app's file": func() error { return os.Symlink(filepath.Join(other, file), path) },
			"too large": func() error {
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					return err
				}
				return os.Truncate(path, lockfileMaxBytes+1)
			},
		} {
			t.Run(file+" "+name, func(t *testing.T) {
				if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
					t.Fatal(err)
				}
				if err := plant(); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- read() }()
				select {
				case err := <-done:
					if err == nil {
						t.Error("the file was read")
					}
				case <-time.After(20 * time.Second):
					t.Fatal("reading the file did not end")
				}
			})
		}
	}
}

// Decoding costs far more than the size of the manifest suggests when its keys
// are nested, in an upload as much as in a changed bundle.
func TestParseManifestRefusesDeeplyNestedKeys(t *testing.T) {
	doc := strings.Repeat("a.", 8<<10) + "a = 1\n"
	for name, parse := range map[string]func([]byte) (*Manifest, error){
		"bundle": ParseManifest, "source": ParseSourceManifest,
	} {
		if _, err := parse([]byte(doc)); !errors.Is(err, boundtoml.ErrTooComplex) {
			t.Errorf("%s: error = %v, want ErrTooComplex", name, err)
		}
	}
}
