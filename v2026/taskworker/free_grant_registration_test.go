package taskworker

import (
	"testing"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/task"
)

// Both workload profiles run the daily free grant and the check that finishes a
// day whose run ended early.
func TestFreeGrantTasksRegisteredInEveryProfile(t *testing.T) {
	for _, profile := range []WorkloadProfile{WorkloadProfileProduction, WorkloadProfileSubnetOperator} {
		worker, err := InitTaskWorkerForProfile(t.Context(), nil, profile)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{
			task.NewTaskTargetWithPost(controller.RefreshFreeTransferBalances, controller.RefreshFreeTransferBalancesPost).TargetFunctionName(),
			task.NewTaskTargetWithPost(controller.CheckFreeTransferBalances, controller.CheckFreeTransferBalancesPost).TargetFunctionName(),
		} {
			if !worker.HasTarget(name) {
				t.Errorf("profile %v does not register %s", profile, name)
			}
		}
		worker.Close()
	}
}
