// A client's ACL group change moves its registration from the registry of its
// old group to the registry of its new one. A registration of the old group
// that was on its way at the change adds nothing after it, and the new group's
// registration lands at once.
package model

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Changing an isolated client back to the default group removes it from the
// isolated registry. An isolated registration already on its way at the change
// (its resident's heartbeat, which polled its resident record before the
// change retired it, or its connection's announce) landed after the removal
// and put the client back in the isolated registry, beside the listed
// registration of its next connection, until the registration's ttl, five
// minutes. The client counted twice toward the network's concurrent client
// limit, and a network one client short of its limit refused another client.
// Now the isolated registry refuses the client while it has left it, and the
// listed registration lands at once.
func TestAclGroupChangeToDefaultRefusesLateIsolatedRegistration(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		Testing_ClearNetworkPeersEnabledCache()
		defer Testing_ClearNetworkPeersEnabledCache()

		network := newDataCapTestNetwork(ctx, "aclLateIsolated")
		clientId := network.provisionClient(t, "user:install:a", nil)
		otherClientId := network.provisionClient(t, "user:install:b", nil)
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(2, 3)()

		// the client is connected in the isolated group
		connect.AssertEqual(t, setAclGroup(t, network.rootSession, clientId, NetworkClientAclGroupIsolated).Error, (*NetworkClientAclGroupError)(nil))
		AddNetworkIsolatedPeer(ctx, network.networkId, clientId, time.Hour)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, network.networkId), 1)

		connect.AssertEqual(t, setAclGroup(t, network.rootSession, clientId, NetworkClientAclGroupDefault).Error, (*NetworkClientAclGroupError)(nil))
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, network.networkId), 0)

		// the isolated heartbeat on its way at the change lands
		AddNetworkIsolatedPeer(ctx, network.networkId, clientId, time.Hour)
		// the client's next connection registers it in the default group at once
		registerTestPeer(t, ctx, network.networkId, clientId)

		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, network.networkId), 1)
		_, isolatedRegistered := networkIsolatedZsetScore(ctx, network.networkId, clientId)
		connect.AssertEqual(t, isolatedRegistered, false)
		connect.AssertNotEqual(t, GetNetworkPeerMember(ctx, network.networkId, clientId), (*NetworkPeer)(nil))
		// the network's limit of two has room for its other client
		connect.AssertEqual(t, NetworkConcurrentClientsExceeded(ctx, network.networkId), false)
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, otherClientId, false), true)
	})
}

// Isolating a connected client moves it from the listed registry to the
// isolated one and advances its mutation fence. A listed registration whose
// profile was read before the change (its connection's announce, or its
// resident heartbeat's re-add) read the fence after the change and landed: the
// isolated client was listed in the network's peer list again, and counted
// twice toward the network's concurrent client limit until the registration's
// ttl. Now the listed registry refuses the client while it has left it, and
// the isolated registration lands at once.
func TestAclGroupChangeToIsolatedRefusesLateListedRegistration(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		Testing_ClearNetworkPeersEnabledCache()
		defer Testing_ClearNetworkPeersEnabledCache()

		network := newDataCapTestNetwork(ctx, "aclLateListed")
		clientId := network.provisionClient(t, "user:install:a", nil)
		otherClientId := network.provisionClient(t, "user:install:b", nil)
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(2, 3)()

		// the client is connected in the default group, and a registration of
		// it has read its profile
		resident := registerTestPeer(t, ctx, network.networkId, clientId)
		_, _, category, profile, _ := GetNetworkPeerProfile(ctx, clientId)
		connect.AssertEqual(t, category, NetworkPeerCategoryClient)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, network.networkId), 1)

		connect.AssertEqual(t, setAclGroup(t, network.rootSession, clientId, NetworkClientAclGroupIsolated).Error, (*NetworkClientAclGroupError)(nil))
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, network.networkId), 1)

		// the listed registration on its way at the change lands
		AddNetworkPeer(ctx, network.networkId, profile, resident.ResidentId, time.Hour)
		// the client's next connection registers it in the isolated group at once
		AddNetworkIsolatedPeer(ctx, network.networkId, clientId, time.Hour)

		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, network.networkId), 1)
		_, isolatedRegistered := networkIsolatedZsetScore(ctx, network.networkId, clientId)
		connect.AssertEqual(t, isolatedRegistered, true)
		connect.AssertEqual(t, GetNetworkPeerMember(ctx, network.networkId, clientId), (*NetworkPeer)(nil))
		_, peers := GetNetworkPeers(ctx, network.networkId)
		connected, disconnected := networkPeerIds(peers)
		connect.AssertEqual(t, connected[clientId], false)
		connect.AssertEqual(t, disconnected[clientId], false)
		connect.AssertEqual(t, NetworkConcurrentClientsExceeded(ctx, network.networkId), false)
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, otherClientId, false), true)
	})
}

// A change back to a group the client just left lands that group's
// registration at once: the registry refuses only a group the client is no
// longer in.
func TestAclGroupChangeBackRegistersTheGroupAtOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		Testing_ClearNetworkPeersEnabledCache()
		defer Testing_ClearNetworkPeersEnabledCache()

		network := newDataCapTestNetwork(ctx, "aclChangeBack")
		clientId := network.provisionClient(t, "user:install:a", nil)

		// isolated, default, isolated again
		connect.AssertEqual(t, setAclGroup(t, network.rootSession, clientId, NetworkClientAclGroupIsolated).Error, (*NetworkClientAclGroupError)(nil))
		connect.AssertEqual(t, setAclGroup(t, network.rootSession, clientId, NetworkClientAclGroupDefault).Error, (*NetworkClientAclGroupError)(nil))
		connect.AssertEqual(t, setAclGroup(t, network.rootSession, clientId, NetworkClientAclGroupIsolated).Error, (*NetworkClientAclGroupError)(nil))
		AddNetworkIsolatedPeer(ctx, network.networkId, clientId, time.Hour)
		_, isolatedRegistered := networkIsolatedZsetScore(ctx, network.networkId, clientId)
		connect.AssertEqual(t, isolatedRegistered, true)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, network.networkId), 1)

		// default again
		connect.AssertEqual(t, setAclGroup(t, network.rootSession, clientId, NetworkClientAclGroupDefault).Error, (*NetworkClientAclGroupError)(nil))
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, network.networkId), 0)
		registerTestPeer(t, ctx, network.networkId, clientId)
		connect.AssertNotEqual(t, GetNetworkPeerMember(ctx, network.networkId, clientId), (*NetworkPeer)(nil))
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, network.networkId), 1)
	})
}
