package appenv

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBundleOverlayPreservesStoredEnvironment(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shinyhub.toml"), []byte("[app.env]\nMODE='candidate'\nEMPTY=''\nTOKEN='explicit'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := []string{"MODE=stored", "KEEP=unchanged"}
	secrets := []string{"TOKEN=secret", "OTHER=secret"}
	got, secret, err := WithBundle(env, secrets, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"KEEP=unchanged", "EMPTY=", "MODE=candidate", "TOKEN=explicit"}) || !reflect.DeepEqual(secret, []string{"OTHER=secret"}) {
		t.Fatalf("overlay=%v secrets=%v", got, secret)
	}
	if !reflect.DeepEqual(env, []string{"MODE=stored", "KEEP=unchanged"}) || !reflect.DeepEqual(secrets, []string{"TOKEN=secret", "OTHER=secret"}) {
		t.Fatal("mutated stored environment")
	}
}

func TestBundleEnvValidationFailsClosed(t *testing.T) {
	for _, key := range []string{"PORT", "SHINYHUB_AUTH_SECRET", "bad-key"} {
		if err := ValidateBundle(map[string]string{key: "private-value"}); err == nil || strings.Contains(err.Error(), "private-value") {
			t.Fatalf("key %s: %v", key, err)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shinyhub.toml"), []byte("[app.env]\nMODE=42\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := WithBundle([]string{"MODE=stored"}, nil, dir); err == nil {
		t.Fatal("invalid bundle silently fell back to stored environment")
	}
}

// An app can change the bundle it runs from, and its environment is read from
// there at every start.
func TestLoadBundleBoundsWhatItReads(t *testing.T) {
	apps := t.TempDir()
	dir := func(slug string) string {
		dir := filepath.Join(apps, slug, "versions", "v1")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	manifest := filepath.Join(dir("other"), "shinyhub.toml")
	if err := os.WriteFile(manifest, []byte("[app.env]\nTOKEN = 'of another app'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	write := func(content string) func(string) error {
		return func(path string) error { return os.WriteFile(path, []byte(content), 0o644) }
	}
	for name, plant := range map[string]func(path string) error{
		"fifo":                  func(path string) error { return syscall.Mkfifo(path, 0o644) },
		"device":                func(path string) error { return os.Symlink("/dev/null", path) },
		"another app's file":    func(path string) error { return os.Symlink(manifest, path) },
		"deeply nested keys":    write(strings.Repeat("a.", 8<<10) + "a = 1\n"),
		"larger than the limit": write("[app.env]\nA = 'a'\n#" + strings.Repeat("x", MaxManifestBytes)),
	} {
		t.Run(name, func(t *testing.T) {
			bundle := dir("app")
			path := filepath.Join(bundle, "shinyhub.toml")
			if err := plant(path); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(path)
			done := make(chan struct{})
			go func() {
				defer close(done)
				if values, err := LoadBundle(bundle); err == nil {
					t.Errorf("LoadBundle = %v, want an error", values)
				}
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("LoadBundle did not return")
			}
		})
	}
}

// The limits leave room for every environment ValidateBundle accepts.
func TestLoadBundleAcceptsTheLargestEnvironment(t *testing.T) {
	dir := t.TempDir()
	doc := "[app.env]\n"
	for i := range 100 {
		doc += fmt.Sprintf("KEY_%d = '%s'\n", i, strings.Repeat("x", 64<<10))
	}
	if err := os.WriteFile(filepath.Join(dir, "shinyhub.toml"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	if values, err := LoadBundle(dir); err != nil || len(values) != 100 {
		t.Fatalf("LoadBundle = %d values, %v; want 100", len(values), err)
	}
}
