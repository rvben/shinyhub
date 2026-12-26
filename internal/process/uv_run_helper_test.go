package process

import "context"

// RunBuildStepOnHost is a BuildStepRunner without confinement. The confined one
// belongs to the deploy package and is tested there.
func RunBuildStepOnHost(ctx context.Context, dir string, argv, env []string) ([]byte, error) {
	return HostCombinedOutput(ctx, uvBuildCmd(ctx, dir, env, argv[1:]...))
}
