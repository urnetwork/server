//go:build !sidecar_pending

package model

import (
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/task"
)

// The effects of a log's entries are writes to the sidecars' identities, which a binary with main's migrations alone does
// not hold. A task that asks for them there ends with nothing applied, nothing scheduled and no error, so it's not tried
// again and again.
func TestConfigLogEffectsApplyNothingWithoutIdentities(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		net := newTestConfigLogActivationNet(t)
		net.ProposeByRecovery(net.ownerKey(), net.Device("owner phone", net.Owner().MemberId))
		settings := DefaultConfigLogSettings()
		settings.Clock = net.Clock()
		pending := len(task.ListPendingTasks(ctx))
		result, err := ApplyConfigLogEffects(ctx, NewConfigLogSequencer(net.cluster, settings, nil), server.Id(net.NetworkId()), DefaultConfigLogEffectsSettings())
		if err != nil || result.AppliedCount != 0 || result.Through != 0 || result.More {
			t.Fatalf("the effects: %+v, %v", result, err)
		}
		if after := len(task.ListPendingTasks(ctx)); after != pending {
			t.Fatalf("%d tasks after the effects, %d before", after, pending)
		}
	})
}
