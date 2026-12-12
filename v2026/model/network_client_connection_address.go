// The facts of a connection's address that the server keeps (owner,
// 2026-12-10): a client that is not a provider leaves no address data on the
// server.
//
// Every live connection has its row in network_client_connection, which the
// device list, the idle and hosted-proxy reaps, the device audit, the version
// stats, the monitors, the connect days and the extender relay read: its
// client, connection, handler, host, service and block, whether it is
// connected, its times and its extender. The row records the facts of the
// connection's address only while its client provides for discovery (Public
// or Network, the modes FindProviders2 offers a provider for): the keyed hash
// of the address's network (server.ClientIpHash), the family it arrived on,
// the family its transport declared, and the latency its distance from this
// host predicts, and the connection is located (network_client_location). A
// client that starts providing on a live connection has them recorded from the
// address its transport holds in memory (RecordConnectionAddress), and one
// that stops has them cleared (ClearConnectionAddress). Neither the address
// nor its port is stored. A connection's row, with its location, latency and
// speed, is deleted as it closes (deleteClosedConnectionsInTx).
//
// What outlives the connections is on the client's row, overwritten: that it
// has connected, and for a device (a top-level client) the price tier its
// latest connection's address resolved to (ConnectionPriceTier), the one fact
// of an address kept for every client. Many countries share a tier, so it
// names no country. A purchase's price tier reads it from the network's newest
// devices (GetNetworkCountrySignals).
package model

import (
	"context"
	"errors"
	"net/netip"

	"github.com/urnetwork/server/v2026"
)

// ErrConnectionAddressNotRecorded is a location write's refusal for a
// connection whose row records no address: its client does not provide, so
// the connection is not located (SetConnectionLocation).
var ErrConnectionAddressNotRecorded = errors.New("The connection records no address.")

// The options of ConnectNetworkClientWithOptions.
type ConnectNetworkClientOptions struct {
	// the family the transport declared it intends to prove: 0 (legacy), 4
	// or 6
	IpFamilyIntent int
	// whether the client provides for discovery as it connects: only then
	// does the row record the address facts
	Providing bool
	// the transport's authenticated networks, as
	// ConnectNetworkClientWithIpFamily takes them
	AuthenticatedNetworkIds []server.Id
}

// The latency a connection from the place ipInfo names to this host is
// expected to have: 2.5 times the light-time of the distance.
func connectionExpectedLatencyMillis(ipInfo *server.IpInfo) int {
	hostLatitude, hostLongitude := server.HostLatituteLongitude()
	distanceMillis := server.DistanceMillis(
		hostLatitude,
		hostLongitude,
		ipInfo.Latitude,
		ipInfo.Longitude,
	)
	return int(2.5*distanceMillis + 0.5)
}

// ConnectionPriceTier is the name of the price tier the country of a
// connection's address resolves to (ProConfig.PriceTierForCountry), the one
// fact of an address kept for every client, provider or not: a device's row
// keeps its latest connection's, which a purchase's price tier reads
// (controller/price_tier_signals.go). Many countries share a tier, so it
// never names the country. nil, which a
// purchase reads as no signal, when the address has no country (an unknown
// place, or a code that is no country, as IsCountryCode judges it), and when
// pro.yml configures no price tiers, so that a process without the tiers never
// records the default tier for everyone. A name too long for the column
// (connectionPriceTierMaxLength) is no signal either, rather than a failed
// connect.
func ConnectionPriceTier(ipInfo *server.IpInfo) *string {
	if ipInfo == nil || len(Pro().priceTiers) == 0 {
		return nil
	}
	countryCode := NormalizeCountryCode(ipInfo.CountryCode)
	if !IsCountryCode(countryCode) {
		return nil
	}
	name := Pro().PriceTierForCountry(countryCode).Name
	if connectionPriceTierMaxLength < len(name) {
		return nil
	}
	return &name
}

// network_client.price_tier is varchar(32)
const connectionPriceTierMaxLength = 32

// RecordConnectionAddress records the address facts of a live connection whose
// client began providing after it connected, from the address its transport
// holds in memory, so that it can be located (controller.RecordConnectionAddress)
// and found without reconnecting. recorded is false for a row that is no
// longer connected, which is left as it is.
func RecordConnectionAddress(
	ctx context.Context,
	connectionId server.Id,
	clientAddress string,
	ipFamilyIntent int,
) (recorded bool, returnErr error) {
	clientIp, _, err := server.SplitClientAddress(clientAddress)
	if err != nil {
		return false, err
	}
	addressHash, err := server.ClientIpHash(clientIp)
	if err != nil {
		return false, err
	}
	// ClientIpHash parsed the ip above
	addr := netip.MustParseAddr(clientIp)
	expectedLatencyMillis := 0
	if ipInfo, err := server.GetIpInfo(addr); err == nil {
		expectedLatencyMillis = connectionExpectedLatencyMillis(ipInfo)
	}

	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_client_connection
				SET
					client_address_hash = $2,
					ip_version = $3,
					ip_family_intent = $4,
					expected_latency_ms = $5
				WHERE
					connection_id = $1 AND
					connected
			`,
			connectionId,
			addressHash[:],
			server.IpVersionForAddr(addr),
			normalizeIpFamilyIntent(ipFamilyIntent),
			expectedLatencyMillis,
		))
		recorded = tag.RowsAffected() == 1
	}, server.TxReadCommitted)
	return
}

// Deletes connection rows that closed, with deleteSql and its args, then the
// location, latency and speed rows of those of connectionIds, the connections
// it may delete, that no longer have a row, and returns how many connection
// rows it deleted. A connection leaves no row once it closes (owner,
// 2026-12-10): a disconnect, a handler's reconcile and handler expiry each
// delete the row where they used to mark it closed.
//
// One round trip, each statement in its own snapshot (read committed): the
// dependent deletes run after the connection's delete, which waits for a
// location write holding the row (SetConnectionLocation reads it under a share
// lock), so they see that write's row, and a later write finds no connection.
// A connection deleteSql kept, as a row whose handler came back, keeps its
// dependents.
func deleteClosedConnectionsInTx(
	ctx context.Context,
	tx server.PgTx,
	deleteSql string,
	deleteArgs []any,
	connectionIds []server.Id,
) (deletedCount int64) {
	server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
		batch.Queue(deleteSql, deleteArgs...)
		for _, table := range []string{"network_client_location", "network_client_latency", "network_client_speed"} {
			batch.Queue(
				`DELETE FROM `+table+` WHERE connection_id = ANY($1::uuid[]) AND NOT EXISTS (
					SELECT 1 FROM network_client_connection
					WHERE network_client_connection.connection_id = `+table+`.connection_id
				)`,
				connectionIds,
			)
		}
	}, func(results server.PgBatchResults) {
		tag := server.RaisePgResult(results.Exec())
		deletedCount = tag.RowsAffected()
		for range 3 {
			server.RaisePgResult(results.Exec())
		}
	})
	return
}

// ClearConnectionAddress removes the address facts of a connection whose
// client stopped providing, and its location row, in one transaction. The
// update takes the row's lock first, so a location write that raced it finds
// no address and writes nothing (SetConnectionLocation).
func ClearConnectionAddress(ctx context.Context, connectionId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_client_connection
				SET
					client_address_hash = NULL,
					ip_version = 0,
					ip_family_intent = 0,
					expected_latency_ms = 0
				WHERE connection_id = $1
			`,
			connectionId,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM network_client_location WHERE connection_id = $1`,
			connectionId,
		))
	}, server.TxReadCommitted)
}
