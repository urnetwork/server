package taskworker

import (
	"testing"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/task"
)

// The production worker runs the product-updates email's tasks: the double
// opt-in's confirmation email and an ended address's removal from Brevo's
// list. Neither is a removed target.
func TestProductUpdatesEmailTasksRegisteredInProduction(t *testing.T) {
	worker, err := InitTaskWorkerForProfile(t.Context(), nil, WorkloadProfileProduction)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	for _, name := range []string{
		task.NewTaskTargetWithPost(controller.SendProductUpdatesEmailConfirmation, controller.SendProductUpdatesEmailConfirmationPost).TargetFunctionName(),
		task.NewTaskTargetWithPost(controller.RemoveProductUpdatesEmailFromLists, controller.RemoveProductUpdatesEmailFromListsPost).TargetFunctionName(),
	} {
		if !worker.HasTarget(name) {
			t.Fatalf("the production worker does not register %s", name)
		}
		for _, removed := range removedTaskTargets {
			if removed == name {
				t.Fatalf("%s is listed as a removed target", name)
			}
		}
	}
}
