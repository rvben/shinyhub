package process_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rvben/shinyhub/internal/process"
)

func TestUVAvailable(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not in PATH — skipping integration test")
	}
	if err := process.CheckUV(); err != nil {
		t.Fatalf("uv check: %v", err)
	}
}

// EnsureProject must not invoke uv (and must not write a pyproject) on its no-op
// paths: a pyproject.toml already present, or no requirements.txt to convert.
// These run without uv installed.
func TestEnsureProject_NoOpPaths(t *testing.T) {
	t.Run("no requirements.txt", func(t *testing.T) {
		dir := t.TempDir()
		if err := process.EnsureProject(context.Background(), dir, nil, process.RunBuildStepOnHost); err != nil {
			t.Fatalf("EnsureProject: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "pyproject.toml")); !os.IsNotExist(err) {
			t.Error("must not synthesize a project when there is no requirements.txt")
		}
		if process.IsSynthesizedProject(dir) {
			t.Error("must not mark a project that was not synthesized")
		}
	})

	t.Run("existing pyproject is left alone", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte("shiny\n"), 0o644)
		const authored = "[project]\nname = \"mine\"\n"
		if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(authored), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := process.EnsureProject(context.Background(), dir, nil, process.RunBuildStepOnHost); err != nil {
			t.Fatalf("EnsureProject: %v", err)
		}
		got, _ := os.ReadFile(filepath.Join(dir, "pyproject.toml"))
		if string(got) != authored {
			t.Errorf("author pyproject must be untouched, got %q", got)
		}
		if process.IsSynthesizedProject(dir) {
			t.Error("an author-provided project must not be marked synthesized")
		}
	})
}

// Adding requirements builds packages of the bundle inside the bundle, so the
// marker must replace a link one of them left at its name.
func TestEnsureProject_MarkerReplacesALinkLeftInTheBundle(t *testing.T) {
	root := t.TempDir()
	dir, other := filepath.Join(root, "bundle"), filepath.Join(root, "other.py")
	writeBundleFile(t, dir, "requirements.txt", "example\n")
	writeBundleFile(t, root, "other.py", "original\n")
	tools := t.TempDir()
	writeBundleFile(t, tools, "uv", "#!/bin/sh\ncase \"$1\" in\ninit) echo '[project]' > pyproject.toml ;;\nadd) ln -s '"+other+"' "+process.SynthesizedProjectMarker+" ;;\nesac\n")
	if err := os.Chmod(filepath.Join(tools, "uv"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := process.EnsureProject(context.Background(), dir, nil, process.RunBuildStepOnHost); err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}
	if got, err := os.ReadFile(other); err != nil || string(got) != "original\n" {
		t.Errorf("a file outside the bundle = %q, %v; want it untouched", got, err)
	}
	info, err := os.Lstat(filepath.Join(dir, process.SynthesizedProjectMarker))
	if err != nil || !info.Mode().IsRegular() {
		t.Errorf("marker = %v, %v; want a regular file", info, err)
	}
}

// IsSynthesizedProject reflects the marker EnsureProject would write.
func TestIsSynthesizedProject(t *testing.T) {
	dir := t.TempDir()
	if process.IsSynthesizedProject(dir) {
		t.Error("empty dir must not report a synthesized project")
	}
	_ = os.WriteFile(filepath.Join(dir, process.SynthesizedProjectMarker), []byte("1\n"), 0o644)
	if !process.IsSynthesizedProject(dir) {
		t.Error("a dir with the marker must report a synthesized project")
	}
}

// Sync reports a build-timeout when the context is already expired, regardless
// of whether uv is installed (it keys off ctx.Err(), not the failure text).
func TestSync_BuildTimeout(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte("[project]\nname=\"x\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(2 * time.Millisecond)
	err := process.Sync(ctx, dir)
	if err == nil || !strings.Contains(err.Error(), "build exceeded the build timeout") {
		t.Fatalf("want build-timeout error, got %v", err)
	}
}
