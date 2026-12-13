package taskworker

import (
	"testing"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/task"
)

// The production worker runs the Embed monthly grant sweep
// (model/network_embed_grant_model.go); without a registered owner no month
// after the first would be granted. The subnet operator workload sells no
// Embed plans and does not run it.
func TestEmbedGrantSweepRegisteredInProduction(t *testing.T) {
	name := task.NewTaskTargetWithPost(controller.RefreshEmbedTransferBalances, controller.RefreshEmbedTransferBalancesPost).TargetFunctionName()
	for _, test := range []struct {
		profile WorkloadProfile
		present bool
	}{
		{WorkloadProfileProduction, true},
		{WorkloadProfileSubnetOperator, false},
	} {
		worker, err := InitTaskWorkerForProfile(t.Context(), nil, test.profile)
		if err != nil {
			t.Fatal(err)
		}
		present := worker.HasTarget(name)
		worker.Close()
		if present != test.present {
			t.Fatalf("profile %q registers %s: %t, want %t", test.profile, name, present, test.present)
		}
	}
}
