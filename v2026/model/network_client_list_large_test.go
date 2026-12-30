package model

// The devices list of a network with thousands of providers, read as the
// installed apps read it: a page at a time, all pages kept, under a byte bound
// past which the app refuses the whole list. Such a list passed the bound, so
// the app had no list and its user could remove no device. These tests need the
// database, with synthetic names and ids.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The bounds an installed app reads the devices list under.
const (
	testAppListPageLimit    = 100
	testAppListByteMaxCount = 2 * 1024 * 1024
)

// Walks the devices list as the installed apps do: pages of
// testAppListPageLimit until one has no next cursor, all kept. byteCount is the
// answers' bytes together.
func testWalkNetworkClientsAsApp(t testing.TB, clientSession *session.ClientSession) (clients map[server.Id]*NetworkClientInfo, pageCount int, byteCount int) {
	t.Helper()
	clients = map[server.Id]*NetworkClientInfo{}
	cursor := ""
	for {
		result, err := ListNetworkClients(&ListNetworkClientsArgs{Limit: fmt.Sprint(testAppListPageLimit), Cursor: cursor}, clientSession)
		connect.AssertEqual(t, err, nil)
		body, err := json.Marshal(result)
		connect.AssertEqual(t, err, nil)
		pageCount += 1
		byteCount += len(body)
		for _, client := range result.Clients {
			clients[client.ClientId] = client
		}
		if result.NextCursor == nil {
			return
		}
		cursor = *result.NextCursor
	}
}

// The devices list of a network with thousands of providers loads in an
// installed app: it fits the bytes the app keeps, and it holds the network's
// devices. Before, the app walked every provider, passed its bound and showed
// no list at all, so no device could be removed.
func TestNetworkClientsListLoadsInAnAppBesideManyProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := newDataCapTestNetworkWithoutEmbed(ctx, "device-list-large")
		device := testRecordlessClients{count: 1, createTime: server.NowUtc()}
		providers := testOldProviders(1_500)
		providers.textLength = 256
		deviceIds := createTestRecordlessClients(ctx, network.networkId, device)
		createTestRecordlessClients(ctx, network.networkId, providers)
		deviceIds = append(deviceIds, createTestRecordlessClients(ctx, network.networkId, device)...)
		createTestRecordlessClients(ctx, network.networkId, providers)
		deviceIds = append(deviceIds, createTestRecordlessClients(ctx, network.networkId, device)...)

		clients, _, byteCount := testWalkNetworkClientsAsApp(t, testClientInfoSession(ctx, network, "android"))
		if testAppListByteMaxCount < byteCount {
			t.Fatalf("the app reads %d bytes of devices list, more than the %d it keeps", byteCount, testAppListByteMaxCount)
		}
		for _, deviceId := range deviceIds {
			if clients[deviceId] == nil {
				t.Fatalf("device %s is not listed among %d clients", deviceId, len(clients))
			}
		}
		connect.AssertEqual(t, len(clients), len(deviceIds))

		// a caller that is no app walks every client
		clients, _, _ = testWalkNetworkClientsAsApp(t, network.rootSession)
		connect.AssertEqual(t, len(clients), len(deviceIds)+2*providers.count)
	})
}

// A network the apps can read lists its providers beside its devices, in every
// caller, as before.
func TestNetworkClientsListKeepsProvidersOfASmallNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := newDataCapTestNetworkWithoutEmbed(ctx, "device-list-small")
		createTestRecordlessClients(ctx, network.networkId, testOldProviders(testAppListPageLimit))
		createTestRecordlessClients(ctx, network.networkId, testRecordlessClients{count: 1, createTime: server.NowUtc()})
		for _, deviceType := range []string{"android", ""} {
			clients, pageCount, _ := testWalkNetworkClientsAsApp(t, testClientInfoSession(ctx, network, deviceType))
			connect.AssertEqual(t, len(clients), testAppListPageLimit+1)
			connect.AssertEqual(t, pageCount, 2)
		}
	})
}
