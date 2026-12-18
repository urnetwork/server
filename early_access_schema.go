// The early access programs' tables (mmm SIDECAR-BETA.md §3 and §6, its
// HANDOFF.md §4.1; model/early_access_model.go): the Burner and Bot beta's
// waitlist and members, one row per network and program; one row per program
// and UTC day for the daily admission job; and the database switch that pauses
// admission per program.
//
// The waitlist stores the program, the state, the request time, and when and
// how a member got in: nothing else. No column holds an address, an email, a
// device or a platform (§6). A network's rows go with it
// (model/network_deletion_cleanup.go), and leaving deletes the row, with no
// tombstone. A run row holds counts only. The pause row holds a reason key,
// never free text, so the waiting line stays approved copy.
//
// The migration only creates the three tables and the waitlist's index, empty
// and when absent: no existing table is locked or rewritten. The five-second
// lock bound keeps a catalog wait from stalling behind a long reader, and a
// table that exists already is left as it is, so a failed lock wait is safe to
// retry. The running release never reads or writes them, so it applies before
// the deploy of the api and taskworker that do.
package server

// The migration's statement. A program key is at most 32 characters
// (model.EarlyAccessSettings.ProgramMaxLength), a state, path, mode or reason
// key at most 16, and a config digest is SHA-256 in hex.
//
// network_early_access: a waitlisted row has its request time and nothing of
// an admission. An admitted row has its admit time and path; the daily paths
// carry the UTC day of the run that admitted it, and a hand admission carries
// none and has no request time, since the account must be outside the
// waitlist (QD-1994). The index serves the daily job's first-come order and
// each waiting network's place in it, a range count on (program, state,
// request_time, network_id).
//
// early_access_run: the day's mode, the digest of the program's config it ran
// with, and how many it admitted (or, in a dry run, would have admitted) by
// each daily path. Manual admissions are counted separately regardless of
// when the daily draw runs or whether the admitted account later leaves.
// A missing finish time means the daily draw is pending or interrupted.
//
// early_access_state: whether admission is paused per program, and why.
const earlyAccessSchemaSql = `
	DO $early_access$
	BEGIN
		PERFORM set_config('lock_timeout', '5s', true);
		IF to_regclass('public.network_early_access') IS NULL THEN
			CREATE TABLE network_early_access (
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
			CREATE INDEX network_early_access_program_state_request
				ON network_early_access (program, state, request_time, network_id);
		END IF;
		IF to_regclass('public.early_access_run') IS NULL THEN
			CREATE TABLE early_access_run (
				program varchar(32) NOT NULL,
				run_date date NOT NULL,
				mode varchar(16) NOT NULL,
				config_digest varchar(64) NOT NULL,
				admitted_fifo_count integer NOT NULL DEFAULT 0,
				admitted_random_count integer NOT NULL DEFAULT 0,
				admitted_manual_count integer NOT NULL DEFAULT 0,
				start_time timestamp NOT NULL,
				finish_time timestamp NULL,
				PRIMARY KEY (program, run_date),
				CONSTRAINT early_access_run_mode_check CHECK (mode IN ('off', 'dry_run', 'on')),
				CONSTRAINT early_access_run_count_check CHECK (0 <= admitted_fifo_count AND 0 <= admitted_random_count AND 0 <= admitted_manual_count)
			);
		END IF;
		IF to_regclass('public.early_access_state') IS NULL THEN
			CREATE TABLE early_access_state (
				program varchar(32) NOT NULL,
				paused boolean NOT NULL,
				pause_reason varchar(16) NULL,
				update_time timestamp NOT NULL,
				PRIMARY KEY (program),
				CONSTRAINT early_access_state_reason_check CHECK (
					(paused AND pause_reason IS NOT NULL AND pause_reason IN ('capacity', 'fixing', 'review')) OR
					(NOT paused AND pause_reason IS NULL)
				)
			);
		END IF;
	END
	$early_access$
`

var earlyAccessMigration = newSqlMigration(earlyAccessSchemaSql)

// The version of the migration that creates the early access tables in this
// binary, found by its SQL, so the monitor's contract follows the migration to
// whatever position a merge gives it. Zero when the binary lacks it.
func EarlyAccessMigrationVersion() int {
	for index, migration := range migrations {
		if sql, ok := migration.(*SqlMigration); ok && sql.sql == earlyAccessSchemaSql {
			return index + 1
		}
	}
	return 0
}
