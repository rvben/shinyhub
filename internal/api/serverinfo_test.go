package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rvben/shinyhub/internal/protocol"
)

func TestServerInfoAdvertisesFleetCapabilities(t *testing.T) {
	srv, _ := newTestServer(t)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/server-info", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	var got struct {
		ProtocolVersion int `json:"protocol_version"`
		Capabilities    struct {
			AvailabilityInherit       bool `json:"availability_inherit"`
			FleetPreconditions        bool `json:"fleet_preconditions"`
			ContentDigest             bool `json:"content_digest"`
			CLIConnect                bool `json:"cli_connect"`
			CLIConnectLoopback        bool `json:"cli_connect_loopback"`
			CLIConnectDeviceCode      bool `json:"cli_connect_device_code"`
			DeployEvents              bool `json:"deploy_events"`
			FleetProvenance           bool `json:"fleet_provenance"`
			FleetState                bool `json:"fleet_state"`
			FleetStateChangeTracking  bool `json:"fleet_state_change_tracking"`
			FleetRunLifecycle         bool `json:"fleet_run_lifecycle"`
			ServiceAccountCredentials bool `json:"service_account_credentials"`
			ScheduleDeployConvergence bool `json:"schedule_deploy_convergence"`
			StaleUVLockRefusal        bool `json:"stale_uv_lock_refusal"`
			GuardedAppDelete          bool `json:"guarded_app_delete"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.ProtocolVersion != protocol.CurrentVersion {
		t.Errorf("protocol_version = %d, want %d", got.ProtocolVersion, protocol.CurrentVersion)
	}
	if !got.Capabilities.AvailabilityInherit {
		t.Error("availability_inherit not advertised")
	}
	if !got.Capabilities.GuardedAppDelete {
		t.Error("guarded_app_delete not advertised")
	}
	if !got.Capabilities.FleetPreconditions {
		t.Errorf("fleet_preconditions not advertised")
	}
	if !got.Capabilities.ContentDigest {
		t.Errorf("content_digest not advertised")
	}
	if !got.Capabilities.CLIConnect {
		t.Errorf("cli_connect not advertised")
	}
	if !got.Capabilities.CLIConnectLoopback {
		t.Error("cli_connect_loopback not advertised")
	}
	if !got.Capabilities.CLIConnectDeviceCode {
		t.Errorf("cli_connect_device_code not advertised")
	}
	if !got.Capabilities.DeployEvents {
		t.Errorf("deploy_events not advertised")
	}
	if !got.Capabilities.FleetProvenance {
		t.Errorf("fleet_provenance not advertised")
	}
	if !got.Capabilities.FleetState {
		t.Errorf("fleet_state not advertised")
	}
	if !got.Capabilities.FleetStateChangeTracking {
		t.Errorf("fleet_state_change_tracking not advertised")
	}
	if !got.Capabilities.FleetRunLifecycle {
		t.Errorf("fleet_run_lifecycle not advertised")
	}
	if !got.Capabilities.ServiceAccountCredentials {
		t.Errorf("service_account_credentials not advertised")
	}
	if !got.Capabilities.ScheduleDeployConvergence {
		t.Errorf("schedule_deploy_convergence not advertised")
	}
	if !got.Capabilities.StaleUVLockRefusal {
		t.Errorf("stale_uv_lock_refusal not advertised")
	}
}

// GET /api/server-info reports which app runtimes are available on the host so
// a developer (or the CLI) can tell that, e.g., an R deploy will fail because R
// is not installed - rather than seeing an opaque "deploy failed".
func TestServerInfoReportsRuntimes(t *testing.T) {
	srv, _ := newTestServer(t)
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/server-info", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	var got struct {
		Runtimes map[string]bool `json:"runtimes"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Runtimes == nil {
		t.Fatal("runtimes not reported")
	}
	for _, key := range []string{"python", "r"} {
		if _, ok := got.Runtimes[key]; !ok {
			t.Errorf("runtimes missing %q key", key)
		}
	}
}

// GET /api/server-info reports the binary version so a CLI can detect a
// half-provisioned host (front proxy up, shinyhub not) and check version
// requirements before issuing any mutating call.
func TestServerInfoReportsVersion(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.SetVersion("9.9.9")
	rr := httptest.NewRecorder()
	srv.Router().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/server-info", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	var got struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Version != "9.9.9" {
		t.Errorf("version = %q, want 9.9.9", got.Version)
	}
}
