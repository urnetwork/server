// The real country of a provider (owner decisions 2026-12-30; FP2FIX.md, "The real
// country").
//
// A connection is listed where an address lookup places it. Its real country is the one
// that the provider's confirmed pings name instead: the verdicts with a country
// (provider_country_verdict.go), nothing else. It is set on the connection's location
// (network_client_location.real_country_location_id) while such a verdict acts for the
// country the connection is listed in, and is empty otherwise. One rule holds for every
// provider and every country.
//
// SetProviderRealCountries, a regular task, sets and clears the field. A connection that
// is opened between two runs has it from the first moment by the same rule
// (connectionRealCountryLocationIdInTx). The derivation bounds how many verdicts begin
// to act in one run, and makes a wave of them wait, so nothing here does.
//
// The rollup is the one place that lists a provider in its real country
// (clientLocationReliability.Values), so the search, the lists and the counts read it as
// they read any country. What must not follow a provider there reads its connection's
// country (connectionCountryLocationIdSql): the ping check, which would see its own
// move, and the points.
package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// The country of the provider's connection from its rollup row: the listed one, or the
// one kept beside it where the rollup lists the provider in its real country. An older
// release writes the listed one alone.
func connectionCountryLocationIdSql(rollup string) string {
	return fmt.Sprintf(`COALESCE(%[1]s.connection_country_location_id, %[1]s.country_location_id)`, rollup)
}

// Whether an exit with an address in the country shows the country its provider is listed
// in, from the provider's rollup row and that row's country: false only for a real country
// that is another one than the address's.
func exitShowsListedCountrySql(rollup string, rollupCountry string, addressCountryCode string) string {
	return fmt.Sprintf(`(%s.connection_country_location_id IS NULL OR lower(%s.country_code) = %s)`, rollup, rollupCountry, addressCountryCode)
}

// What one run of the task did, in providers.
type ProviderRealCountryChanges struct {
	// those that have a real country now
	Located int
	Set     int
	Cleared int
}

// Sets the real country of every live connection for which a verdict names one, and
// clears it where none does any more. The regular task's
// (taskworker/work/provider_real_country_work.go). One statement writes all connections
// of a provider, with fresh write tokens: a write without them clears the facts of the
// connection's address (placeOnlyLocationWriteTokens).
func SetProviderRealCountries(ctx context.Context) *ProviderRealCountryChanges {
	countryCodes := []string{}
	countryLocationIds := []server.Id{}
	// turned off, no verdict names a country
	if 0 < ProviderCountryVerdictsPerRound() {
		for countryCode, countryLocationId := range countryCodeLocationIds() {
			countryCodes = append(countryCodes, countryCode)
			countryLocationIds = append(countryLocationIds, countryLocationId)
		}
	}
	changes := &ProviderRealCountryChanges{}
	server.Tx(ctx, func(tx server.PgTx) {
		*changes = ProviderRealCountryChanges{}
		tokens := newPlaceOnlyLocationWriteTokens()
		setClientIds := map[server.Id]bool{}
		clearedClientIds := map[server.Id]bool{}
		result, err := tx.Query(
			ctx,
			`
			WITH verdict AS (
				SELECT
					provider_country_verdict.client_id,
					provider_country_verdict.listed_country_code,
					country.location_id
				FROM provider_country_verdict
				INNER JOIN unnest($1::text[], $2::uuid[]) AS country(country_code, location_id) ON
					country.country_code = provider_country_verdict.measured_country_code
				WHERE
					provider_country_verdict.measured_country_code <> '' AND
					provider_country_verdict.expire_time > $3
			),
			differing AS (
				SELECT network_client_location.connection_id, verdict.location_id
				FROM network_client_location
				INNER JOIN network_client_connection ON
					network_client_connection.connection_id = network_client_location.connection_id AND
					network_client_connection.connected AND
					network_client_connection.client_address_hash IS NOT NULL
				LEFT JOIN location AS listed ON listed.location_id = network_client_location.country_location_id
				LEFT JOIN verdict ON
					verdict.client_id = network_client_location.client_id AND
					verdict.listed_country_code = lower(listed.country_code)
				WHERE
					(
						network_client_location.real_country_location_id IS NOT NULL OR
						network_client_location.client_id = ANY(ARRAY(SELECT client_id FROM verdict))
					) AND
					network_client_location.real_country_location_id IS DISTINCT FROM verdict.location_id
				ORDER BY network_client_location.connection_id
				FOR UPDATE OF network_client_location
			)
			UPDATE network_client_location
			SET
				real_country_location_id = differing.location_id,
				arin_quality_write_token = $4,
				arin_old_quality_write_token = $5
			FROM differing
			WHERE network_client_location.connection_id = differing.connection_id
			RETURNING network_client_location.client_id, network_client_location.real_country_location_id IS NOT NULL
			`,
			countryCodes,
			countryLocationIds,
			server.NowUtc().UTC(),
			tokens.latest,
			tokens.old,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				var set bool
				server.Raise(result.Scan(&clientId, &set))
				if set {
					setClientIds[clientId] = true
				} else {
					clearedClientIds[clientId] = true
				}
			}
		})
		changes.Set, changes.Cleared = len(setClientIds), len(clearedClientIds)
		server.Raise(tx.QueryRow(
			ctx,
			`
			SELECT count(DISTINCT network_client_location.client_id)
			FROM network_client_location
			INNER JOIN network_client_connection ON
				network_client_connection.connection_id = network_client_location.connection_id AND
				network_client_connection.connected
			WHERE network_client_location.real_country_location_id IS NOT NULL
			`,
		).Scan(&changes.Located))
	})
	return changes
}

// The real country of a new connection of the client listed in the country, nil for none.
func connectionRealCountryLocationIdInTx(ctx context.Context, tx server.PgTx, clientId server.Id, countryLocationId server.Id) *server.Id {
	var countryCode string
	err := tx.QueryRow(
		ctx,
		`
		SELECT verdict.measured_country_code
		FROM provider_country_verdict AS verdict
		INNER JOIN location AS listed ON
			listed.location_id = $2 AND
			lower(listed.country_code) = verdict.listed_country_code
		WHERE
			verdict.client_id = $1 AND
			verdict.measured_country_code <> '' AND
			verdict.expire_time > $3
		`,
		clientId,
		countryLocationId,
		server.NowUtc().UTC(),
	).Scan(&countryCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	server.Raise(err)
	if ProviderCountryVerdictsPerRound() <= 0 {
		return nil
	}
	if realCountryLocationId, ok := countryCodeLocationIds()[countryCode]; ok {
		return &realCountryLocationId
	}
	return nil
}
