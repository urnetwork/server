// The slot a removed client's removal releases (releaseRemovedClientSlot) stays
// free of the registrations that were on their way when it was released.
package model

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The removal frees the client's slot of the network's concurrent client limit
// at once, but the client's connection holds its transport until the removal's
// close reaches it. A registration on its way then, a heartbeat of its resident
// (hosted proxy, isolated client or provider install) or its connection's
// announce, landed after the release and added the client back, and its slot
// stayed taken until the registration's ttl, five minutes. Now the released
// slot refuses each of them, and another client of the network still
// registers.
func TestRemovedClientSlotRefusesLateRegistrations(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "releasedSlot", server.NewId())
		Testing_ClearNetworkPeersEnabledCache()
		clientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "synthetic", "synthetic")
		AddNetworkProxyPeer(ctx, networkId, clientId, time.Hour)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 1)

		removed, err := RemoveNetworkClient(
			&RemoveNetworkClientArgs{ClientId: clientId},
			&session.ClientSession{Ctx: ctx, ByJwt: &session.ByJwt{NetworkId: networkId}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, removed.Error, (*RemoveNetworkClientError)(nil))
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 0)

		// the registrations on their way when the slot was released
		AddNetworkProxyPeer(ctx, networkId, clientId, time.Hour)
		AddNetworkIsolatedPeer(ctx, networkId, clientId, time.Hour)
		AddNetworkProviderPeer(ctx, networkId, clientId, time.Hour)
		AddNetworkPeer(ctx, networkId, &NetworkPeer{ClientId: clientId}, server.NewId(), time.Hour)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 0)
		connect.AssertEqual(t, GetNetworkPeerMember(ctx, networkId, clientId) == nil, true)
		connect.AssertEqual(t, NetworkConcurrentClientsExceeded(ctx, networkId), false)

		// another client of the network registers as before
		otherClientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), otherClientId, "synthetic", "synthetic")
		AddNetworkProxyPeer(ctx, networkId, otherClientId, time.Hour)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 1)
	})
}

// On a network whose peers are off, a removed client's intent connection
// counted again after the release (CountProviderIntentConnection) took the
// released slot back the same way. Now it is not recorded.
func TestRemovedClientSlotRefusesLateProviderIntentCount(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := testingProviderIntentNetwork(ctx)
		testingTurnProviderIntentNetworkPeersOff(t, ctx, networkId)
		clientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "synthetic", "synthetic")
		connect.AssertEqual(t, CountProviderIntentConnection(ctx, networkId, clientId, time.Hour), true)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 1)

		removed, err := RemoveNetworkClient(
			&RemoveNetworkClientArgs{ClientId: clientId},
			&session.ClientSession{Ctx: ctx, ByJwt: &session.ByJwt{NetworkId: networkId}},
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, removed.Error, (*RemoveNetworkClientError)(nil))
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 0)

		// the intent connection's renewal on its way when the slot was released
		connect.AssertEqual(t, CountProviderIntentConnection(ctx, networkId, clientId, time.Hour), false)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 0)
	})
}
