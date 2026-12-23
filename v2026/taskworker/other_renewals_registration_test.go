package taskworker

import (
	"slices"
	"testing"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/task"
)

// The production worker runs the task a coin plan's credit schedules, and it is
// no removed target.
func TestTurnOffOtherRenewalsRegisteredInProduction(t *testing.T) {
	worker, err := InitTaskWorkerForProfile(t.Context(), nil, WorkloadProfileProduction)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	name := task.NewTaskTargetWithPost(controller.TurnOffOtherRenewals, controller.TurnOffOtherRenewalsPost).TargetFunctionName()
	if !worker.HasTarget(name) {
		t.Fatalf("the production worker does not register %s", name)
	}
	if slices.Contains(removedTaskTargets, name) {
		t.Fatalf("%s is listed as a removed target", name)
	}
}
