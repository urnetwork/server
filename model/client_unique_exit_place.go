package model

// The rewrite of the unique-exit rows that kept a device's caller's country
// (server unique_exit_place_schema.go; owner, 2026-12-10: a client that does
// not provide keeps no location). Until 2026-12-11 a device that asked best
// available had it kept as the country best-available discovery drew its
// caller from first, a single country location_id, the same as a device that
// picked that country, and the row kept it until the device's next set. The
// rewrite makes every such row best available, placed by its exit's country
// (proxy_unique_exit.specs_in_exit_country), which the device reads, rotates
// in and sets against as it did the kept country until its next set rewrites
// the row (client_unique_exit_model.go clientExitKeptSpecs). A row whose
// live exit is in another country than the kept one is placed by its exit's
// country too, so no row keeps a caller's country (owner decision 25,
// 2026-12-11): a device that picked the kept country keeps its exit's.
//
// It reads and writes the rows with SQL of its own, so it does not depend on
// how the api reads them.

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The most rows one batch of ReplaceKeptExitCountries reads.
const replaceKeptExitCountriesBatchSize = 1000

// ReplaceKeptExitCountries rewrites every device's unique-exit row that kept a
// single country as what its exit is drawn from to best available: a row
// with a live exit is placed by its exit's country, the kept country or
// another; a row without a live exit, which nothing reads before the device's
// next set, is best available alone. A device that picked the country is
// rewritten alike, as the rows cannot be told apart, and is served its
// exit's country: the kept one, or for an exit elsewhere the exit's (owner
// decision 25, 2026-12-11: accepted), whose rows the log counts. A row whose
// live exit's assignment names no country with a location is left as it is
// and counted in the log: it cannot be placed by its exit. A hosted proxy's
// row is the customer's pick, never a caller's, and is left as it is.
//
// Run after the deploy, when no service of the release before runs: that
// release reads best available as its caller's country or the US, so it would
// move a rewritten row's exit (`bringyourctl db replace-kept-places`).
// Idempotent and resumable: the rows are read once in key order, in bounded
// batches, and each is rewritten only if it still keeps what was read.
// Returns how many rows it rewrote.
func ReplaceKeptExitCountries(ctx context.Context) (replacedCount int64) {
	countryLocationIds := countryCodeLocationIds()
	countryCodes := map[server.Id]string{}
	for countryCode, locationId := range countryLocationIds {
		countryCodes[locationId] = countryCode
	}
	bestAvailableJson, err := json.Marshal([]*ProviderSpec{{BestAvailable: true}})
	server.Raise(err)
	// the rows placed by an exit in another country than the kept one
	elsewhereCount := int64(0)
	leftCount := 0
	lastClientId := server.Id{}
	for {
		type keptRow struct {
			clientId  server.Id
			specsJson string
			// the live exit's, nil without one
			exitCountryCode *string
		}
		rows := []keptRow{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT
						config.proxy_client_id,
						config.specs_json,
						assignment.country_code
					FROM proxy_unique_exit AS config
					LEFT JOIN proxy_exit_assignment AS assignment ON
						assignment.proxy_client_id = config.proxy_client_id AND
						assignment.state IN ('pending', 'active', 'replacing')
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
					server.Raise(result.Scan(&row.clientId, &row.specsJson, &row.exitCountryCode))
					rows = append(rows, row)
				}
			})
		})
		if len(rows) == 0 {
			break
		}
		lastClientId = rows[len(rows)-1].clientId

		batchCount := int64(0)
		batchElsewhereCount := int64(0)
		batchLeftCount := 0
		server.Tx(ctx, func(tx server.PgTx) {
			// the tx is retried on transient errors: count only the attempt
			// that commits
			batchCount = 0
			batchElsewhereCount = 0
			batchLeftCount = 0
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
				exitCountryCode := ""
				if row.exitCountryCode != nil {
					exitCountryCode = strings.ToLower(strings.TrimSpace(*row.exitCountryCode))
				}
				_, exitPlaced := countryLocationIds[exitCountryCode]
				switch {
				case row.exitCountryCode == nil:
					tag := server.RaisePgResult(tx.Exec(
						ctx,
						`
							UPDATE proxy_unique_exit AS config
							SET specs_json = $3
							WHERE
								config.proxy_client_id = $1 AND
								config.specs_json = $2 AND
								NOT config.specs_in_exit_country AND
								NOT EXISTS (
									SELECT 1 FROM proxy_exit_assignment AS assignment
									WHERE
										assignment.proxy_client_id = config.proxy_client_id AND
										assignment.state IN ('pending', 'active', 'replacing')
								)
						`,
						row.clientId,
						row.specsJson,
						string(bestAvailableJson),
					))
					batchCount += tag.RowsAffected()
				case exitPlaced:
					// the kept country, or another the exit is in (owner
					// decision 25, 2026-12-11)
					tag := server.RaisePgResult(tx.Exec(
						ctx,
						`
							UPDATE proxy_unique_exit AS config
							SET
								specs_json = $3,
								specs_in_exit_country = true
							WHERE
								config.proxy_client_id = $1 AND
								config.specs_json = $2 AND
								NOT config.specs_in_exit_country AND
								EXISTS (
									SELECT 1 FROM proxy_exit_assignment AS assignment
									WHERE
										assignment.proxy_client_id = config.proxy_client_id AND
										assignment.state IN ('pending', 'active', 'replacing') AND
										lower(trim(assignment.country_code)) = $4
								)
						`,
						row.clientId,
						row.specsJson,
						string(bestAvailableJson),
						exitCountryCode,
					))
					batchCount += tag.RowsAffected()
					if exitCountryCode != countryCode {
						batchElsewhereCount += tag.RowsAffected()
					}
				default:
					// an exit whose assignment names no country with a
					// location, which cannot place the row
					batchLeftCount += 1
				}
			}
		}, server.TxReadCommitted)
		replacedCount += batchCount
		elsewhereCount += batchElsewhereCount
		leftCount += batchLeftCount
	}
	if 0 < replacedCount || 0 < leftCount {
		glog.Infof("[upe]replaced the kept countries of %d device exits, %d of them placed by an exit in another country than the kept one; left %d whose exit has no country with a location\n", replacedCount, elsewhereCount, leftCount)
	}
	return
}
