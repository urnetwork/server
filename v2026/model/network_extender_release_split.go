package model

// The split of the gated tier's ledger (server extender_ledger_split_schema.go;
// owner, 2026-12-11): a client's rows keep no country, and a country's counts
// keep no client (network_extender_release_model.go), and the replacement of
// the rows the release before kept. Until 2026-12-11 a release kept its
// identity and its country together, and a block report its client and its
// country. A row the release before kept is counted by the release after as
// that release counted it, until it is replaced here: its country moves to a
// count of the split, once for each identity or network that holds the record
// in the window, and the row keeps none.
//
// The replacement reads and writes the rows with SQL of its own, so it does
// not depend on how the api counts them.

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The client window of the ledger, the policy's
// (connect.ExtenderReleaseClientWindow, 30 days, R3), the one window of the
// releases and their counts: an identity is counted for a record once in it,
// a country's count of a record lasts it, and both tables are cut by it
// (NetworkExtenderReleaseRetention).
const NetworkExtenderReleaseClientWindow = connect.ExtenderReleaseClientWindow

// The most identities, and the most block reports, one batch replaces.
const replaceKeptExtenderCountriesBatchSize = 500

// ReplaceKeptExtenderCountriesAfterTheMigration is the hourly replacement: it
// leaves the rows that keep a country while the release before may still run,
// within server.ReleaseBeforeWindow of the migration, as that release counts
// only them, and replaces them after. Returns how many release and block
// report rows it replaced.
func ReplaceKeptExtenderCountriesAfterTheMigration(ctx context.Context) (releaseCount int64, reportCount int64) {
	if server.ReleaseBeforeMayRun(ctx, server.ExtenderLedgerSplitSchemaVersion()) {
		return 0, 0
	}
	return ReplaceKeptExtenderCountries(ctx)
}

// ReplaceKeptExtenderCountries replaces every ledger row that keeps a client's
// country, the hourly sweep's after the release before, or at once after the
// deploy (`bringyourctl db replace-kept-places`):
//
//   - the releases of an identity and a record in the client window, unless
//     the identity is counted for the record already, count the identity in
//     each country they kept, as the release before counted it, from the day
//     of its latest release there, and the latest of them is marked counted;
//   - the block reports of a network and a record in the report window,
//     unless the network is counted for the record already, count the network
//     in each country they kept, from the hour of its latest report there, and
//     the latest of them is marked counted; a report whose client the
//     operator's table no longer holds counts for nothing, as before;
//
// and every one of them keeps no country. A row the release before kept with
// no country (an address without a location) cannot be told from a row of
// the release after, and is read as one that counted nothing. Resumable: a
// batch clears its rows' country, so a row is replaced once.
//
// A batch writes its counts and its rows' changes in transactions of their own
// (owner, 2026-12-12), so no transaction id (xmin) joins an identity or a
// client to a country's count, as the ledger itself never does
// (NetworkExtenderReleaseLedger). A batch of releases writes its counts first
// and then clears the rows it read: a crash in between counts those
// identities again on the next run, which errs toward the cap. A batch of
// block reports clears its rows first and then writes its counts: a crash in
// between loses those counts, which errs toward no block. Returns how many
// release and block report rows it replaced.
func ReplaceKeptExtenderCountries(ctx context.Context) (releaseCount int64, reportCount int64) {
	now := server.NowUtc()
	releaseCount = replaceKeptExtenderReleaseCountries(ctx, now.Add(-NetworkExtenderReleaseClientWindow))
	reportCount = replaceKeptExtenderBlockReportCountries(ctx, now.Add(-connect.DefaultExtenderBlockedStateSettings().ReportWindow))
	if 0 < releaseCount || 0 < reportCount {
		glog.Infof("[extender]replaced the kept countries of %d releases and %d block reports\n", releaseCount, reportCount)
	}
	return
}

// A kept row's identity or network and record, and the latest time and
// country of the kept rows counted with it.
type keptExtenderCount struct {
	extenderId server.Id
	latestId   server.Id
	latestTime time.Time
	countries  map[string]time.Time
}

func (self *keptExtenderCount) add(rowId server.Id, countryCode string, rowTime time.Time) {
	if self.latestTime.IsZero() || self.latestTime.Before(rowTime) {
		self.latestId = rowId
		self.latestTime = rowTime
	}
	if countryTime, ok := self.countries[countryCode]; !ok || countryTime.Before(rowTime) {
		self.countries[countryCode] = rowTime
	}
}

// The releases, an identity's rows at a time, so each identity's rows of a
// record are replaced together. `since` is the client window's start. A batch
// reads its rows and the counts they make, writes those counts in a
// transaction that writes nothing of an identity, and then clears the rows it
// read, and marks the latest of each count counted, in one that writes no
// count (ReplaceKeptExtenderCountries).
func replaceKeptExtenderReleaseCountries(ctx context.Context, since time.Time) (replacedCount int64) {
	lastIdentity := []byte{}
	for {
		identities := [][]byte{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT DISTINCT identity
					FROM network_extender_release
					WHERE country_code != '' AND $1 < identity
					ORDER BY identity
					LIMIT $2
				`,
				lastIdentity,
				replaceKeptExtenderCountriesBatchSize,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var identity []byte
					server.Raise(result.Scan(&identity))
					identities = append(identities, identity)
				}
			})
		})
		if len(identities) == 0 {
			break
		}
		lastIdentity = identities[len(identities)-1]

		// the batch's kept rows, and the counts they make
		var releaseIds []server.Id
		var counts map[string]*keptExtenderCount
		var keys []string
		server.Tx(ctx, func(tx server.PgTx) {
			releaseIds = []server.Id{}
			counts = map[string]*keptExtenderCount{}
			keys = []string{}
			result, err := tx.Query(
				ctx,
				`
					SELECT release_id, identity, extender_id, country_code, release_time
					FROM network_extender_release
					WHERE identity = ANY($1) AND country_code != ''
				`,
				identities,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var releaseId server.Id
					var identity []byte
					var extenderId server.Id
					var countryCode string
					var releaseTime time.Time
					server.Raise(result.Scan(&releaseId, &identity, &extenderId, &countryCode, &releaseTime))
					releaseIds = append(releaseIds, releaseId)
					if releaseTime.Before(since) {
						// past the window the release before counted it in
						continue
					}
					key := string(identity) + "\x00" + extenderId.String()
					count, ok := counts[key]
					if !ok {
						count = &keptExtenderCount{extenderId: extenderId, countries: map[string]time.Time{}}
						counts[key] = count
						keys = append(keys, key)
					}
					count.add(releaseId, countryCode, releaseTime)
				}
			})
			if len(counts) == 0 {
				return
			}
			// the identities counted for a record already, by a release of the
			// split
			result, err = tx.Query(
				ctx,
				`
					SELECT DISTINCT identity, extender_id
					FROM network_extender_release
					WHERE identity = ANY($1) AND counted AND date_trunc('day', $2::timestamp) <= release_time
				`,
				identities,
				since.UTC(),
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var identity []byte
					var extenderId server.Id
					server.Raise(result.Scan(&identity, &extenderId))
					delete(counts, string(identity)+"\x00"+extenderId.String())
				}
			})
		}, server.TxReadCommitted)
		if len(releaseIds) == 0 {
			// cleared since the batch was listed
			continue
		}

		// the counts first, so a crash before the rows are cleared counts their
		// identities again on the next run, which errs toward the cap
		latestIds := []server.Id{}
		for _, key := range keys {
			if count, ok := counts[key]; ok {
				latestIds = append(latestIds, count.latestId)
			}
		}
		if 0 < len(latestIds) {
			server.Tx(ctx, func(tx server.PgTx) {
				for _, key := range keys {
					count, ok := counts[key]
					if !ok {
						continue
					}
					for countryCode, releaseTime := range count.countries {
						server.RaisePgResult(tx.Exec(
							ctx,
							`
								INSERT INTO network_extender_release_country (count_id, extender_id, country_code, release_day)
								VALUES (gen_random_uuid(), $1, $2, date_trunc('day', $3::timestamp))
							`,
							count.extenderId,
							countryCode,
							releaseTime.UTC(),
						))
					}
				}
			}, server.TxReadCommitted)
		}

		var batchCount int64
		server.Tx(ctx, func(tx server.PgTx) {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_extender_release
					SET country_code = ''
					WHERE release_id = ANY($1) AND country_code != ''
				`,
				releaseIds,
			))
			batchCount = tag.RowsAffected()
			if 0 < len(latestIds) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE network_extender_release SET counted = true WHERE release_id = ANY($1)`,
					latestIds,
				))
			}
		}, server.TxReadCommitted)
		replacedCount += batchCount
	}
	return
}

// The block reports, in report order. A batch takes its reports by clearing
// their country, and marks the latest of each count counted, in a transaction
// that writes no count, and then writes the counts in one that writes nothing
// of a client, so a crash in between loses those counts, which errs toward no
// block (ReplaceKeptExtenderCountries). A network's reports of a record that a
// batch splits are counted by the first batch, which marks one counted, so the
// later batches find the network counted. `since` is the report window's start.
func replaceKeptExtenderBlockReportCountries(ctx context.Context, since time.Time) (replacedCount int64) {
	lastReportId := server.Id{}
	for {
		var batchCount int64
		var batchLastId server.Id
		var counts map[string]*keptExtenderCount
		var keys []string
		server.Tx(ctx, func(tx server.PgTx) {
			// the tx is retried on transient errors: count only the attempt
			// that commits
			batchCount = 0
			batchLastId = server.Id{}
			counts = map[string]*keptExtenderCount{}
			keys = []string{}
			type keptReport struct {
				reportId    server.Id
				extenderId  server.Id
				clientId    server.Id
				countryCode string
				reportTime  time.Time
			}
			reports := []*keptReport{}
			// RETURNING reads a row as updated, so the country kept is read
			// before the update clears it
			result, err := tx.Query(
				ctx,
				`
					WITH kept AS (
						SELECT report_id, extender_id, client_id, country_code, report_time
						FROM network_extender_block_report
						WHERE country_code != '' AND $1 < report_id
						ORDER BY report_id
						LIMIT $2
						FOR UPDATE
					)
					UPDATE network_extender_block_report
					SET country_code = ''
					FROM kept
					WHERE network_extender_block_report.report_id = kept.report_id
					RETURNING kept.report_id, kept.extender_id, kept.client_id, kept.country_code, kept.report_time
				`,
				lastReportId,
				replaceKeptExtenderCountriesBatchSize,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					report := &keptReport{}
					server.Raise(result.Scan(&report.reportId, &report.extenderId, &report.clientId, &report.countryCode, &report.reportTime))
					reports = append(reports, report)
					if batchLastId.Less(report.reportId) {
						batchLastId = report.reportId
					}
				}
			})
			batchCount = int64(len(reports))
			clientIds := []server.Id{}
			for _, report := range reports {
				if !report.reportTime.Before(since) {
					clientIds = append(clientIds, report.clientId)
				}
			}
			if len(clientIds) == 0 {
				return
			}
			// the network each report counts for, by the operator's own row
			networkIds := map[server.Id]server.Id{}
			result, err = tx.Query(
				ctx,
				`SELECT client_id, network_id FROM network_client WHERE client_id = ANY($1)`,
				clientIds,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId, networkId server.Id
					server.Raise(result.Scan(&clientId, &networkId))
					networkIds[clientId] = networkId
				}
			})
			reportNetworkIds := []server.Id{}
			for _, report := range reports {
				networkId, ok := networkIds[report.clientId]
				if !ok || report.reportTime.Before(since) {
					continue
				}
				key := networkId.String() + "\x00" + report.extenderId.String()
				count, ok := counts[key]
				if !ok {
					count = &keptExtenderCount{extenderId: report.extenderId, countries: map[string]time.Time{}}
					counts[key] = count
					keys = append(keys, key)
					reportNetworkIds = append(reportNetworkIds, networkId)
				}
				count.add(report.reportId, report.countryCode, report.reportTime)
			}
			if len(counts) == 0 {
				return
			}
			// the networks counted for a record already, by a report of the
			// split or an earlier batch
			result, err = tx.Query(
				ctx,
				`
					SELECT DISTINCT network_client.network_id, network_extender_block_report.extender_id
					FROM network_extender_block_report
					INNER JOIN network_client ON network_client.client_id = network_extender_block_report.client_id
					WHERE
						network_client.network_id = ANY($1) AND
						network_extender_block_report.counted AND
						$2 <= date_trunc('hour', network_extender_block_report.report_time)
				`,
				reportNetworkIds,
				since.UTC(),
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var networkId, extenderId server.Id
					server.Raise(result.Scan(&networkId, &extenderId))
					delete(counts, networkId.String()+"\x00"+extenderId.String())
				}
			})
			for _, key := range keys {
				count, ok := counts[key]
				if !ok {
					continue
				}
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE network_extender_block_report SET counted = true WHERE report_id = $1`,
					count.latestId,
				))
			}
		}, server.TxReadCommitted)
		if batchCount == 0 {
			break
		}
		counting := slices.ContainsFunc(keys, func(key string) bool {
			_, ok := counts[key]
			return ok
		})
		if counting {
			server.Tx(ctx, func(tx server.PgTx) {
				for _, key := range keys {
					count, ok := counts[key]
					if !ok {
						continue
					}
					for countryCode, reportTime := range count.countries {
						server.RaisePgResult(tx.Exec(
							ctx,
							`
								INSERT INTO network_extender_block_country (count_id, extender_id, country_code, report_hour)
								VALUES (gen_random_uuid(), $1, $2, date_trunc('hour', $3::timestamp))
							`,
							count.extenderId,
							countryCode,
							reportTime.UTC(),
						))
					}
				}
			}, server.TxReadCommitted)
		}
		replacedCount += batchCount
		lastReportId = batchLastId
	}
	return
}
