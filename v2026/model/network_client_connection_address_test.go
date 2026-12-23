package model

// The address facts a connection's row keeps (network_client_connection_address.go;
// owner, 2026-12-10): none for a client that does not provide, recorded and
// cleared as a live connection starts and stops providing, located only while
// recorded, and gone with the row as the connection closes. Needs the test
// database (server.DefaultTestEnv).

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The address facts of one connection's row, and whether it has its row.
type connectionAddressFactsForTest struct {
	exists                bool
	connected             bool
	addressHash           []byte
	port                  int
	expectedLatencyMillis int
	ipVersion             int
	ipFamilyIntent        int
}

func readConnectionAddressFactsForTest(ctx context.Context, connectionId server.Id) (facts connectionAddressFactsForTest) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT connected, client_address_hash, client_address_port, expected_latency_ms, ip_version, ip_family_intent
				FROM network_client_connection
				WHERE connection_id = $1
			`,
			connectionId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				facts.exists = true
				server.Raise(result.Scan(
					&facts.connected,
					&facts.addressHash,
					&facts.port,
					&facts.expectedLatencyMillis,
					&facts.ipVersion,
					&facts.ipFamilyIntent,
				))
			}
		})
	})
	return
}

// How many rows of table name the connection.
func connectionRowCountForTest(ctx context.Context, table string, connectionId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		// table is a test constant
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM `+table+` WHERE connection_id = $1`, connectionId).Scan(&count))
	})
	return
}

// The client row's price tier and whether it has connected.
func readClientConnectFactsForTest(ctx context.Context, clientId server.Id) (priceTier *string, hasConnected *bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT price_tier, has_connected FROM network_client WHERE client_id = $1`, clientId).Scan(&priceTier, &hasConnected))
	})
	return
}

// The tiers these tests resolve to: standard for the United States, regional
// for every other country.
func connectionAddressTestTiers(t testing.TB) {
	t.Cleanup(Testing_SetProPriceTiers(
		Testing_ProPriceTier(PriceTierStandard, 5, 40, "US"),
		Testing_ProPriceTier("regional", 0.5, 4),
	))
}

// Places ip in the country for the rest of the test.
func connectionAddressTestPlace(t *testing.T, ip string, countryCode string, country string) {
	server.UseIpOverrideForTest(t, netip.MustParseAddr(ip), server.IpInfo{
		CountryCode: countryCode,
		Country:     country,
		Latitude:    20,
		Longitude:   77,
	})
}

func TestConnectionOfAClientThatDoesNotProvideKeepsNoAddressFacts(t *testing.T) {
	useSyntheticIpDb(t)
	connectionAddressTestPlace(t, "198.51.100.71", "in", "India")
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		connectionAddressTestTiers(t)
		handlerId := CreateNetworkClientHandler(ctx)

		consumerId := server.NewId()
		Testing_CreateDevice(ctx, server.NewId(), server.NewId(), consumerId, "", "")
		connectionId, clientIp, clientIpHash, err := ConnectNetworkClientWithOptions(
			ctx,
			consumerId,
			"198.51.100.71:40000",
			handlerId,
			&ConnectNetworkClientOptions{IpFamilyIntent: 4},
		)
		connect.AssertEqual(t, err, nil)
		// for the caller to hold in memory
		connect.AssertEqual(t, clientIp, "198.51.100.71")
		wantHash, _ := server.ClientIpHash("198.51.100.71")
		connect.AssertEqual(t, clientIpHash, wantHash)

		facts := readConnectionAddressFactsForTest(ctx, connectionId)
		connect.AssertEqual(t, facts.exists, true)
		connect.AssertEqual(t, facts.connected, true)
		if facts.addressHash != nil {
			t.Fatalf("a client that does not provide left its address hash")
		}
		connect.AssertEqual(t, facts.port, 0)
		connect.AssertEqual(t, facts.expectedLatencyMillis, 0)
		connect.AssertEqual(t, facts.ipVersion, 0)
		connect.AssertEqual(t, facts.ipFamilyIntent, 0)

		// the device keeps the tier, never the country, and that it connected
		priceTier, hasConnected := readClientConnectFactsForTest(ctx, consumerId)
		if priceTier == nil || *priceTier != "regional" || hasConnected == nil || !*hasConnected {
			t.Fatalf("the device keeps price tier %v and has connected %v, want regional and true", priceTier, hasConnected)
		}

		// the connection is never located
		location := &Location{LocationType: LocationTypeCountry, Country: "India", CountryCode: "in"}
		CreateLocation(ctx, location)
		err = SetConnectionLocation(ctx, connectionId, location.LocationId, &ConnectionLocationScores{})
		if !errors.Is(err, ErrConnectionAddressNotRecorded) {
			t.Fatalf("locating the connection of a client that does not provide returned %v, want ErrConnectionAddressNotRecorded", err)
		}
		connect.AssertEqual(t, connectionRowCountForTest(ctx, "network_client_location", connectionId), 0)

		// a provider's connection keeps its address facts, and never the port
		providerId := server.NewId()
		Testing_CreateDevice(ctx, server.NewId(), server.NewId(), providerId, "", "")
		providerConnectionId, _, _, err := ConnectNetworkClientWithOptions(
			ctx,
			providerId,
			"198.51.100.71:40001",
			handlerId,
			&ConnectNetworkClientOptions{IpFamilyIntent: 4, Providing: true},
		)
		connect.AssertEqual(t, err, nil)
		facts = readConnectionAddressFactsForTest(ctx, providerConnectionId)
		connect.AssertEqual(t, facts.addressHash, wantHash[:])
		connect.AssertEqual(t, facts.port, 0)
		connect.AssertEqual(t, facts.ipVersion, 4)
		connect.AssertEqual(t, facts.ipFamilyIntent, 4)
		connect.AssertEqual(t, SetConnectionLocation(ctx, providerConnectionId, location.LocationId, &ConnectionLocationScores{}), nil)
		connect.AssertEqual(t, connectionRowCountForTest(ctx, "network_client_location", providerConnectionId), 1)

		// a client a device provisions connects from our servers: it has
		// connected, and keeps no tier
		childId := server.NewId()
		Testing_CreateDevice(ctx, server.NewId(), server.NewId(), childId, "", "")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET source_client_id = $2 WHERE client_id = $1`, childId, consumerId))
		})
		_, _, _, err = ConnectNetworkClientWithOptions(ctx, childId, "198.51.100.71:40002", handlerId, &ConnectNetworkClientOptions{})
		connect.AssertEqual(t, err, nil)
		priceTier, hasConnected = readClientConnectFactsForTest(ctx, childId)
		if priceTier != nil || hasConnected == nil || !*hasConnected {
			t.Fatalf("the provisioned client keeps price tier %v and has connected %v, want none and true", priceTier, hasConnected)
		}
	})
}

func TestConnectionAddressIsRecordedWhileItsClientProvides(t *testing.T) {
	useSyntheticIpDb(t)
	connectionAddressTestPlace(t, "198.51.100.72", "in", "India")
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		handlerId := CreateNetworkClientHandler(ctx)
		clientId := server.NewId()
		Testing_CreateDevice(ctx, server.NewId(), server.NewId(), clientId, "", "")
		connectionId, _, _, err := ConnectNetworkClientWithOptions(
			ctx,
			clientId,
			"198.51.100.72:40000",
			handlerId,
			&ConnectNetworkClientOptions{IpFamilyIntent: 6},
		)
		connect.AssertEqual(t, err, nil)
		location := &Location{LocationType: LocationTypeCountry, Country: "India", CountryCode: "in"}
		CreateLocation(ctx, location)

		// the client starts providing on the live connection
		recorded, err := RecordConnectionAddress(ctx, connectionId, "198.51.100.72:40000", 6)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, recorded, true)
		wantHash, _ := server.ClientIpHash("198.51.100.72")
		facts := readConnectionAddressFactsForTest(ctx, connectionId)
		connect.AssertEqual(t, facts.addressHash, wantHash[:])
		connect.AssertEqual(t, facts.ipVersion, 4)
		connect.AssertEqual(t, facts.ipFamilyIntent, 6)
		connect.AssertEqual(t, facts.port, 0)
		connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, location.LocationId, &ConnectionLocationScores{}), nil)
		connect.AssertEqual(t, connectionRowCountForTest(ctx, "network_client_location", connectionId), 1)

		// and stops: the facts and the location go, and no later write
		// locates it
		ClearConnectionAddress(ctx, connectionId)
		facts = readConnectionAddressFactsForTest(ctx, connectionId)
		connect.AssertEqual(t, facts.exists, true)
		if facts.addressHash != nil {
			t.Fatalf("the cleared connection kept its address hash")
		}
		connect.AssertEqual(t, facts.ipVersion, 0)
		connect.AssertEqual(t, facts.ipFamilyIntent, 0)
		connect.AssertEqual(t, facts.expectedLatencyMillis, 0)
		connect.AssertEqual(t, connectionRowCountForTest(ctx, "network_client_location", connectionId), 0)
		err = SetConnectionLocation(ctx, connectionId, location.LocationId, &ConnectionLocationScores{})
		if !errors.Is(err, ErrConnectionAddressNotRecorded) {
			t.Fatalf("locating a cleared connection returned %v, want ErrConnectionAddressNotRecorded", err)
		}
		connect.AssertEqual(t, connectionRowCountForTest(ctx, "network_client_location", connectionId), 0)

		// a closed connection is neither recorded nor kept
		connect.AssertEqual(t, DisconnectNetworkClient(ctx, connectionId), nil)
		recorded, err = RecordConnectionAddress(ctx, connectionId, "198.51.100.72:40000", 6)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, recorded, false)
		connect.AssertEqual(t, readConnectionAddressFactsForTest(ctx, connectionId).exists, false)
	})
}

// /my-ip-info's connected: an address is a URnetwork exit only while a client
// that provides is connected from its network.
func TestIsIpNetworkExitOnlyForProviders(t *testing.T) {
	useSyntheticIpDb(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		handlerId := CreateNetworkClientHandler(ctx)
		device := func(modes map[ProvideMode][]byte) server.Id {
			clientId := server.NewId()
			Testing_CreateDevice(ctx, server.NewId(), server.NewId(), clientId, "", "")
			if modes != nil {
				SetProvide(ctx, clientId, modes)
			}
			return clientId
		}
		connectFrom := func(clientId server.Id, address string, providing bool) server.Id {
			connectionId, _, _, err := ConnectNetworkClientWithOptions(ctx, clientId, address, handlerId, &ConnectNetworkClientOptions{Providing: providing})
			connect.AssertEqual(t, err, nil)
			return connectionId
		}

		publicId := device(map[ProvideMode][]byte{ProvideModePublic: []byte("public"), ProvideModeStream: []byte("stream")})
		publicConnectionId := connectFrom(publicId, "203.0.113.9:1000", true)
		networkOnlyId := device(map[ProvideMode][]byte{ProvideModeNetwork: []byte("network")})
		connectFrom(networkOnlyId, "203.0.113.65:1000", true)
		consumerId := device(map[ProvideMode][]byte{ProvideModeStream: []byte("stream")})
		connectFrom(consumerId, "203.0.113.129:1000", false)
		// a row of an earlier release, which recorded every client's address
		legacyId := device(map[ProvideMode][]byte{ProvideModeStream: []byte("stream")})
		connectFrom(legacyId, "203.0.113.193:1000", true)

		connect.AssertEqual(t, IsIpNetworkExit(ctx, "203.0.113.9"), true)
		// the same /29
		connect.AssertEqual(t, IsIpNetworkExit(ctx, "203.0.113.14"), true)
		connect.AssertEqual(t, IsIpNetworkExit(ctx, "203.0.113.65"), true)
		connect.AssertEqual(t, IsIpNetworkExit(ctx, "203.0.113.129"), false)
		connect.AssertEqual(t, IsIpNetworkExit(ctx, "203.0.113.193"), false)
		connect.AssertEqual(t, IsIpNetworkExit(ctx, "203.0.113.250"), false)

		connect.AssertEqual(t, DisconnectNetworkClient(ctx, publicConnectionId), nil)
		connect.AssertEqual(t, IsIpNetworkExit(ctx, "203.0.113.9"), false)
	})
}

// No closed connection keeps a row (owner, 2026-12-10): a disconnect and the
// handler's reconcile each leave none, and the connection's location, latency
// and speed rows go at the closed-connection sweep's next pass (owner decision
// 65, 2026-12-13); the reaper leaves none at all.
func TestClosedConnectionLeavesNoRow(t *testing.T) {
	useSyntheticIpDb(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		handlerId := CreateNetworkClientHandler(ctx)
		location := &Location{LocationType: LocationTypeCountry, Country: "Japan", CountryCode: "jp"}
		CreateLocation(ctx, location)
		measuredConnection := func(address string) (server.Id, server.Id) {
			clientId := server.NewId()
			Testing_CreateDevice(ctx, server.NewId(), server.NewId(), clientId, "", "")
			connectionId, _, _, err := ConnectNetworkClientWithOptions(ctx, clientId, address, handlerId, &ConnectNetworkClientOptions{Providing: true})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, SetConnectionLocation(ctx, connectionId, location.LocationId, &ConnectionLocationScores{}), nil)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client_latency (connection_id, latency_ms, sample_count) VALUES ($1, 10, 1)`, connectionId))
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client_speed (connection_id, bytes_per_second, sample_count) VALUES ($1, 1000, 1)`, connectionId))
			})
			return clientId, connectionId
		}
		requireGone := func(name string, connectionId server.Id) {
			t.Helper()
			for _, table := range []string{"network_client_connection", "network_client_location", "network_client_latency", "network_client_speed"} {
				if count := connectionRowCountForTest(ctx, table, connectionId); count != 0 {
					t.Fatalf("%s: %d rows of %s remain", name, count, table)
				}
			}
		}
		// the connection's row is gone, its dependents wait for the sweep
		requireClosed := func(name string, connectionId server.Id) {
			t.Helper()
			connect.AssertEqual(t, connectionRowCountForTest(ctx, "network_client_connection", connectionId), 0)
			for _, table := range []string{"network_client_location", "network_client_latency", "network_client_speed"} {
				if count := connectionRowCountForTest(ctx, table, connectionId); count != 1 {
					t.Fatalf("%s: %d rows of %s before the sweep, want 1", name, count, table)
				}
			}
		}

		// the transport's disconnect
		clientId, connectionId := measuredConnection("192.0.2.40:1000")
		disconnectedId := connectionId
		connect.AssertEqual(t, DisconnectNetworkClient(ctx, connectionId), nil)
		requireClosed("disconnect", connectionId)
		if err := DisconnectNetworkClient(ctx, connectionId); err == nil {
			t.Fatalf("a second disconnect of a closed connection succeeded")
		}
		// the device still connected once
		_, hasConnected := readClientConnectFactsForTest(ctx, clientId)
		connect.AssertEqual(t, hasConnected != nil && *hasConnected, true)

		// the handler's reconcile, for a row its live handler no longer holds
		_, connectionId = measuredConnection("192.0.2.41:1000")
		retired, deferred := RetireNetworkClientHandlerConnection(ctx, handlerId, connectionId, server.NowUtc())
		connect.AssertEqual(t, retired, true)
		connect.AssertEqual(t, deferred, false)
		requireClosed("reconcile", connectionId)
		reconciledId := connectionId

		// a closed row an earlier release left is gone at the reaper's next
		// run, which passes its own time
		_, connectionId = measuredConnection("192.0.2.42:1000")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_client_connection SET connected = false, disconnect_time = $2 WHERE connection_id = $1`,
				connectionId,
				server.NowUtc().Add(-time.Minute),
			))
		})
		now := server.NowUtc()
		RemoveDisconnectedNetworkClients(ctx, now, now.Add(-NetworkClientReapAfterDeactivate), now.Add(-TopLevelClientIdleExpiration))
		requireGone("reaper", connectionId)

		// the sweep's pass takes what the disconnect and the reconcile left
		sweep := SweepClosedConnectionDependents(ctx, ClosedConnectionDependentsCursor{}, DefaultClosedConnectionDependentsSweepSettings(), server.NowUtc)
		connect.AssertEqual(t, sweep.PassDone, true)
		requireGone("disconnect, after the sweep", disconnectedId)
		requireGone("reconcile, after the sweep", reconciledId)
	})
}
