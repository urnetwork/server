package model

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Root cause: the client lists (getNetworkClientList, which answers
// GET /network/clients whole, a page at a time and one device, and
// GET /network/proxies) read every field of a listed client but its network,
// so each client's `network_id` was the zero id. A listed client must carry
// its network, which is the caller's, in the model and on the wire.
func TestNetworkClientListsCarryTheNetworkId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testProFeaturesWgAddresses(t, ctx)
		userSession := testProFeaturesNetwork(t, ctx, "networklistnetworkid")
		networkId := userSession.ByJwt.NetworkId

		// a device, which the devices lists list, and a hosted proxy, which
		// the proxies list lists
		deviceClientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), deviceClientId, "listed device", "")
		proxyClientId, _ := testProFeaturesProxy(t, userSession, "listed proxy", false)

		lists := []struct {
			name     string
			list     func(*session.ClientSession) (*NetworkClientsResult, error)
			clientId server.Id
		}{
			{
				name:     "devices",
				list:     GetNetworkClients,
				clientId: deviceClientId,
			},
			{
				name: "devices page",
				list: func(clientSession *session.ClientSession) (*NetworkClientsResult, error) {
					return ListNetworkClients(&ListNetworkClientsArgs{Limit: "1"}, clientSession)
				},
				clientId: deviceClientId,
			},
			{
				name: "one device",
				list: func(clientSession *session.ClientSession) (*NetworkClientsResult, error) {
					return ListNetworkClients(&ListNetworkClientsArgs{ClientId: deviceClientId.String()}, clientSession)
				},
				clientId: deviceClientId,
			},
			{
				name:     "proxies",
				list:     GetNetworkProxies,
				clientId: proxyClientId,
			},
		}
		for _, c := range lists {
			result, err := c.list(userSession)
			connect.AssertEqual(t, err, nil)
			if len(result.Clients) != 1 || result.Clients[0].ClientId != c.clientId {
				t.Fatalf("%s: clients = %v, want %s alone", c.name, result.Clients, c.clientId)
			}
			if result.Clients[0].NetworkId != networkId {
				t.Errorf("%s: network_id = %s, want %s", c.name, result.Clients[0].NetworkId, networkId)
			}

			wire, err := json.Marshal(result)
			connect.AssertEqual(t, err, nil)
			var wireResult struct {
				Clients []struct {
					NetworkId string `json:"network_id"`
				} `json:"clients"`
			}
			connect.AssertEqual(t, json.Unmarshal(wire, &wireResult), nil)
			if len(wireResult.Clients) != 1 || wireResult.Clients[0].NetworkId != networkId.String() {
				t.Errorf("%s: wire clients = %s, want network_id %s", c.name, wire, networkId)
			}
		}
	})
}
