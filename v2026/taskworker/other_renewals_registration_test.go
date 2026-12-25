package taskworker

import (
	"slices"
	"testing"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/task"
)

// The production worker runs the tasks the credit of a coin plan and of a plan
// paid with gamma schedule, and neither is a removed target.
func TestTurnOffOtherRenewalsRegisteredInProduction(t *testing.T) {
	worker, err := InitTaskWorkerForProfile(t.Context(), nil, WorkloadProfileProduction)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	for _, name := range []string{
		task.NewTaskTargetWithPost(controller.TurnOffOtherRenewals, controller.TurnOffOtherRenewalsPost).TargetFunctionName(),
		task.NewTaskTargetWithPost(controller.TurnOffRenewalsBesidePlan, controller.TurnOffRenewalsBesidePlanPost).TargetFunctionName(),
		task.NewTaskTargetWithPost(controller.MoveStripeRenewal, controller.MoveStripeRenewalPost).TargetFunctionName(),
	} {
		if !worker.HasTarget(name) {
			t.Fatalf("the production worker does not register %s", name)
		}
		if slices.Contains(removedTaskTargets, name) {
			t.Fatalf("%s is listed as a removed target", name)
		}
	}
}
