package taskworker

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026/task"
	"github.com/urnetwork/server/v2026/taskworker/work"
)

// The production worker registers the platform-auth watch (connect
// PLATFORM-AUTH.md); the subnet operator's workload, which serves no front,
// does not.
func TestPlatformAuthWatchIsRegistered(t *testing.T) {
	functionName := task.NewTaskTarget(work.PlatformAuthWatch).TargetFunctionName()
	for _, c := range []struct {
		profile WorkloadProfile
		want    bool
	}{
		{profile: WorkloadProfileProduction, want: true},
		{profile: WorkloadProfileSubnetOperator, want: false},
	} {
		worker, err := InitTaskWorkerForProfile(context.Background(), nil, c.profile)
		if err != nil {
			t.Fatal(err)
		}
		if worker.HasTarget(functionName) != c.want {
			t.Errorf("profile %q registers %s: %t, want %t", c.profile, functionName, !c.want, c.want)
		}
		worker.Close()
	}
}
