package lifecycle

import (
	"testing"

	"github.com/rvben/shinyhub/internal/config"
	"github.com/rvben/shinyhub/internal/process"
	"github.com/rvben/shinyhub/internal/proxy"
)

// A spawner whose owner gate or app-operation fence was never wired must not
// start a worker: it hands the reservation back and never reaches the fenced
// spawn body. A forgotten assignment in the boot path then shows up as an app
// that cannot scale, never as a standby spawning workers or a spawn racing a
// deploy.
func TestElasticSpawner_UnwiredAuthorityNeverSpawns(t *testing.T) {
	cases := map[string]func(s *ElasticSpawner, acquired *bool){
		"owner gate unwired": func(s *ElasticSpawner, acquired *bool) {
			s.AcquireAppOperation = func(string) (func(), error) {
				*acquired = true
				return func() {}, nil
			}
		},
		"app-operation fence unwired": func(s *ElasticSpawner, _ *bool) {
			s.CanMutate = AlwaysOwner
		},
	}
	for name, wire := range cases {
		t.Run(name, func(t *testing.T) {
			prx := proxy.New()
			prx.SetPoolMode("unwired", config.IsolationPerSession, 1, 5)
			const slotID = 3
			if err := prx.RegisterElasticWorker("unwired", slotID, "http://127.0.0.1:9780", nil, 1); err != nil {
				t.Fatalf("seed reservation: %v", err)
			}
			spawner := &ElasticSpawner{
				Manager: process.NewManager(t.TempDir(), &scriptedStopRuntime{}),
				Proxy:   prx,
			}
			acquired, reachedBody := false, false
			wire(spawner, &acquired)
			spawner.testPanicAfterReserve = func() { reachedBody = true }

			spawner.Spawn("unwired", slotID)

			if reachedBody {
				t.Fatal("spawn body ran without the owner gate and the fence both wired")
			}
			if acquired {
				t.Fatal("app-operation fence was taken by a spawner that is not owner")
			}
			if got := prx.ElasticWorkerCount("unwired"); got != 0 {
				t.Fatalf("elastic worker count = %d, want 0 (reservation released)", got)
			}
		})
	}
}
