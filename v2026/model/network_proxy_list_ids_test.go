package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// the network_client rows the session has read since it last reported its
// counters
func testingNetworkClientRowsReadInTx(ctx context.Context, query server.PgCanQuery) int64 {
	var rowsRead int64
	result, err := query.Query(ctx, `SELECT COALESCE(SUM(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0)::bigint
		FROM pg_stat_xact_user_tables WHERE relname = 'network_client'`)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&rowsRead))
		}
	})
	return rowsRead
}

func testingListedClientIds(result *NetworkClientsResult) []server.Id {
	clientIds := []server.Id{}
	for _, client := range result.Clients {
		clientIds = append(clientIds, client.ClientId)
	}
	slices.SortFunc(clientIds, func(a server.Id, b server.Id) int {
		return a.Cmp(b)
	})
	return clientIds
}

// Root cause (Main, CPUOPT20): the proxies list found a network's proxies by
// reading every active client of the network and keeping those with a proxy
// device config. A hosted proxy network's active clients are mostly its
// proxies' windows, so each call read the network's other clients again to
// list the same few hundred proxies, 34-55 times a second. A list of an
// unchanged network must read the listed proxies alone, none of the network's
// other clients.
func TestNetworkProxiesListRereadReadsOnlyTheNetworksProxies(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// more than the free plan's one proxy, with no create rate
		defer Testing_SetProxyClientLimits(0, 0)()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		testProFeaturesWgAddresses(t, ctx)
		userSession := testProFeaturesNetwork(t, ctx, "proxylistids")
		networkId := userSession.ByJwt.NetworkId

		proxyA, _ := testProFeaturesProxy(t, userSession, "proxy a", false)
		proxyB, _ := testProFeaturesProxy(t, userSession, "proxy b", false)

		// the proxies' windows: active clients of the network that are no proxy
		const windowCount = 300
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client (client_id, network_id, description, source_client_id)
				SELECT md5($1::uuid::text || '-synthetic-window-' || i)::uuid, $1::uuid, 'synthetic window', $2::uuid
				FROM generate_series(1, $3::integer) AS i`, networkId, proxyA, windowCount))
			// other networks' clients, so that, as on Main, the table is far
			// larger than one network and is read by index, not scanned
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client (client_id, network_id, description)
				SELECT md5($1::uuid::text || '-synthetic-other-' || i)::uuid, md5($1::uuid::text || '-synthetic-network-' || (i % 50))::uuid, 'synthetic other'
				FROM generate_series(1, 30000) AS i`, networkId))
			server.RaisePgResult(tx.Exec(ctx, `ANALYZE network_client`))
		})

		// the session's counters run on until the session reports them, across
		// transactions, so a list's read is the counter after its base read less
		// the counter as its transaction begins (no report inside a transaction)
		rowsRead := []int64{}
		var rowsBefore int64
		Testing_NetworkClientListSession = func(ctx context.Context, query server.PgCanQuery) {
			rowsBefore = testingNetworkClientRowsReadInTx(ctx, query)
		}
		Testing_NetworkClientListBaseRead = func(ctx context.Context, query server.PgCanQuery) {
			rowsRead = append(rowsRead, testingNetworkClientRowsReadInTx(ctx, query)-rowsBefore)
		}
		defer func() {
			Testing_NetworkClientListSession = nil
			Testing_NetworkClientListBaseRead = nil
		}()

		want := []server.Id{proxyA, proxyB}
		slices.SortFunc(want, func(a server.Id, b server.Id) int {
			return a.Cmp(b)
		})

		first, err := GetNetworkProxies(userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testingListedClientIds(first), want)

		second, err := GetNetworkProxies(userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testingListedClientIds(second), want)

		t.Logf("network_client rows read by the base read: first list %d, second list %d", rowsRead[0], rowsRead[len(rowsRead)-1])
		if len(rowsRead) != 2 {
			t.Fatalf("list base reads observed %d times (want 2)", len(rowsRead))
		}
		// the first list finds the proxies among the network's active clients
		if rowsRead[0] < windowCount {
			t.Fatalf("first list read %d network_client rows (want the network's %d+ active clients: the fixture must hold them)", rowsRead[0], windowCount+2)
		}
		// the second reads the two proxies, not the 300 windows
		if 2*int64(len(want)) < rowsRead[1] {
			t.Fatalf("second list of an unchanged network read %d network_client rows (want at most %d: the listed proxies only)", rowsRead[1], 2*len(want))
		}

		// the second list answers the same rows
		firstClients := map[server.Id]*NetworkClientInfo{}
		for _, client := range first.Clients {
			firstClients[client.ClientId] = client
		}
		connect.AssertEqual(t, len(second.Clients), len(first.Clients))
		for _, client := range second.Clients {
			firstClient, ok := firstClients[client.ClientId]
			connect.AssertEqual(t, ok, true)
			connect.AssertEqual(t, client.Description, firstClient.Description)
			connect.AssertEqual(t, client.DeviceName, firstClient.DeviceName)
			connect.AssertEqual(t, client.ProxyClient != nil, true)
			connect.AssertEqual(t, client.ProxyClient.ProxyId, firstClient.ProxyClient.ProxyId)
		}
	})
}

// A list by the known ids stays exact: a new proxy is listed by the next call
// (its create moves the network's revision on), a proxy deactivated by any
// path leaves the next list, and every listed field is read fresh.
func TestNetworkProxiesListByKnownIdsStaysExact(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// more than the free plan's one proxy, with no create rate
		defer Testing_SetProxyClientLimits(0, 0)()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		testProFeaturesWgAddresses(t, ctx)
		userSession := testProFeaturesNetwork(t, ctx, "proxylistexact")

		proxyA, _ := testProFeaturesProxy(t, userSession, "proxy a", false)
		first, err := GetNetworkProxies(userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testingListedClientIds(first), []server.Id{proxyA})

		// a new proxy is listed at once
		proxyB, _ := testProFeaturesProxy(t, userSession, "proxy b", false)
		want := []server.Id{proxyA, proxyB}
		slices.SortFunc(want, func(a server.Id, b server.Id) int {
			return a.Cmp(b)
		})
		second, err := GetNetworkProxies(userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testingListedClientIds(second), want)

		// a change of a listed row, with no revision move, is read fresh
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET description = 'proxy b renamed' WHERE client_id = $1`, proxyB))
		})
		third, err := GetNetworkProxies(userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testingListedClientIds(third), want)
		for _, client := range third.Clients {
			if client.ClientId == proxyB {
				connect.AssertEqual(t, client.Description, "proxy b renamed")
			}
		}

		// a proxy deactivated with no revision move leaves the list at once
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, proxyA))
		})
		fourth, err := GetNetworkProxies(userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testingListedClientIds(fourth), []server.Id{proxyB})
	})
}

// The kept ids answer only at the revision they were read at, only while
// younger than the max age, never for a clock that went back, and the count
// bound drops them all rather than grow.
func TestNetworkProxyListIdsCacheAnswersOnlyAnUnchangedYoungRead(t *testing.T) {
	cache := &networkProxyListIdsCache{entries: map[server.Id]*networkProxyListIdsEntry{}}
	networkId := server.NewId()
	clientIds := []server.Id{server.NewId(), server.NewId()}
	readTime := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	cache.put(networkId, "3", clientIds, readTime)

	got, ok := cache.get(networkId, "3", readTime.Add(networkProxyListIdsMaxAge-time.Second))
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, got, clientIds)
	// the caller's copy, not the kept slice
	got[0] = server.NewId()
	again, _ := cache.get(networkId, "3", readTime)
	connect.AssertEqual(t, again, clientIds)

	_, ok = cache.get(networkId, "4", readTime)
	connect.AssertEqual(t, ok, false)
	_, ok = cache.get(networkId, "", readTime)
	connect.AssertEqual(t, ok, false)
	_, ok = cache.get(networkId, "3", readTime.Add(networkProxyListIdsMaxAge))
	connect.AssertEqual(t, ok, false)
	_, ok = cache.get(networkId, "3", readTime.Add(-time.Second))
	connect.AssertEqual(t, ok, false)
	_, ok = cache.get(server.NewId(), "3", readTime)
	connect.AssertEqual(t, ok, false)

	// an empty list is kept too (the network has no proxy)
	emptyNetworkId := server.NewId()
	cache.put(emptyNetworkId, "", []server.Id{}, readTime)
	empty, ok := cache.get(emptyNetworkId, "", readTime)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, len(empty), 0)

	// past the count bound every kept list is dropped
	cache.count = networkProxyListIdsMaxCount - 1
	cache.put(server.NewId(), "1", clientIds, readTime)
	_, ok = cache.get(networkId, "3", readTime)
	connect.AssertEqual(t, ok, false)
	connect.AssertEqual(t, cache.count, len(clientIds))
}
