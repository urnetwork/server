// The record of a contract's usage ends with the contract. A deleted contract
// leaves a copy of its usage in st_provider_usage_archive only while an SN
// epoch that may still read it is not recorded. Once its epoch is recorded,
// nothing reads the copy: the epoch's totals per provider are in its recorded
// rows, and the provider statistics read their own daily totals.
//
// The deleting transaction names the time before which every epoch is recorded
// (SetProviderUsageFinalInTx, from SnEpochCloseFloorSql: a week before the
// window of the earliest epoch an epoch read can still read). The capture
// trigger copies no contract that closed before it. A transaction that names
// no time, as every release before this one, copies as before, so either side
// of a deploy keeps every row an epoch can need.
//
// A contract without a close time is copied whatever the time says: it stops
// every epoch read until it is repaired, and must keep doing so.
package server

import (
	"context"
	"time"
)

// The transaction setting that carries the time, as a UTC timestamp. Unset or
// empty, every credit-bearing contract is copied.
const providerUsageFinalSetting = "urnetwork.usage_final_before"

// Whether the row named row closed before the transaction's final time. Never
// NULL: a row without a close time and a transaction without the time are not
// final.
func providerUsageFinalSql(row string) string {
	return `coalesce(` + row + `.close_time < nullif(current_setting('` + providerUsageFinalSetting + `', true), '')::timestamp, false)`
}

// Whether deleting the row named row (OLD in the capture) leaves a copy of its
// usage: it can credit (ProviderUsageArchiveKeepsSql) and it is not final. The
// passes that delete contracts count what they archived by the same condition,
// in the same transaction.
func ProviderUsageArchiveCopiesSql(row string) string {
	return `NOT ` + providerUsageFinalSql(row) + ` AND ` + ProviderUsageArchiveKeepsSql(row)
}

// The capture's body from the migration that leaves no copy of final usage on.
// The cheap comparison comes first, so a final row reads nothing else.
var ProviderUsageArchiveCaptureFunctionBodySql = `
BEGIN
	IF ` + ProviderUsageArchiveCopiesSql("OLD") + ` THEN
		INSERT INTO st_provider_usage_archive (contract_id,outcome,close_time,provider_usage)
		VALUES (OLD.contract_id,OLD.outcome,OLD.close_time,OLD.provider_usage);
	END IF;
	RETURN OLD;
END
`

// Replaces the capture's body under the same name, as
// providerUsageArchiveZeroByteSkipSql did: it locks no table and rewrites
// nothing. A running release sets no final time and keeps copying as before.
var providerUsageFinalSkipSql = `
	CREATE OR REPLACE FUNCTION transfer_contract_usage_archive_capture()
	RETURNS trigger LANGUAGE plpgsql AS $archive_capture$` + ProviderUsageArchiveCaptureFunctionBodySql + `$archive_capture$;
`

// The version of the migration that installs
// ProviderUsageArchiveCaptureFunctionBodySql, wherever merges place it. Zero
// when the list lacks it.
func ProviderUsageFinalSkipMigrationVersion() int {
	return sqlMigrationVersion(providerUsageFinalSkipSql)
}

// Names tx's final time: until tx ends, a deleted contract that closed before
// it leaves no copy of its usage. The setting ends with the transaction, so a
// pooled session never carries it to another.
func SetProviderUsageFinalInTx(ctx context.Context, tx PgTx, finalTime time.Time) {
	RaisePgResult(tx.Exec(
		ctx,
		`SELECT set_config($1, $2, true)`,
		providerUsageFinalSetting,
		finalTime.UTC().Format(partitionTimestampLayout),
	))
}
