package server

// The provider list's hourly transfer rollup (model/provider_transfer_rollup.go):
//   - provider_transfer_day: one row per provider client and UTC day, with the
//     day's 24 hourly settled byte counts, which the provider list reads in
//     place of the contracts;
//   - provider_transfer_hour: one row per rolled hour, the rollup's coverage;
//   - provider_transfer_unresolved: the contracts an hour counted before their
//     outcome was claimed, until the outcome moves them or settles them.
//
// The taskworker fills them, the backfill included; the migration writes no
// row.
//
// A day row is rewritten once an hour as the day's hours are rolled; its
// table keeps half of each page free, so a rewrite stays on its page (HOT)
// and adds no index entry.
//
// Three new tables and two indexes on them, created only when absent, under a
// five-second lock bound. Nothing existing is locked, read or rewritten, and
// the running release never reads them. Apply before deploying the taskworker
// that fills them and the api that reads them; an api that finds them empty
// reads the contracts as before.
const providerTransferRollupSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS provider_transfer_day (
		client_id uuid NOT NULL,
		day timestamp NOT NULL,
		hour_byte_counts bigint[] NOT NULL,
		PRIMARY KEY (client_id, day)
	) WITH (fillfactor = 50);
	CREATE INDEX IF NOT EXISTS provider_transfer_day_day
	ON provider_transfer_day (day);
	CREATE TABLE IF NOT EXISTS provider_transfer_hour (
		hour_start timestamp NOT NULL,
		roll_time timestamp NOT NULL,
		contract_count bigint NOT NULL,
		byte_count bigint NOT NULL,
		PRIMARY KEY (hour_start)
	);
	CREATE TABLE IF NOT EXISTS provider_transfer_unresolved (
		contract_id uuid NOT NULL,
		hour_start timestamp NOT NULL,
		client_id uuid NOT NULL,
		byte_count bigint NOT NULL,
		PRIMARY KEY (contract_id, hour_start)
	);
	CREATE INDEX IF NOT EXISTS provider_transfer_unresolved_hour_start
	ON provider_transfer_unresolved (hour_start, contract_id);
`

// The position of the migration, for its tests and the monitor's contract.
func ProviderTransferRollupSchemaMigrationVersion() int {
	return sqlMigrationVersion(providerTransferRollupSchemaSql)
}
