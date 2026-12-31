package server

// No planner statistics for the key columns of the two epoch key tables
// (db_verify_egress_epoch_key_schema.go, extender_release_epoch_key_schema.go):
// a statistics target of zero, with which ANALYZE skips the column, and no
// statistics row. No statement filters, joins or sorts by a key column, so no
// plan changes. A new unlogged table sets the target of its key column where it
// is created; TestUnloggedTableKeyColumnsKeepNoStatistics reads them all.
//
// Two catalog changes under a two-second lock bound. The lock on each table
// admits its reads and writes and waits only for maintenance and other schema
// changes. The running release does not depend on it.
const keyColumnStatisticsSql = `
	SET LOCAL lock_timeout = '2s';
	ALTER TABLE verify_egress_epoch_key ALTER COLUMN egress_key SET STATISTICS 0;
	ALTER TABLE extender_release_epoch_key ALTER COLUMN epoch_key SET STATISTICS 0;
	SELECT pg_clear_attribute_stats('public', 'verify_egress_epoch_key', 'egress_key', false);
	SELECT pg_clear_attribute_stats('public', 'extender_release_epoch_key', 'epoch_key', false);
`

// The version of the migration in this binary, found by its sql, so a test and
// the monitor follow it to whatever position a merge gives it.
func KeyColumnStatisticsMigrationVersion() int {
	return sqlMigrationVersion(keyColumnStatisticsSql)
}
