package server

// The progress of a grant that every network gets on the same day
// (model/free_grant_day_model.go). The daily free grant used to be one
// transaction over every network: a failure lost the whole run, and nothing
// showed until its commit. It now commits a page of networks at a time and
// moves the day's cursor in the same transaction, so a rerun goes on from the
// last commit.
//
// One row per grant kind and day. The two amounts are fixed when the row is
// made, so one day never has two sizes. pass 1 grants, pass 2 reads every
// network again and grants what pass 1 missed, and 3 is done.
//
// A new table only, under a five-second lock bound. The running release never
// reads it.
const transferBalanceGrantProgressSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS transfer_balance_grant_progress (
		grant_kind varchar(32) NOT NULL,
		start_time timestamp NOT NULL,
		end_time timestamp NOT NULL,
		byte_count bigint NOT NULL,
		seeker_byte_count bigint NOT NULL,
		pass smallint NOT NULL,
		cursor_network_id uuid NOT NULL,
		scanned_count bigint NOT NULL,
		granted_count bigint NOT NULL,
		repaired_count bigint NOT NULL,
		update_time timestamp NOT NULL,
		complete_time timestamp NULL,
		PRIMARY KEY (grant_kind, start_time)
	);
`

// The position of the migration, for its tests and the monitor's contract.
func TransferBalanceGrantProgressSchemaMigrationVersion() int {
	return sqlMigrationVersion(transferBalanceGrantProgressSchemaSql)
}
