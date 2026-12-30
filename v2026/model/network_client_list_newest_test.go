package model

// The short devices list of a network with more clients than an app can read
// (network_client_list_newest.go). These tests need the database, with
// synthetic names and ids.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Either read of the newest devices looks up provider evidence for a bounded
// number of clients. The one from the newest clients reads a bounded number of
// the network's active clients, child clients included, from the client id index
// backward with no sort.
func TestNewestNetworkDevicesReadABoundedNumberOfClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		network := newDataCapTestNetworkWithoutEmbed(ctx, "device-list-bounds")
		providerIds := createTestRecordlessClients(ctx, network.networkId, testOldProviders(400))
		const examineLimit, evidenceLimit = 60, 25
		explain := func(topLevelClientsSql string, settings []string) (evidenceCount int, clientCount int, root *testPlanNode) {
			return testExplainDeviceQuery(
				t, ctx, settings, newestNetworkDevicesSql(topLevelClientsSql),
				network.networkId, 5, examineLimit, evidenceLimit, ProvideModePublic, providerInstallRecordsSince,
			)
		}
		explainNewest := func() (evidenceCount int, clientCount int) {
			evidenceCount, clientCount, root := explain(newestDevicesNewestClientsSql, newestClientsSessionSettings)
			root.walk(func(node *testPlanNode) {
				if node.NodeType == "Sort" {
					t.Error("the plan sorts the network's clients")
				}
			})
			return
		}
		evidenceCount, clientCount := explainNewest()
		connect.AssertEqual(t, evidenceCount, evidenceLimit)
		if examineLimit < clientCount {
			t.Errorf("read %d clients, more than %d", clientCount, examineLimit)
		}
		evidenceCount, _, _ = explain(newestDevicesTopLevelClientsSql, networkClientListSessionSettings)
		connect.AssertEqual(t, evidenceCount, evidenceLimit)

		// newer child clients use up the bound of the newest clients alone
		createTestChildClients(ctx, network.networkId, providerIds[0], 300)
		evidenceCount, clientCount = explainNewest()
		connect.AssertEqual(t, evidenceCount, 0)
		connect.AssertEqual(t, clientCount, examineLimit)
		evidenceCount, _, _ = explain(newestDevicesTopLevelClientsSql, networkClientListSessionSettings)
		connect.AssertEqual(t, evidenceCount, evidenceLimit)
	})
}

// An app's first page of a network past the walk's size is its newest devices,
// newest first when there are more than a page, says so, and has no next page.
// A page after a cursor, and a network at the size, read as before.
func TestNetworkClientsListOfAnAppHoldsTheNewestDevices(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer Testing_SetNetworkClientListWalkMaxCount(6)()

		network := newDataCapTestNetworkWithoutEmbed(ctx, "device-list-newest")
		deviceIds := createTestRecordlessClients(ctx, network.networkId, testRecordlessClients{count: 4, createTime: server.NowUtc()})
		createTestRecordlessClients(ctx, network.networkId, testOldProviders(2))
		app := testClientInfoSession(ctx, network, "android")

		// at the size: every client
		page, err := ListNetworkClients(&ListNetworkClientsArgs{Limit: "3"}, app)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, page.NewestDevicesOnly, false)
		connect.AssertNotEqual(t, page.NextCursor, nil)
		cursor := *page.NextCursor

		// past it: a page of the newest devices
		createTestRecordlessClients(ctx, network.networkId, testOldProviders(1))
		for _, deviceType := range []string{"android", "web"} {
			page, err = ListNetworkClients(&ListNetworkClientsArgs{Limit: "3"}, testClientInfoSession(ctx, network, deviceType))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, page.NewestDevicesOnly, true)
			connect.AssertEqual(t, page.NextCursor, (*string)(nil))
			listedIds := []server.Id{}
			for _, client := range page.Clients {
				listedIds = append(listedIds, client.ClientId)
			}
			connect.AssertEqual(t, listedIds, deviceIds[1:])
		}

		// a walk that began before goes on
		page, err = ListNetworkClients(&ListNetworkClientsArgs{Limit: "3", Cursor: cursor}, app)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, page.NewestDevicesOnly, false)
		connect.AssertEqual(t, len(page.Clients), 3)

		// providers alone: an empty list, not a missing one
		providers := newDataCapTestNetworkWithoutEmbed(ctx, "device-list-none")
		createTestRecordlessClients(ctx, providers.networkId, testOldProviders(7))
		page, err = ListNetworkClients(&ListNetworkClientsArgs{}, testClientInfoSession(ctx, providers, "ios"))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, page.NewestDevicesOnly, true)
		body, err := json.Marshal(page)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, string(body), `{"clients":[],"newest_devices_only":true}`)
	})
}
