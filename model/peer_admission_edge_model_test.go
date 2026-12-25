package model

// The gate's exemption of sidecar.yml's urnetwork_edge, the network of the edge blocks' platform
// clients: they connect past the plan's concurrent_clients, every other network is held to it,
// and a process that doesn't know the edge network exempts nobody and closes nobody for good.
// DB-backed (postgres + redis): run through .stack/server-test.sh.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A network and the clients that api's internal edge route mints in it for one host's first
// slot: four of each edge block.
func testingEdgeAdmissionClients(t testing.TB, ctx context.Context) (server.Id, []server.Id) {
	t.Helper()
	networkId := server.NewId()
	Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("edgeadmission%s", networkId), server.NewId())
	clientIds := []server.Id{}
	for _, block := range []string{"tlsedge", "mxedge", "smtpedge"} {
		for index := range 4 {
			mint, err := MintEdgeClient(ctx, networkId, &EdgeClientKey{
				Environment: "test",
				Block:       block,
				// the ids derive from the key, so each test's network needs a host of its own
				Host:  networkId.String(),
				Index: index,
			}, nil)
			if err != nil {
				t.Fatalf("%s's client %d: %v", block, index, err)
			}
			clientIds = append(clientIds, mint.ClientId)
		}
	}
	Testing_ClearNetworkPeersEnabledCache()
	return networkId, clientIds
}

func testingEdgeNetworkYaml(networkId server.Id) string {
	return fmt.Sprintf("sidecar:\n  urnetwork_edge: %q\n", networkId)
}

// Every edge client of a host connects against a limit of two, holding nothing, before and after
// they are registered, while a network of the same plan gets two and no third.
func TestNetworkPeerGateExemptsTheEdgeNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(2, 2)()
		edgeNetworkId, edgeClientIds := testingEdgeAdmissionClients(t, ctx)
		otherNetworkId, otherClientIds := testingPeerAdmissionClients(t, ctx, 3)
		defer server.Testing_PushSidecarConfig(testingEdgeNetworkYaml(edgeNetworkId))()

		admitAll := func() {
			t.Helper()
			for _, clientId := range edgeClientIds {
				admission := AdmitNetworkPeer(ctx, clientId, false, time.Hour)
				connect.AssertEqual(t, admission.Admitted && admission.NetworkId == nil, true)
				connect.AssertEqual(t, CanConnectNetworkPeer(ctx, clientId, false), true)
				connect.AssertEqual(t, testingPeerHoldScore(t, ctx, edgeNetworkId, clientId), int64(0))
			}
		}
		admitAll()
		// all but the last registered: the count is far past the limit, and the last still connects
		for _, clientId := range edgeClientIds[:len(edgeClientIds)-1] {
			registerTestPeer(t, ctx, edgeNetworkId, clientId)
		}
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, edgeNetworkId), len(edgeClientIds)-1)
		admitAll()

		for index, clientId := range otherClientIds {
			admission := AdmitNetworkPeer(ctx, clientId, false, time.Hour)
			connect.AssertEqual(t, admission.Admitted, index < 2)
		}
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, otherNetworkId), 2)
	})
}

// The exemption goes by the network that our own sidecar.yml names and by nothing a client says:
// clients of another network whose device and description are an edge client's to the letter are
// held to their plan, with the file read and while its first read failed.
func TestNetworkPeerGateHoldsAClientThatCallsItselfAnEdge(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(2, 2)()
		edgeNetworkId, _ := testingEdgeAdmissionClients(t, ctx)
		good := testingEdgeNetworkYaml(edgeNetworkId)

		for _, yaml := range []string{good, good + "  evs: {enabled: true, percent: fifty}\n"} {
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("notanedge%s", networkId), server.NewId())
			clientIds := []server.Id{}
			for range 4 {
				clientId := server.NewId()
				Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, EdgeClientDescription, EdgeClientDeviceSpec)
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(
						ctx,
						`UPDATE network_client SET description = $2 WHERE client_id = $1`,
						clientId,
						EdgeClientDescription,
					))
				})
				clientIds = append(clientIds, clientId)
			}
			Testing_ClearNetworkPeersEnabledCache()

			restore := server.Testing_PushSidecarConfig(yaml)
			for index, clientId := range clientIds {
				admission := AdmitNetworkPeer(ctx, clientId, false, time.Hour)
				connect.AssertEqual(t, admission.Admitted, index < 2)
			}
			restore()
			connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 2)
		}
	})
}

// A sidecar.yml that names no urnetwork_edge exempts nobody: the edge clients' network is held
// to its plan like any other.
func TestNetworkPeerGateExemptsNobodyWithoutAnEdgeNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(2, 2)()
		networkId, clientIds := testingEdgeAdmissionClients(t, ctx)
		defer server.Testing_PushSidecarConfig("sidecar:\n  sockets: {enabled: false}\n")()

		for index, clientId := range clientIds {
			connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientId, false, time.Hour).Admitted, index < 2)
		}
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 2)
	})
}

// A process whose first read of sidecar.yml failed exempts nobody, but the edge clients counted
// already pass; its first good read lets the refused ones in, and a broken push after it takes
// nothing back.
func TestNetworkPeerGateAndTheEdgeNetworkAcrossFailedReads(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(2, 2)()
		networkId, clientIds := testingEdgeAdmissionClients(t, ctx)
		good := testingEdgeNetworkYaml(networkId)
		broken := good + "  evs: {enabled: true, percent: fifty}\n"

		defer server.Testing_PushSidecarConfig(broken)()
		connect.AssertEqual(t, server.CurrentSidecarConfig().FailedFirstRead(), true)
		for index, clientId := range clientIds {
			connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientId, false, time.Hour).Admitted, index < 2)
		}
		// the two that hold a place come back at the limit
		for _, clientId := range clientIds[:2] {
			connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientId, false, time.Hour).Admitted, true)
		}

		defer server.Testing_RereadSidecarConfig(good)()
		connect.AssertEqual(t, server.CurrentSidecarConfig().FailedFirstRead(), false)
		for _, clientId := range clientIds {
			connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientId, false, time.Hour).Admitted, true)
		}

		defer server.Testing_RereadSidecarConfig(broken)()
		connect.AssertEqual(t, server.CurrentSidecarConfig().FailedFirstRead(), false)
		for _, clientId := range clientIds {
			connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientId, false, time.Hour).Admitted, true)
		}
	})
}
