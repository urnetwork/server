// A probe that places a provider's exit in another country than its live
// connections are listed in re-locates those listings.
//
// A connection is located once, as it connects or starts to provide
// (SetConnectionLocation): its derived place, a fresh egress probe, or the
// lookup of its control address. A probe that lands after that, the common
// case for a provider probed about every four hours, used to change the
// provider's probe row only, so a connection listed in one country kept being
// answered for that country while its traffic left from another until it
// reconnected (owner decision 2026-12-18, (a)). The probe is where user
// traffic exits, and SetConnectionLocation already lists a connection at a
// fresh probe in another country than its lookup (probedLocationPreferred);
// this applies the same rule to the connections that are already live.
package model

import (
	"context"
	"strings"

	"github.com/urnetwork/server/v2026"
)

// The listing columns network_client_location stores for a location row: its
// city, region and country ids, each falling back to the coarser one when the
// row has none.
//
// network_client_location requires city_location_id and region_location_id
// NOT NULL. A GeoLite2 lookup or a probe of a datacenter, mobile or VPN exit
// often resolves to its region or country only, and an insert of the NULL
// city once panicked inside the announce goroutine
// (connect/transport_announce.go), tearing the connection down after auth and,
// since the panic came before the disconnect cleanup was registered,
// orphaning its row as connected. So a country-only location stores its
// country id for the city and region too, which keeps the provider locatable
// at country level. countryLocationId is nil when the row is absent or names
// no country, which the caller refuses cleanly.
func connectionListingLocationIdsInTx(
	ctx context.Context,
	tx server.PgTx,
	locationId server.Id,
) (cityLocationId *server.Id, regionLocationId *server.Id, countryLocationId *server.Id) {
	result, err := tx.Query(
		ctx,
		`
            SELECT
                location.city_location_id,
                location.region_location_id,
                location.country_location_id
            FROM location
            WHERE location_id = $1
        `,
		locationId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(
				&cityLocationId,
				&regionLocationId,
				&countryLocationId,
			))
		}
	})
	if countryLocationId == nil {
		return nil, nil, nil
	}
	if cityLocationId == nil {
		cityLocationId = countryLocationId
	}
	if regionLocationId == nil {
		regionLocationId = countryLocationId
	}
	return
}

// The fresh write tokens of an UPDATE that changes only where a connection is
// listed. The guards of network_client_location (db_subscriber_quality.go,
// db_arindb_canary.go) clear the subscriber mark, and the old database's
// facts, on every write without a fresh token, since they cannot tell a writer
// that knows the facts from an older one. The facts were read from the
// connection's own address, which it keeps while it is connected, and
// SetConnectionLocation stores the same facts whatever place it lists the
// connection at, so a new place does not change them. The tokens keep what the
// row holds under its lock: a row without the mark stays without it.
//
// The mark says nothing about the address the traffic leaves from. After a
// probe in another country that is another address, which is not judged here
// nor when the connection connects again.
type placeOnlyLocationWriteTokens struct {
	latest server.Id
	old    server.Id
}

// Made for each attempt of a transaction: the guards take a repeated token for
// an old one.
func newPlaceOnlyLocationWriteTokens() placeOnlyLocationWriteTokens {
	return placeOnlyLocationWriteTokens{
		latest: server.NewId(),
		old:    server.NewId(),
	}
}

// One live connection a probe moved to its exit's country.
type ConnectionRelocation struct {
	ConnectionId server.Id
	// lower case; "" when the listing named no country the location table
	// knows
	FromCountryCode string
	// the probe's country, lower case
	ToCountryCode string
}

// The probe a relocation followed, and the connections it moved, none when
// every live listing already names its country.
type ProbedEgressRelocation struct {
	Probe       *ProviderEgressLocation
	Relocations []*ConnectionRelocation
}

// Whether the probe flipped the provider's country within a day of the probe
// before it (probeverdict: suspect, unstable). Owner decision (b), whether to
// leave such providers out of country lookups, is judged on how many of the
// relocations are unstable ones.
func (self *ProviderEgressLocation) Unstable() bool {
	return self.Verdict == "suspect" && self.VerdictReason == "unstable"
}

// Lists each live connection of the client at its fresh egress probe's place
// when the connection is listed in another country than the probe observed
// its exit in. Only a connection whose row records its address is listed
// (network_client_connection_address.go), as SetConnectionLocation lists one,
// and only its location columns change: the place the probe stored, with no
// genesis and no accuracy radius, as SetConnectionLocation stores a probed
// place, so the derive phase reads its genesis from the probe (connect/
// GEOMAP.md §5.1); the ARIN facts of its control address stay, the subscriber
// mark among them (placeOnlyLocationWriteTokens). A listing in
// the probe's country is left as it is, whatever its city: a probe corrects
// the country, and never coarsens a finer place in the same one
// (probedLocationPreferred). The real country it had was found for the country it
// leaves, so it goes too, until the pings contradict the new one
// (provider_real_country.go). The reliability rollup and the score export
// carry the new place to every reader on their next passes.
//
// Returns nil when the client has no fresh probe, or the probe's place names
// no country.
func RelocateConnectionsToProbedEgress(ctx context.Context, clientId server.Id) *ProbedEgressRelocation {
	probe := GetFreshProviderEgressLocation(ctx, clientId, ProviderEgressLocationMaxAge)
	if probe == nil {
		return nil
	}
	toCountryCode := strings.ToLower(strings.TrimSpace(probe.CountryCode))
	var relocation *ProbedEgressRelocation
	server.Tx(ctx, func(tx server.PgTx) {
		// reset in case the tx is retried on a transient error
		relocation = nil
		cityLocationId, regionLocationId, countryLocationId := connectionListingLocationIdsInTx(ctx, tx, probe.LocationId)
		if countryLocationId == nil {
			return
		}
		relocation = &ProbedEgressRelocation{
			Probe:       probe,
			Relocations: []*ConnectionRelocation{},
		}
		tokens := newPlaceOnlyLocationWriteTokens()
		// the rows are locked before the write, so a listing a concurrent
		// SetConnectionLocation writes is read again under the lock, and a
		// row ClearConnectionAddress deletes is not written
		result, err := tx.Query(
			ctx,
			`
			WITH moved AS (
				SELECT
					network_client_location.connection_id,
					network_client_location.country_location_id AS from_country_location_id
				FROM network_client_connection
				INNER JOIN network_client_location ON
					network_client_location.connection_id = network_client_connection.connection_id
				WHERE
					network_client_connection.client_id = $1 AND
					network_client_connection.connected = true AND
					network_client_connection.client_address_hash IS NOT NULL AND
					network_client_location.country_location_id IS DISTINCT FROM $4
				FOR UPDATE OF network_client_location
			)
			UPDATE network_client_location
			SET
				city_location_id = $2,
				region_location_id = $3,
				country_location_id = $4,
				genesis_location_id = NULL,
				accuracy_km = NULL,
				real_country_location_id = NULL,
				arin_quality_write_token = $5,
				arin_old_quality_write_token = $6
			FROM moved
			LEFT JOIN location AS from_country ON
				from_country.location_id = moved.from_country_location_id
			WHERE network_client_location.connection_id = moved.connection_id
			RETURNING
				network_client_location.connection_id,
				COALESCE(from_country.country_code, '')
			`,
			clientId,
			cityLocationId,
			regionLocationId,
			countryLocationId,
			tokens.latest,
			tokens.old,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				moved := &ConnectionRelocation{
					ToCountryCode: toCountryCode,
				}
				server.Raise(result.Scan(&moved.ConnectionId, &moved.FromCountryCode))
				moved.FromCountryCode = strings.ToLower(strings.TrimSpace(moved.FromCountryCode))
				relocation.Relocations = append(relocation.Relocations, moved)
			}
		})
	})
	return relocation
}
