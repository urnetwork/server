package model

// The short devices list of a network whose newest clients are child clients,
// the windows its devices and proxies mint. The list was picked from the
// network's newest active clients, so more newer child clients than that read
// takes left it empty beside any number of devices. These tests need the
// database, with synthetic names and ids.

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Active child clients of a client, newer than every client before them.
func createTestChildClients(ctx context.Context, networkId server.Id, sourceClientId server.Id, count int) {
	childIds := createTestRecordlessClients(ctx, networkId, testRecordlessClients{count: count, createTime: server.NowUtc()})
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_client SET source_client_id = $2 WHERE client_id = ANY($1::uuid[])`,
			childIds,
			sourceClientId,
		))
	})
}

// An app's first page holds the network's devices behind any number of newer
// child clients: the device itself when the top-level clients are within the
// read's bound, and a page of the network's devices when they are past it.
func TestNetworkClientsListOfAnAppHoldsDevicesBehindChildClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer Testing_SetNetworkClientListWalkMaxCount(6)()
		defer Testing_SetTopLevelClientCountExamineBudget(20)()

		list := func(network *dataCapTestNetwork) *NetworkClientsResult {
			page, err := ListNetworkClients(&ListNetworkClientsArgs{Limit: "3"}, testClientInfoSession(ctx, network, "android"))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, page.NewestDevicesOnly, true)
			connect.AssertEqual(t, page.NextCursor, (*string)(nil))
			return page
		}

		within := newDataCapTestNetworkWithoutEmbed(ctx, "device-list-children-within")
		createTestRecordlessClients(ctx, within.networkId, testOldProviders(8))
		deviceIds := createTestRecordlessClients(ctx, within.networkId, testRecordlessClients{count: 1, createTime: server.NowUtc()})
		createTestChildClients(ctx, within.networkId, deviceIds[0], 40)
		page := list(within)
		if len(page.Clients) != 1 || page.Clients[0].ClientId != deviceIds[0] {
			t.Fatalf("the page behind newer child clients holds %d clients, want the device alone", len(page.Clients))
		}

		past := newDataCapTestNetworkWithoutEmbed(ctx, "device-list-children-past")
		deviceIds = createTestRecordlessClients(ctx, past.networkId, testRecordlessClients{count: 30, createTime: server.NowUtc()})
		createTestChildClients(ctx, past.networkId, deviceIds[0], 40)
		page = list(past)
		networkDevices := map[server.Id]bool{}
		for _, deviceId := range deviceIds {
			networkDevices[deviceId] = true
		}
		connect.AssertEqual(t, len(page.Clients), 3)
		for _, client := range page.Clients {
			connect.AssertEqual(t, networkDevices[client.ClientId], true)
		}
	})
}

// A network with more top-level clients than the read's bound and no child
// clients lists its newest devices.
func TestNetworkClientsListOfAnAppPastTheReadBound(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer Testing_SetNetworkClientListWalkMaxCount(6)()
		defer Testing_SetTopLevelClientCountExamineBudget(20)()

		network := newDataCapTestNetworkWithoutEmbed(ctx, "device-list-past-bound")
		createTestRecordlessClients(ctx, network.networkId, testOldProviders(30))
		deviceIds := createTestRecordlessClients(ctx, network.networkId, testRecordlessClients{count: 5, createTime: server.NowUtc()})
		createTestRecordlessClients(ctx, network.networkId, testOldProviders(4))
		page, err := ListNetworkClients(&ListNetworkClientsArgs{Limit: "3"}, testClientInfoSession(ctx, network, "android"))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, page.NewestDevicesOnly, true)
		listedIds := []server.Id{}
		for _, client := range page.Clients {
			listedIds = append(listedIds, client.ClientId)
		}
		connect.AssertEqual(t, listedIds, deviceIds[2:])
	})
}
