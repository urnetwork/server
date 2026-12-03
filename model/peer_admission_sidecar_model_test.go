//go:build sidecar_pending

package model

// concurrent_clients' gate keeps its sidecar exemption as it holds slots (QD-1480): a declared
// no-egress sidecar, which sidecar_clients counts, passes a full network with nothing held,
// while a sidecar with egress counts like any client. MG0 holds the owner row, so this runs
// under -tags sidecar_pending, through .stack/server-test.sh.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

func TestNetworkPeerGateExemptsADeclaredSidecar(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		kinds := testingSidecarCountKinds(t, ctx)
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		AddNetworkPeer(ctx, kinds.networkId, &NetworkPeer{ClientId: kinds.ordinaryOccupant}, server.NewId(), time.Hour)

		declared := AdmitNetworkPeer(ctx, kinds.declaredSidecar, false, time.Hour)
		connect.AssertEqual(t, declared.Admitted && declared.NetworkId == nil, true)
		// a sidecar's child is not top level
		child := AdmitNetworkPeer(ctx, kinds.sidecarChild, false, time.Hour)
		connect.AssertEqual(t, child.Admitted && child.NetworkId == nil, true)
		// a sidecar with egress counts, and the network is full
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, kinds.egressSidecar, false, time.Hour).Admitted, false)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, kinds.networkId), 1)
	})
}
