package deploy

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// The conversion resolves an app's requirements against the current index, also
// when the build cache holds earlier answers, and asks it only once.
func TestSandboxedEnsureProject_RefreshesTheRequirements(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "requirements.txt", "shiny\n")
	var adds []string
	prev := buildStepRunner
	buildStepRunner = func(_ context.Context, _ string, argv, _ []string) ([]byte, error) {
		if argv[1] == "add" {
			adds = append(adds, strings.Join(argv, " "))
		}
		return nil, nil
	}
	t.Cleanup(func() { buildStepRunner = prev })

	if err := ensureProjectFn(withBuildCache(context.Background(), &buildCache{}), dir, nil); err != nil {
		t.Fatalf("ensureProjectFn: %v", err)
	}
	want := []string{
		"uv add --no-sync --requirements requirements.txt --refresh",
		"uv add --no-sync pydantic",
	}
	if !slices.Equal(adds, want) {
		t.Errorf("adds = %q, want %q", adds, want)
	}
}

// Without a build sandbox uv installs from the cache that all apps share, so the
// copy setting must hold there too, and against an app variable.
func TestRunSandboxedBuildStep_NeverHardlinksPackages(t *testing.T) {
	out, err := runSandboxedBuildStep(context.Background(), t.TempDir(),
		[]string{"sh", "-c", `printf %s "$UV_LINK_MODE"`}, []string{"UV_LINK_MODE=hardlink"})
	if err != nil {
		t.Fatalf("build step: %v\n%s", err, out)
	}
	if string(out) != "copy" {
		t.Errorf("UV_LINK_MODE = %q, want \"copy\"", out)
	}
}
