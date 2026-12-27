package model

// The gate's way in for the device that holds the network's own storage (decision 1560): at the limit too, as one device,
// and never two past the limit, whatever the network's devices say of themselves.
// DB-backed (postgres + redis): run through .stack/server-test.sh.

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/socketsservice"

	"github.com/urnetwork/server"
)

// clientId's page of the sockets registry: its registration of the network's storage under mark, none for "".
func testingServeNetworkStore(t testing.TB, ctx context.Context, networkId server.Id, clientId server.Id, setVersion uint64, mark string) {
	t.Helper()
	sidecarId := connect.Id(clientId)
	page := &socketsservice.SocketStorePage{
		NetworkId: connect.Id(networkId), ListenerClientId: connect.Id(clientId), SetVersion: setVersion, PolicyVersion: 1, SidecarId: &sidecarId,
	}
	if mark != "" {
		listenId := testSocketStoreId()
		page.Registrations = []*sidecar.SocketRegistration{{
			Name:         sidecar.SocketStoreName,
			ListenId:     &listenId,
			Protocol:     sidecar.SocketStoreProtocol,
			AppMode:      mark,
			Weight:       100,
			MaxStreams:   8,
			Serving:      true,
			Claim:        []byte("synthetic claim"),
			StoreGenesis: bytes.Repeat([]byte{7}, 32),
		}}
	}
	if _, err := NewSocketStore(nil, nil).ApplyPage(ctx, page); err != nil {
		t.Fatal(err)
	}
}

// A device took the storage's place while it restarted: the storage's device connects all the same, once it is registered as
// the one that serves the storage, and nobody else does until the count is under the limit again.
func TestNetworkPeerGateLetsTheStoragesDeviceInAtTheLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(4, 4)()
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 7)
		storage, others := clientIds[0], clientIds[1:]
		admitted := func(clientId server.Id) *NetworkPeerAdmission {
			return AdmitNetworkPeer(ctx, clientId, false, time.Hour)
		}
		holds := map[server.Id]*NetworkPeerAdmission{}
		for _, clientId := range others[:4] {
			holds[clientId] = admitted(clientId)
			connect.AssertEqual(t, holds[clientId].Added, true)
		}
		leave := func(clientId server.Id) {
			RemoveNetworkPeerHold(ctx, networkId, clientId, holds[clientId].HoldExpiryMs)
		}

		// not registered, registered as a device's own storage, and another device's registration: none lets it in
		connect.AssertEqual(t, admitted(storage).Admitted, false)
		testingServeNetworkStore(t, ctx, networkId, storage, 1, sidecar.SocketStoreAppModeIsland)
		connect.AssertEqual(t, admitted(storage).Admitted, false)
		testingServeNetworkStore(t, ctx, networkId, storage, 2, "")
		testingServeNetworkStore(t, ctx, networkId, others[0], 1, sidecar.SocketStoreAppModeNetwork)
		connect.AssertEqual(t, admitted(storage).Admitted, false)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 4)
		testingServeNetworkStore(t, ctx, networkId, others[0], 2, "")

		testingServeNetworkStore(t, ctx, networkId, storage, 3, sidecar.SocketStoreAppModeNetwork)
		// a gate that holds nothing lets nobody past the count
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, storage, false, 0).Admitted, false)
		holds[storage] = admitted(storage)
		connect.AssertEqual(t, holds[storage].Admitted && holds[storage].Added, true)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 5)
		// its next connection is not a new device
		again := admitted(storage)
		connect.AssertEqual(t, again.Admitted && !again.Added, true)
		holds[storage] = again

		// it counts as one: with one other gone the network is at its limit still, and with two there is room for one
		connect.AssertEqual(t, admitted(others[4]).Admitted, false)
		leave(others[0])
		connect.AssertEqual(t, admitted(others[4]).Admitted, false)
		leave(others[1])
		holds[others[4]] = admitted(others[4])
		connect.AssertEqual(t, holds[others[4]].Admitted, true)
		connect.AssertEqual(t, admitted(others[5]).Admitted, false)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 4)
	})
}

// Devices that all say that they hold the storage win one place between them: at the limit, and in a network that is far past
// its limit since its plan got smaller.
func TestNetworkPeerGateLetsOneDeviceAtMostPastTheLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		for _, connectedCount := range []int{2, 6} {
			restore := Testing_SetConcurrentClientsLimit(connectedCount, connectedCount)
			networkId, clientIds := testingPeerAdmissionClients(t, ctx, connectedCount+3)
			for _, clientId := range clientIds[:connectedCount] {
				connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientId, false, time.Hour).Admitted, true)
			}
			restore()
			restore = Testing_SetConcurrentClientsLimit(2, 2)
			claimants := clientIds[connectedCount:]
			for _, clientId := range claimants {
				testingServeNetworkStore(t, ctx, networkId, clientId, 1, sidecar.SocketStoreAppModeNetwork)
			}
			for range 2 {
				first := AdmitNetworkPeer(ctx, claimants[0], false, time.Hour)
				connect.AssertEqual(t, first.Admitted, true)
				for _, clientId := range claimants[1:] {
					connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientId, false, time.Hour).Admitted, false)
				}
				connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), connectedCount+1)
				// the place goes to the next once the first is gone, and to one alone
				RemoveNetworkPeerHold(ctx, networkId, claimants[0], first.HoldExpiryMs)
				claimants[0], claimants[1] = claimants[1], claimants[0]
			}
			restore()
		}
	})
}

// A removed device is forgotten as the one that was let in past the limit, and another device's removal changes nothing.
func TestNetworkPeerStorePlaceGoesWithItsDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 2)
		placed := func() (count int64) {
			server.Redis(ctx, func(r server.RedisClient) {
				var err error
				count, err = r.Exists(ctx, networkPeerStorePlaceKey(networkId)).Result()
				server.Raise(err)
			})
			return
		}
		connect.AssertEqual(t, runNetworkPeerAdmission(ctx, networkId, clientIds[0], 1, time.Hour, false).Admitted, true)
		connect.AssertEqual(t, runNetworkPeerAdmission(ctx, networkId, clientIds[1], 1, time.Hour, true).Admitted, true)
		connect.AssertEqual(t, placed(), int64(1))
		releaseRemovedClientSlot(ctx, networkId, clientIds[0])
		connect.AssertEqual(t, placed(), int64(1))
		releaseRemovedClientSlot(ctx, networkId, clientIds[1])
		connect.AssertEqual(t, placed(), int64(0))
	})
}
