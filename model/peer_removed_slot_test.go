package model

// A removed client's connected slot (releaseRemovedClientSlot).

import (
	"context"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// The person who removes a device closes the app as the answer is on its way. The removal has committed, so the device's
// slot is free for the next one at once, and not only when its registration expires.
func TestRemovedClientSlotIsFreedPastItsRequest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newDataCapTestNetwork(ctx, "removed")
		clientId := network.provisionClient(t, "user:dana", nil)
		registerTestPeer(t, ctx, network.networkId, clientId)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, network.networkId), 1)

		endedCtx, end := context.WithCancel(ctx)
		end()
		if err := server.HandleError(func() { releaseRemovedClientSlot(endedCtx, network.networkId, clientId) }); err != nil {
			t.Errorf("the release ended with its request: %v", err)
		}
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, network.networkId), 0)
	})
}
