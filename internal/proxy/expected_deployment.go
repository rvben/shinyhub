package proxy

import (
	"context"
	"net/http"
)

type expectedDeploymentKey struct{}
type expectedDeployment struct {
	appID, deploymentID int64
}

// WithExpectedDeployment binds an internal request to the app and serving
// bundle that authorized it. Both identifiers must match the selected backend.
func WithExpectedDeployment(ctx context.Context, appID, deploymentID int64) context.Context {
	return context.WithValue(ctx, expectedDeploymentKey{}, expectedDeployment{appID, deploymentID})
}

type platformProbeKey struct{}

// WithPlatformProbe marks a request the platform sends on its own account
// rather than for a visitor. It observes an app without acting on it: it is
// refused when the app has no route instead of waking it, and it carries no
// identity headers, because no person is behind it.
func WithPlatformProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, platformProbeKey{}, true)
}

// IsPlatformProbe reports whether ctx carries the WithPlatformProbe mark.
func IsPlatformProbe(ctx context.Context) bool {
	probe, _ := ctx.Value(platformProbeKey{}).(bool)
	return probe
}

func matchesExpectedDeployment(ctx context.Context, backend *replicaBackend) bool {
	want, pinned := ctx.Value(expectedDeploymentKey{}).(expectedDeployment)
	return !pinned || (want.appID > 0 && want.deploymentID > 0 &&
		backend.ownerAppID == want.appID && backend.deploymentID == want.deploymentID)
}

func delegatedAnalytics(r *http.Request, slug string) (expectedDeployment, bool) {
	pin, ok := r.Context().Value(expectedDeploymentKey{}).(expectedDeployment)
	return pin, ok && r.Method == http.MethodPost && r.URL.Path == "/app/"+slug+"/mcp"
}
