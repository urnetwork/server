// What the gated tier's ledger keeps of a client's country (owner,
// 2026-12-11; model/network_extender_release_model.go): a client's rows keep
// no country, and a country's counts keep no client.
//
//   - network_extender_release keeps an identity's release of a record, its
//     epoch and its time, for the epoch's disclosures and for whether the
//     identity holds the record; counted marks the release that counted the
//     identity for the record. Its country_code is empty from this release on.
//   - network_extender_release_country is the per-country cap's count: a row
//     for each identity counted for a record, with the record, the country
//     and the day, under a random id, and no identity.
//   - network_extender_block_report keeps a client's report of a record and
//     its time, for the report window's dedup of a network's reports; counted
//     marks the report that counted the network for the record. Its
//     country_code is empty from this release on.
//   - network_extender_block_country is the blocked state's count: a row for
//     each network counted for a record, with the record, the country and the
//     hour, under a random id, and no client.
//
// Until 2026-12-12 a count was written in the transaction that wrote the
// release or the report that made it, and PostgreSQL stamps every row with the
// id of the transaction that wrote it (xmin), so the two tables joined an
// identity or a client to its country exactly, though neither row kept both.
// From then on no transaction writes both a count and a row that names a
// device (owner, 2026-12-12; model.NetworkExtenderReleaseLedger,
// model.RecordNetworkExtenderBlockReport, model.ReplaceKeptExtenderCountries).
// The two transactions' ids are still near each other, so the database can
// still pair them by order while few releases are made.
//
// The columns are NOT NULL with a constant default, so PostgreSQL adds them in
// the catalog without rewriting the tables, and the count tables are new; all
// under a two-second lock bound, safe to retry. No row is rewritten here: the
// running release still writes and counts the rows that keep a country, and
// this release counts them as that one does until they are replaced
// (model.ReplaceKeptExtenderCountries), by the hourly extender sweep once the
// release before may no longer run (ReleaseBeforeMayRun), or at once by
// `bringyourctl db replace-kept-places` after the deploy.
//
// A later release, once no service of a release before this one runs, drops
// the emptied country_code columns of network_extender_release and
// network_extender_block_report, with their (extender_id, country_code, time)
// indexes.
package server

import (
	"context"
)

// The migration's columns and count tables.
const extenderLedgerSplitSql = `
	SET LOCAL lock_timeout = '2s';
	ALTER TABLE network_extender_release
		ADD COLUMN IF NOT EXISTS counted bool NOT NULL DEFAULT false;
	ALTER TABLE network_extender_block_report
		ADD COLUMN IF NOT EXISTS counted bool NOT NULL DEFAULT false;
	CREATE TABLE IF NOT EXISTS network_extender_release_country (
		count_id uuid NOT NULL PRIMARY KEY,
		extender_id uuid NOT NULL,
		country_code varchar NOT NULL,
		release_day timestamp NOT NULL
	);
	CREATE INDEX IF NOT EXISTS network_extender_release_country_count
	ON network_extender_release_country (extender_id, country_code, release_day);
	CREATE INDEX IF NOT EXISTS network_extender_release_country_day
	ON network_extender_release_country (release_day);
	CREATE TABLE IF NOT EXISTS network_extender_block_country (
		count_id uuid NOT NULL PRIMARY KEY,
		extender_id uuid NOT NULL,
		country_code varchar NOT NULL,
		report_hour timestamp NOT NULL
	);
	CREATE INDEX IF NOT EXISTS network_extender_block_country_count
	ON network_extender_block_country (extender_id, country_code, report_hour);
	CREATE INDEX IF NOT EXISTS network_extender_block_country_hour
	ON network_extender_block_country (report_hour);
`

const extenderLedgerSplitMigrationId = "20261211_extender_ledger_split"

var extenderLedgerSplitMigration = newSchemaCodeMigration(extenderLedgerSplitMigrationId, extenderLedgerSplitSql, migration_20261211_ExtenderLedgerSplit)

// Adds the columns and the count tables. The rows that keep a country are
// replaced after (model.ReplaceKeptExtenderCountries).
func migration_20261211_ExtenderLedgerSplit(ctx context.Context) {
	MaintenanceTx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, extenderLedgerSplitSql))
	})
}

// The version of the migration in this binary, found by its id, so a test
// and the replacement follow it to whatever position a merge gives it. Zero
// when the binary lacks it.
func ExtenderLedgerSplitSchemaVersion() int {
	return CodeMigrationVersion(extenderLedgerSplitMigrationId)
}
