package taskworker

import (
	"testing"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/task"
)

// The serving worker sends the outbound answer page's call emails, which the
// API schedules; the subnet operator's workload does not.
func TestOutboundCallEmailIsRegisteredInProductionOnly(t *testing.T) {
	name := task.NewTaskTarget(controller.OutboundCallEmail).TargetFunctionName()
	for _, profile := range []WorkloadProfile{WorkloadProfileProduction, WorkloadProfileSubnetOperator} {
		worker, err := InitTaskWorkerForProfile(t.Context(), nil, profile)
		if err != nil {
			t.Fatal(err)
		}
		present := worker.HasTarget(name)
		worker.Close()
		if present != (profile == WorkloadProfileProduction) {
			t.Fatalf("outbound call email registration profile=%q present=%t", profile, present)
		}
	}
}
