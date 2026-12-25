package model

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Root cause (Main, 2026-12-13): a network's client lists read the roles and
// the live connections of every active client of the network, then kept the
// rows of the clients they list. A hosted proxy network's active clients are
// mostly its proxies' windows, so its proxies list (GET /network/proxies, 34
// to 48 calls a second after the 12-12 roll) read thousands of clients' rows to
// list hundreds of proxies: about 9,400 of each call's buffer hits went to rows
// it dropped. Each list must read the roles and connections of the clients it
// lists, and no other client's.
func TestNetworkClientListsReadOnlyTheListedClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testProFeaturesWgAddresses(t, ctx)
		userSession := testProFeaturesNetwork(t, ctx, "networklistreads")
		networkId := userSession.ByJwt.NetworkId

		// a hosted proxy, which the proxies list lists and the devices list
		// does not, and a device, the other way around
		proxyClientId, _ := testProFeaturesProxy(t, userSession, "listed proxy", false)
		deviceClientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), deviceClientId, "listed device", "")

		// each with a role and a live connection
		server.Tx(ctx, func(tx server.PgTx) {
			for _, clientId := range []server.Id{proxyClientId, deviceClientId} {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client_role (client_id, role) VALUES ($1, 'synthetic-role')`, clientId))
			}
		})
		handlerId := CreateNetworkClientHandler(ctx)
		for _, clientId := range []server.Id{proxyClientId, deviceClientId} {
			_, _, _, _, err := ConnectNetworkClient(ctx, clientId, "192.0.2.1:0", handlerId)
			connect.AssertEqual(t, err, nil)
		}

		readClientIds := map[string]map[server.Id]bool{}
		Testing_NetworkClientListRowRead = func(read string, clientId server.Id) {
			if readClientIds[read] == nil {
				readClientIds[read] = map[server.Id]bool{}
			}
			readClientIds[read][clientId] = true
		}
		defer func() {
			Testing_NetworkClientListRowRead = nil
		}()

		assertList := func(list func(*session.ClientSession) (*NetworkClientsResult, error), listedClientId server.Id, otherClientId server.Id) {
			clear(readClientIds)
			result, err := list(userSession)
			connect.AssertEqual(t, err, nil)

			// the listed client keeps its role and its connection
			connect.AssertEqual(t, len(result.Clients), 1)
			client := result.Clients[0]
			connect.AssertEqual(t, client.ClientId, listedClientId)
			connect.AssertEqual(t, client.Roles, []string{"synthetic-role"})
			connectionCount := 0
			for _, connection := range client.Connections {
				// a pending connection from Redis names the client as its id
				if connection.ConnectionId != listedClientId {
					connectionCount += 1
				}
			}
			connect.AssertEqual(t, connectionCount, 1)
			connect.AssertEqual(t, readClientIds["roles"][listedClientId], true)
			connect.AssertEqual(t, readClientIds["connections"][listedClientId], true)

			// and the list reads none of the other client's rows
			connect.AssertEqual(t, readClientIds["roles"][otherClientId], false)
			connect.AssertEqual(t, readClientIds["connections"][otherClientId], false)
		}
		assertList(GetNetworkProxies, proxyClientId, deviceClientId)
		assertList(GetNetworkClients, deviceClientId, proxyClientId)
	})
}
