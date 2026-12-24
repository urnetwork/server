package model

// The rewrite of the unique-exit rows that kept a device's caller's country
// (server unique_exit_place_schema.go; owner, 2026-12-10: a client that does
// not provide keeps no location). Until 2026-12-11 a device that asked best
// available had it kept as the country best-available discovery drew its
// caller from first, a single country location_id, the same as a device that
// picked that country, and the row kept it until the device's next set. The
// rows cannot be told apart, so the rewrite takes only a country that says
// more than the row's exit does (owner decision 27, 2026-12-11):
//   - a row whose live exit is in the kept country is left as it is: the
//     country is then its exit's own, a provider's place, and the device
//     reads, rotates and sets it as before, a pick or not, until its next set
//     rewrites the row;
//   - any other row, whose live exit is in another country or names none, or
//     which has no live exit, becomes plain best available, as a new row is.
//     A device sends its destination again with every connect (the sdk's
//     Unique IP starts each connect with a set), so its next set restores a
//     pick: a picked country draws an exit there, and best available keeps
//     its exit or draws in its caller's country, as any best available does.
//
// The first version of this rewrite placed a row by its exit's country
// (proxy_unique_exit.specs_in_exit_country). This one marks no row; the
// readers still read a row that version marked by its exit's country
// (client_unique_exit_model.go clientExitKeptSpecs), until its next set.
//
// It reads and writes the rows with SQL of its own, so it does not depend on
// how the api reads them.

import (
	"context"
	"encoding/json"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The most rows one batch of ReplaceKeptExitCountries reads.
const replaceKeptExitCountriesBatchSize = 1000

// ReplaceKeptExitCountries rewrites every device's unique-exit row that kept a
// single country as what its exit is drawn from to plain best available,
// unless its live exit is in that country: a row whose live exit is in
// another country or names none, and a row without a live exit, which nothing
// reads before the device's next set. A row whose live exit is in the kept
// country is left as it is, a pick or not, as the country then says nothing
// beyond its exit's own (owner decision 27, 2026-12-11). A device sends its
// destination again with every connect, so its next set restores a pick the
// rewrite took. Which applies is decided as each row is written, from its
// live exit then. The log counts the rows rewritten, those of them without a
// live exit, the rows left in their exit's country, and those whose device
// set its exit again during the run, which keep what it wrote. A hosted
// proxy's row is the customer's pick, never a caller's, and is left as it is,
// as is a city or a region, which best available never kept.
//
// Run after the deploy, when no service of the release before runs: that
// release reads best available as its caller's country or the US, so it would
// move a rewritten row's exit (`bringyourctl db replace-kept-places`).
// Idempotent and resumable: the rows are read in key order, in bounded
// batches, and each is rewritten only if it still keeps what was read. A row
// left in its exit's country is read again by the next run, which rewrites it
// once its exit has gone or moved to another country. Returns how many rows
// it rewrote.
func ReplaceKeptExitCountries(ctx context.Context) (replacedCount int64) {
	countryCodes := map[server.Id]string{}
	for countryCode, locationId := range countryCodeLocationIds() {
		countryCodes[locationId] = countryCode
	}
	bestAvailableJson, err := json.Marshal([]*ProviderSpec{{BestAvailable: true}})
	server.Raise(err)
	// the rows rewritten without a live exit, the rows left in their exit's
	// country, and the rows whose device set its exit again since they were
	// read
	noExitCount := int64(0)
	leftCount := int64(0)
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
		batchNoExitCount := int64(0)
		batchLeftCount := int64(0)
		batchChangedCount := int64(0)
		server.Tx(ctx, func(tx server.PgTx) {
			// the tx is retried on transient errors: count only the attempt
			// that commits
			batchCount = 0
			batchNoExitCount = 0
			batchLeftCount = 0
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
				// the live exit as the row is written decides: in the kept
				// country the row is left as it is, else it becomes best
				// available
				rewritten := false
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
						SET specs_json = $3
						WHERE
							config.proxy_client_id = $1 AND
							config.specs_json = $2 AND
							NOT config.specs_in_exit_country AND
							NOT EXISTS (SELECT 1 FROM live WHERE live.country_code = $4)
						RETURNING (SELECT live.country_code FROM live)
					`,
					row.clientId,
					row.specsJson,
					string(bestAvailableJson),
					countryCode,
				)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						server.Raise(result.Scan(&exitCountryCode))
						rewritten = true
					}
				})
				if rewritten {
					batchCount += 1
					if exitCountryCode == nil {
						batchNoExitCount += 1
					}
					continue
				}
				// not rewritten: its live exit is in the kept country, or its
				// device set its exit since the read
				unchanged := false
				result, err = tx.Query(
					ctx,
					`
						SELECT 1
						FROM proxy_unique_exit
						WHERE
							proxy_client_id = $1 AND
							specs_json = $2 AND
							NOT specs_in_exit_country
					`,
					row.clientId,
					row.specsJson,
				)
				server.WithPgResult(result, err, func() {
					unchanged = result.Next()
				})
				if unchanged {
					batchLeftCount += 1
				} else {
					batchChangedCount += 1
				}
			}
		}, server.TxReadCommitted)
		replacedCount += batchCount
		noExitCount += batchNoExitCount
		leftCount += batchLeftCount
		changedCount += batchChangedCount
	}
	if 0 < replacedCount || 0 < leftCount || 0 < changedCount {
		glog.Infof(
			"[upe]replaced the kept countries of %d device exits with best available, %d of them without a live exit; left %d whose live exit is in the kept country; %d set again by their device during the run\n",
			replacedCount,
			noExitCount,
			leftCount,
			changedCount,
		)
	}
	return
}
