// A derivation that withdraws a provider's derived location, or moves it to
// another place, lists the provider's live connections again.
//
// A connection is located once, as it connects or starts to provide
// (controller.SetConnectionLocation): at its derived place, a fresh egress
// probe, or the lookup of its control address (connect/GEOMAP.md §6). The
// derived row is replaced whole by every derivation (ReplaceDerivedLocations),
// but a listing taken from it used to stay where the row had put it until the
// provider reconnected, which for a provider that stays connected is days: a
// place the derivation no longer stood behind went on answering for the
// provider. The derive job now lists the connections of every provider whose
// row it withdrew or moved again, as a connect would list them
// (controller.RelistConnectionsAfterDerivation); this file holds its reads and
// its write.
package model

import (
	"context"

	"github.com/urnetwork/server/v2026"
)

// One live connection of a provider as a relisting reads it: where it is
// listed, and the lookup it was located from.
type ConnectionListing struct {
	ConnectionId server.Id
	ClientId     server.Id
	// the listed city column: a city id, or the coarsest id of a coarser place
	// (connectionListingLocationIdsInTx)
	CityLocationId server.Id
	// the lookup of the connection's address, stored as its genesis
	GenesisLocationId server.Id
}

// The live connections of the clients that store the lookup they were located
// from: those a connect listed at a derived place or at the lookup. Only a
// connection whose row records its address is listed, as SetConnectionLocation
// lists one. A connection a probe listed stores no genesis (the probe is its
// genesis, GEOMAP §5.1) and is not returned; RelocateConnectionsToProbedEgress
// keeps it at its probe's country.
func GetLiveConnectionListings(ctx context.Context, clientIds []server.Id) []*ConnectionListing {
	listings := []*ConnectionListing{}
	if len(clientIds) == 0 {
		return listings
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				network_client_location.connection_id,
				network_client_connection.client_id,
				network_client_location.city_location_id,
				network_client_location.genesis_location_id
			FROM network_client_connection
			INNER JOIN network_client_location ON
				network_client_location.connection_id = network_client_connection.connection_id
			WHERE
				network_client_connection.client_id = ANY($1) AND
				network_client_connection.connected = true AND
				network_client_connection.client_address_hash IS NOT NULL AND
				network_client_location.genesis_location_id IS NOT NULL
			ORDER BY network_client_location.connection_id
			`,
			clientIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				listing := &ConnectionListing{}
				server.Raise(result.Scan(
					&listing.ConnectionId,
					&listing.ClientId,
					&listing.CityLocationId,
					&listing.GenesisLocationId,
				))
				listings = append(listings, listing)
			}
		})
	})
	return listings
}

// Lists one connection at a location row: the row's city, region and country
// ids (connectionListingLocationIdsInTx). With keepGenesis the lookup and its
// radius stay beside the listing, as a derived or a lookup listing stores
// them; without, both are cleared, as a probed listing stores them, so the
// derive phase reads that connection's genesis from the probe. Only the
// location columns change; the classification of its address stays, the
// subscriber mark among it (placeOnlyLocationWriteTokens).
//
// The write applies only while the connection is still live and listed as
// `listing` read it, under the row's lock: a connection that a connect located
// again, that stopped providing, or that disconnected since the read is left
// as it is, since what it holds is newer than the relisting's read. A listing
// already at the row's place is left as it is too. Returns whether the row
// changed.
func RelistConnection(ctx context.Context, listing *ConnectionListing, locationId server.Id, keepGenesis bool) (relisted bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		// reset in case the tx is retried on a transient error
		relisted = false
		cityLocationId, regionLocationId, countryLocationId := connectionListingLocationIdsInTx(ctx, tx, locationId)
		if countryLocationId == nil {
			return
		}
		tokens := newPlaceOnlyLocationWriteTokens()
		tag, err := tx.Exec(
			ctx,
			`
			WITH listed AS (
				SELECT network_client_location.connection_id
				FROM network_client_connection
				INNER JOIN network_client_location ON
					network_client_location.connection_id = network_client_connection.connection_id
				WHERE
					network_client_location.connection_id = $1 AND
					network_client_connection.connected = true AND
					network_client_connection.client_address_hash IS NOT NULL AND
					network_client_location.city_location_id = $2 AND
					network_client_location.genesis_location_id = $3 AND
					(
						network_client_location.city_location_id,
						network_client_location.region_location_id,
						network_client_location.country_location_id
					) IS DISTINCT FROM ($4::uuid, $5::uuid, $6::uuid)
				FOR UPDATE OF network_client_location
			)
			UPDATE network_client_location
			SET
				city_location_id = $4,
				region_location_id = $5,
				country_location_id = $6,
				real_country_location_id = CASE WHEN network_client_location.country_location_id = $6 THEN network_client_location.real_country_location_id END,
				genesis_location_id = CASE WHEN $7 THEN network_client_location.genesis_location_id END,
				accuracy_km = CASE WHEN $7 THEN network_client_location.accuracy_km END,
				arin_quality_write_token = $8,
				arin_old_quality_write_token = $9
			FROM listed
			WHERE network_client_location.connection_id = listed.connection_id
			`,
			listing.ConnectionId,
			listing.CityLocationId,
			listing.GenesisLocationId,
			cityLocationId,
			regionLocationId,
			countryLocationId,
			keepGenesis,
			tokens.latest,
			tokens.old,
		)
		server.Raise(err)
		relisted = 0 < tag.RowsAffected()
	})
	return relisted
}

// The derived rows of the providers, keyed by client id; a provider without
// one is absent.
func GetProviderDerivedLocations(ctx context.Context, clientIds []server.Id) map[server.Id]*DerivedLocation {
	derivedLocations := map[server.Id]*DerivedLocation{}
	if len(clientIds) == 0 {
		return derivedLocations
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT `+derivedLocationSelect+`
			FROM derived_location
			LEFT JOIN location AS country ON country.location_id = derived_location.country_location_id
			WHERE derived_location.node_kind = $1 AND derived_location.node_id = ANY($2)
			`,
			DerivedLocationNodeKindProvider,
			clientIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				derivedLocation := scanDerivedLocation(result)
				derivedLocations[derivedLocation.NodeId] = derivedLocation
			}
		})
	})
	return derivedLocations
}
