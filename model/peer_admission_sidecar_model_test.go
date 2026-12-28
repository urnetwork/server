//go:build sidecar_pending

package model

// concurrent_clients' gate and a computer with `ur` alone (owner decision 1515): a declared
// no-egress sidecar's own top-level client is a device, counted and refused as any other, while a
// sidecar that is a child of an app's client belongs to a device that counts already. MG0 holds the
// owner row, so this runs under -tags sidecar_pending, through .stack/server-test.sh.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// With the one slot taken, a standalone sidecar is refused whether it declares egress or not, and
// writes nothing, while a sidecar's child passes and holds nothing. With room the declared sidecar
// takes the slot from its gate on, its registration keeps it, unlisted, and its close frees it.
func TestNetworkPeerGateCountsADeclaredSidecar(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		kinds := testingSidecarCountKinds(t, ctx)
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		occupantResident := registerTestPeer(t, ctx, kinds.networkId, kinds.ordinaryOccupant)

		for _, clientId := range []server.Id{kinds.declaredSidecar, kinds.egressSidecar} {
			refused := AdmitNetworkPeer(ctx, clientId, false, time.Hour)
			connect.AssertEqual(t, refused.Admitted, false)
			connect.AssertEqual(t, refused.NetworkId == nil && !refused.Added, true)
			connect.AssertEqual(t, refused.Limit, 1)
			connect.AssertEqual(t, refused.ConnectedCount, 1)
			connect.AssertEqual(t, testingPeerHoldScore(t, ctx, kinds.networkId, clientId), int64(0))
		}
		// a sidecar's child is not top level
		child := AdmitNetworkPeer(ctx, kinds.sidecarChild, false, time.Hour)
		connect.AssertEqual(t, child.Admitted && child.NetworkId == nil, true)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, kinds.networkId), 1)

		// the occupant leaves, and the declared sidecar takes the slot
		RemoveNetworkPeer(ctx, kinds.networkId, kinds.ordinaryOccupant, occupantResident.ResidentId)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, kinds.networkId), 0)
		declared := AdmitNetworkPeer(ctx, kinds.declaredSidecar, false, time.Hour)
		connect.AssertEqual(t, declared.Admitted && declared.Added && declared.NetworkId != nil, true)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, kinds.networkId), 1)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, kinds.egressSidecar, false, time.Hour).Admitted, false)

		// its announce's registration keeps the entry its gate wrote: counted once, never listed
		AddNetworkSidecarPeer(ctx, kinds.networkId, kinds.declaredSidecar, 2*time.Hour)
		connect.AssertEqual(t, declared.HoldExpiryMs < testingPeerHoldScore(t, ctx, kinds.networkId, kinds.declaredSidecar), true)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, kinds.networkId), 1)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, kinds.networkId), 1)
		_, peers := GetNetworkPeers(ctx, kinds.networkId)
		for _, peer := range peers {
			if peer.ClientId == kinds.declaredSidecar {
				t.Fatal("a declared no-egress sidecar is listed as a peer")
			}
		}
		// a reconnect passes with the network full
		again := AdmitNetworkPeer(ctx, kinds.declaredSidecar, false, 3*time.Hour)
		connect.AssertEqual(t, again.Admitted && !again.Added, true)

		// and its close frees the slot
		RemoveNetworkSidecarPeer(ctx, kinds.networkId, kinds.declaredSidecar)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, kinds.networkId), 0)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, kinds.egressSidecar, false, time.Hour).Admitted, true)
	})
}
