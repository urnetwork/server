package taskworker

import (
	"testing"

	"github.com/urnetwork/server/v2026/task"
	"github.com/urnetwork/server/v2026/taskworker/work"
)

// Pure: both workload profiles register both unique-exit sweeper lanes, the
// health pass and the held lane, each with its post (the post reschedules the
// lane's next run), and the subnet operator schedules both, since it hosts
// proxies too. A lane left out would never run: without the health pass
// failed exits stay in place, and without the held lane held proxies never
// get a new exit.
func TestSweepProxyExitsRegisteredInBothProfiles(t *testing.T) {
	names := []string{
		task.NewTaskTarget(work.SweepProxyExits).TargetFunctionName(),
		task.NewTaskTarget(work.RetryHeldProxyExits).TargetFunctionName(),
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
			if operatorTask.target.TargetFunctionName() == name && operatorTask.schedule != nil {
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
