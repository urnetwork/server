package taskworker

import (
	"testing"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/task"
)

// The production worker runs the hourly Pro (Founder) sweep
// (model/network_founder_model.go).
func TestNetworkFounderSweepRegisteredInProduction(t *testing.T) {
	worker, err := InitTaskWorkerForProfile(t.Context(), nil, WorkloadProfileProduction)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	name := task.NewTaskTargetWithPost(controller.SweepNetworkFounders, controller.SweepNetworkFoundersPost).TargetFunctionName()
	if !worker.HasTarget(name) {
		t.Fatalf("the production worker does not register %s", name)
	}
}
