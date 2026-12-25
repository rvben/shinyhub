package deploy

import (
	"context"
	"testing"
)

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
