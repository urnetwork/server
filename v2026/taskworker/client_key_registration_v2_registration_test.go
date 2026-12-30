package taskworker

import (
	"testing"

	"github.com/urnetwork/server/v2026/task"
	"github.com/urnetwork/server/v2026/taskworker/work"
)

// Pure: both workload profiles register registration v2's re-issue and v1
// purge, and the subnet operator schedules both, since it registers client
// keys too.
func TestClientKeyRegistrationV2RegisteredInBothProfiles(t *testing.T) {
	names := []string{
		task.NewTaskTarget(work.ReissueStClientKeyHistoryV2).TargetFunctionName(),
		task.NewTaskTarget(work.PurgeStClientKeyHistoryV1).TargetFunctionName(),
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
	scheduled := map[string]bool{}
	for _, operatorTask := range subnetOperatorTasks() {
		if operatorTask.schedule != nil {
			scheduled[operatorTask.target.TargetFunctionName()] = true
		}
	}
	for _, name := range names {
		if !scheduled[name] {
			t.Errorf("the subnet operator workload does not schedule %s", name)
		}
	}
}
