// The gated release's epoch keys (owner, 2026-12-12;
// model/extender_release_epoch_key.go): 32 random bytes for each release
// epoch, which name in Redis a device's counts of its requests and of its
// disclosures in the epoch, and nothing else. A key is deleted a day after its
// epoch ends, and with it the last way to tie those counts to a device.
//
// The table is UNLOGGED: no WAL record carries a key and a physical base
// backup copies no key, and a primary that restarts after a crash finds it
// empty and draws again, which only lets a device that kept back its receipts
// be dealt once more in that epoch. pg_dump still dumps an unlogged table's
// rows unless told not to, so the database archive excludes them
// (`--exclude-table-data=public.extender_release_epoch_key`, xops db-archive).
//
// A new table under a two-second lock bound, which the running release never
// reads. Apply before deploying the api and the taskworker that read it.
//
// The key column keeps no planner statistics (key_column_statistics_schema.go).
package server

const extenderReleaseEpochKeySchemaSql = `
	SET LOCAL lock_timeout = '2s';
	CREATE UNLOGGED TABLE IF NOT EXISTS extender_release_epoch_key (
		epoch bigint NOT NULL PRIMARY KEY,
		epoch_key bytea NOT NULL,
		expire_time timestamp NOT NULL
	);
	CREATE INDEX IF NOT EXISTS extender_release_epoch_key_expire_time
	ON extender_release_epoch_key (expire_time);
`

// The version of the migration in this binary, found by its sql, so a test
// and the monitor follow it to whatever position a merge gives it.
func ExtenderReleaseEpochKeySchemaMigrationVersion() int {
	return sqlMigrationVersion(extenderReleaseEpochKeySchemaSql)
}
