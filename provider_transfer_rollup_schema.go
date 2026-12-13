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
// table kept half of each page free, so a rewrite stays on its page (HOT)
// and adds no index entry. The fillfactor migration below keeps a tenth:
// most day rows are never rewritten.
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

// provider_transfer_day keeps a tenth of each page free, not half. On Main,
// 2026-12-13, 95% of its rows had bytes in one hour of their day and were
// written once, never rewritten; the half kept free doubled the table, which
// grew 15 to 17 GiB a day. A tenth holds about three versions of a 264-byte
// row per page, which keeps the hourly rewrites of the rows that have them
// (one in twenty) on their page between prunes.
//
// A catalog change: ALTER TABLE SET (fillfactor) takes SHARE UPDATE
// EXCLUSIVE, which reads and writes do not wait for, and rewrites nothing.
// The lock_timeout keeps it from queueing behind a vacuum of the table; if
// one holds the lock past it, the migration fails, nothing changes, and a
// rerun of db migrate applies it. Later inserts fill each page to 90%, the
// pages already written half full included, and the space retention frees is
// reused the same way, so the table grows no more until its rows outgrow its
// pages at 90%. The file keeps its size: only a rewrite (VACUUM FULL or
// pg_repack) would return space to the operating system. The running release
// does not depend on the setting.
const providerTransferDayFillfactorSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE provider_transfer_day SET (fillfactor = 90);
`

// The position of the fillfactor migration, for its tests and the monitor's
// contract.
func ProviderTransferDayFillfactorMigrationVersion() int {
	return sqlMigrationVersion(providerTransferDayFillfactorSql)
}
