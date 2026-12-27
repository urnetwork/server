//go:build sidecar_pending

package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A sidecar's client that declared no egress takes a device's place whatever its connection declares: it can never
// qualify as a provider, so a provide intent of it opens nothing.
func TestNetworkPeerGateCountsASidecarThatDeclaresProvideIntent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		kinds := testingSidecarCountKinds(t, ctx)
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		occupantResident := registerTestPeer(t, ctx, kinds.networkId, kinds.ordinaryOccupant)

		connect.AssertEqual(t, AdmitNetworkPeer(ctx, kinds.declaredSidecar, true, time.Hour).Admitted, false)
		// an ordinary client's intent decides as before
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, kinds.egressSidecar, true, time.Hour).Admitted, true)

		RemoveNetworkPeer(ctx, kinds.networkId, kinds.ordinaryOccupant, occupantResident.ResidentId)
		admission := AdmitNetworkPeer(ctx, kinds.declaredSidecar, true, time.Hour)
		connect.AssertEqual(t, admission.Admitted && admission.Added, true)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, kinds.networkId), 1)
	})
}

// The room without a device that leaves: its place is free, once however often it is named, and a provider that the
// count leaves out frees none.
func TestNetworkDeviceRoomWithoutWhatTheCountHolds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		kinds := testingSidecarCountKinds(t, ctx)
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(2, 2)()
		registerTestPeer(t, ctx, kinds.networkId, kinds.ordinaryOccupant)
		registerTestPeer(t, ctx, kinds.networkId, kinds.appDevice)
		registerTestPeer(t, ctx, kinds.networkId, kinds.egressSidecar)
		now := server.NowUtc()
		Testing_SetProviderIntentState(ctx, kinds.networkId, kinds.egressSidecar, newProviderIntentAttempt(now), time.Hour)

		connect.AssertEqual(t, NetworkDeviceRoom(ctx, kinds.networkId, nil).Connected, int64(2))
		without := func(ids ...server.Id) *DeviceRoom {
			return NetworkDeviceRoom(ctx, kinds.networkId, ids)
		}
		connect.AssertEqual(t, without(kinds.appDevice, kinds.appDevice).Connected, int64(1))
		connect.AssertEqual(t, without(kinds.appDevice).Fits(1), true)
		connect.AssertEqual(t, without(kinds.egressSidecar).Connected, int64(2))
		connect.AssertEqual(t, without(kinds.egressSidecar).Fits(1), false)
		// one that is not connected frees none either
		connect.AssertEqual(t, without(kinds.declaredSidecar).Connected, int64(2))
	})
}
