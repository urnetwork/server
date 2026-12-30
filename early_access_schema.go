// The early access programs' table (model/early_access_model.go): who waits for
// a program that isn't open to everybody yet, and who is in it. The beta of
// Burner and Bot is the first program.
//
// A row says that a network asked, when, and once it is in, when and how it got
// in: nothing else. No column holds an address, an email, a device or a
// platform. The row goes with its network (model/network_deletion_cleanup.go),
// and leaving the list deletes it.
package server

// One row per network and program. A waiting row has the time it asked and
// nothing of an admission. A row of a network that is in has its admission: a
// daily path has the time it asked and the UTC day of the run that let it in,
// and one by hand has neither, since such a network never stood in the line.
// Nothing lets a network in yet; the shape is here so that the change that does
// has no constraint to replace.
//
// The index serves the line's order and each network's place in it.
//
// One new, empty table, created only when absent, under a five-second lock
// bound. Nothing existing is locked or rewritten, and a running release reads
// none of it. Apply before deploying the api that reads and writes it.
const earlyAccessSchemaSql = `
	SET LOCAL lock_timeout = '5s';

	CREATE TABLE IF NOT EXISTS network_early_access (
		network_id uuid NOT NULL,
		program varchar(32) NOT NULL,
		state varchar(16) NOT NULL,
		request_time timestamp NULL,
		admit_time timestamp NULL,
		admit_path varchar(16) NULL,
		admit_run_date date NULL,

		PRIMARY KEY (network_id, program),
		CONSTRAINT network_early_access_state_check CHECK (
			(
				state = 'waitlisted' AND
				request_time IS NOT NULL AND
				admit_time IS NULL AND
				admit_path IS NULL AND
				admit_run_date IS NULL
			) OR (
				state = 'admitted' AND
				admit_time IS NOT NULL AND
				admit_path IS NOT NULL AND
				admit_path IN ('daily_fifo', 'daily_random') AND
				request_time IS NOT NULL AND
				admit_run_date IS NOT NULL
			) OR (
				state = 'admitted' AND
				admit_time IS NOT NULL AND
				admit_path IS NOT NULL AND
				admit_path = 'manual' AND
				request_time IS NULL AND
				admit_run_date IS NULL
			)
		)
	);

	CREATE INDEX IF NOT EXISTS network_early_access_program_state_request
		ON network_early_access (program, state, request_time, network_id);
`

// The position of the migration, for its tests and the monitor's contract.
func EarlyAccessMigrationVersion() int {
	return sqlMigrationVersion(earlyAccessSchemaSql)
}
