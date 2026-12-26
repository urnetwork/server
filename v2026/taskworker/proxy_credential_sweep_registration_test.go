package taskworker

import (
	"testing"

	"github.com/urnetwork/server/v2026/task"
	"github.com/urnetwork/server/v2026/taskworker/work"
)

// Pure: both workload profiles register the sweeps of replaced OpenVPN
// profiles and WireGuard peers past their expire_time, and the subnet operator
// schedules both, since it hosts proxies too. Without them an expired row stays
// until the proxy's next new profile or config, a revoke or the proxy's
// removal: a WireGuard peer's with its sealed secret and its tunnel address
// (proxy/OPENVPN.md, section 6).
func TestExpiredProxyCredentialSweepsRegisteredInBothProfiles(t *testing.T) {
	names := []string{
		task.NewTaskTarget(work.RemoveExpiredProxyOpenVpnProfiles).TargetFunctionName(),
		task.NewTaskTarget(work.RemoveExpiredProxyWgPeers).TargetFunctionName(),
	}
	for _, profile := range []WorkloadProfile{WorkloadProfileProduction, WorkloadProfileSubnetOperator} {
		worker, err := InitTaskWorkerForProfile(t.Context(), nil, profile)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if !worker.HasTarget(name) {
				t.Errorf("profile %q does not register %s", profile, name)
			}
		}
		worker.Close()
	}
	for _, name := range names {
		scheduled := false
		for _, operatorTask := range subnetOperatorTasks() {
			if operatorTask.schedule != nil && operatorTask.target.TargetFunctionName() == name {
				scheduled = true
			}
		}
		if !scheduled {
			t.Errorf("the subnet operator workload does not schedule %s", name)
		}
		for _, removed := range removedTaskTargets {
			if removed == name {
				t.Errorf("%s is listed as a removed target", name)
			}
		}
	}
}
