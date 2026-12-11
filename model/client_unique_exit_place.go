package model

// The rewrite of the unique-exit rows that kept a device's caller's country
// (server unique_exit_place_schema.go; owner, 2026-12-10: a client that does
// not provide keeps no location). Until 2026-12-11 a device that asked best
// available had it kept as the country best-available discovery drew its
// caller from first, a single country location_id, the same as a device that
// picked that country, and the row kept it until the device's next set. The
// rewrite makes every such row best available, so no row keeps a caller's
// country (owner decision 25, 2026-12-11). A row whose live exit names a
// country with a location is placed by its exit's country
// (proxy_unique_exit.specs_in_exit_country), which the device reads, rotates
// in and sets against as it did the kept country until its next set rewrites
// the row (client_unique_exit_model.go clientExitKeptSpecs): a device that
// picked the kept country keeps its exit's, the kept one or another. Any
// other row is best available alone, as a new row is.
//
// It reads and writes the rows with SQL of its own, so it does not depend on
// how the api reads them.

import (
	"context"
	"encoding/json"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The most rows one batch of ReplaceKeptExitCountries reads.
const replaceKeptExitCountriesBatchSize = 1000

// ReplaceKeptExitCountries rewrites every device's unique-exit row that kept a
// single country as what its exit is drawn from to best available: placed by
// its exit's country when its live exit names a country with a location, the
// kept country or another, and best available alone otherwise, as a new row
// is: without a live exit, which nothing reads before the device's next set,
// or with one whose assignment names no such country. A device that picked
// the country is rewritten alike, as the rows cannot be told apart, and is
// served its exit's country (owner decision 25, 2026-12-11: accepted). Which
// applies is decided as each row is written, from its live exit then, so a
// run leaves no row that kept a caller's country: a row whose exit went since
// it was read is best available alone. The log counts the rows placed by
// their exit's country, those placed by an exit in another country than the
// kept one, those best available alone, and those whose device set its exit
// again during the run, which keep what this release wrote. A hosted proxy's
// row is the customer's pick, never a caller's, and is left as it is, as is a
// city or a region, which best available never kept.
//
// Run after the deploy, when no service of the release before runs: that
// release reads best available as its caller's country or the US, so it would
// move a rewritten row's exit (`bringyourctl db replace-kept-places`).
// Idempotent and resumable: the rows are read once in key order, in bounded
// batches, and each is rewritten only if it still keeps what was read.
// Returns how many rows it rewrote.
func ReplaceKeptExitCountries(ctx context.Context) (replacedCount int64) {
	countryCodes := map[server.Id]string{}
	// the countries an exit places a row by: those with a location
	placeCountryCodes := []string{}
	for countryCode, locationId := range countryCodeLocationIds() {
		countryCodes[locationId] = countryCode
		placeCountryCodes = append(placeCountryCodes, countryCode)
	}
	bestAvailableJson, err := json.Marshal([]*ProviderSpec{{BestAvailable: true}})
	server.Raise(err)
	// the rows placed by their exit's country, those of them placed by an
	// exit in another country than the kept one, and the rows whose device
	// set its exit again since they were read
	placedCount := int64(0)
	elsewhereCount := int64(0)
	changedCount := int64(0)
	lastClientId := server.Id{}
	for {
		type keptRow struct {
			clientId  server.Id
			specsJson string
		}
		rows := []keptRow{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT
						config.proxy_client_id,
						config.specs_json
					FROM proxy_unique_exit AS config
					WHERE
						$1 < config.proxy_client_id AND
						NOT config.specs_in_exit_country AND
						config.specs_json LIKE '[{"location_id":%' AND
						NOT EXISTS (SELECT 1 FROM proxy_device_config WHERE client_id = config.proxy_client_id) AND
						NOT EXISTS (SELECT 1 FROM proxy_client WHERE client_id = config.proxy_client_id)
					ORDER BY config.proxy_client_id
					LIMIT $2
				`,
				lastClientId,
				replaceKeptExitCountriesBatchSize,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row keptRow
					server.Raise(result.Scan(&row.clientId, &row.specsJson))
					rows = append(rows, row)
				}
			})
		})
		if len(rows) == 0 {
			break
		}
		lastClientId = rows[len(rows)-1].clientId

		batchCount := int64(0)
		batchPlacedCount := int64(0)
		batchElsewhereCount := int64(0)
		batchChangedCount := int64(0)
		server.Tx(ctx, func(tx server.PgTx) {
			// the tx is retried on transient errors: count only the attempt
			// that commits
			batchCount = 0
			batchPlacedCount = 0
			batchElsewhereCount = 0
			batchChangedCount = 0
			for _, row := range rows {
				specs := []*ProviderSpec{}
				if err := json.Unmarshal([]byte(row.specsJson), &specs); err != nil || len(specs) != 1 || specs[0] == nil {
					continue
				}
				spec := specs[0]
				if spec.LocationId == nil || spec.LocationGroupId != nil || spec.ClientId != nil || spec.BestAvailable {
					continue
				}
				countryCode, ok := countryCodes[*spec.LocationId]
				if !ok {
					// a region or a city, which best available never kept
					continue
				}
				// the live exit as the row is written decides: placed by its
				// country when that has a location, best available alone
				// otherwise
				rewritten := false
				placed := false
				var exitCountryCode *string
				result, err := tx.Query(
					ctx,
					`
						WITH live AS (
							SELECT lower(trim(country_code)) AS country_code
							FROM proxy_exit_assignment
							WHERE
								proxy_client_id = $1 AND
								state IN ('pending', 'active', 'replacing')
						)
						UPDATE proxy_unique_exit AS config
						SET
							specs_json = $3,
							specs_in_exit_country = EXISTS (
								SELECT 1 FROM live WHERE live.country_code = ANY($4::text[])
							)
						WHERE
							config.proxy_client_id = $1 AND
							config.specs_json = $2 AND
							NOT config.specs_in_exit_country
						RETURNING
							config.specs_in_exit_country,
							(SELECT live.country_code FROM live)
					`,
					row.clientId,
					row.specsJson,
					string(bestAvailableJson),
					placeCountryCodes,
				)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						server.Raise(result.Scan(&placed, &exitCountryCode))
						rewritten = true
					}
				})
				switch {
				case !rewritten:
					// the device set its exit since the read: the row keeps
					// what this release wrote
					batchChangedCount += 1
				case placed:
					batchCount += 1
					batchPlacedCount += 1
					if exitCountryCode == nil || *exitCountryCode != countryCode {
						batchElsewhereCount += 1
					}
				default:
					batchCount += 1
				}
			}
		}, server.TxReadCommitted)
		replacedCount += batchCount
		placedCount += batchPlacedCount
		elsewhereCount += batchElsewhereCount
		changedCount += batchChangedCount
	}
	if 0 < replacedCount || 0 < changedCount {
		glog.Infof(
			"[upe]replaced the kept countries of %d device exits: %d placed by their exit's country, %d of them by an exit in another country than the kept one, and %d best available alone; %d set again by their device during the run\n",
			replacedCount,
			placedCount,
			elsewhereCount,
			replacedCount-placedCount,
			changedCount,
		)
	}
	return
}
