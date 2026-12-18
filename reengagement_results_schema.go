package server

// The re-engagement results (mmm/reengagement/PLAN.md "MEASUREMENT",
// model/reengagement_results_model.go): one row per cohort day (the UTC day of
// an episode's first real or virtual send), experiment, variant, stream,
// platform and price tier, with the episode counts. The nightly
// ReengagementResultsRollup rewrites the last `reengagement.results.rollup_days`
// cohort days; GET /admin/reengagement/results reads it. A new table keyed by
// its primary key only, with constant defaults.
const reengagementResultsDailySchemaSql = `
		CREATE TABLE reengagement_results_daily (
			cohort_day timestamp NOT NULL,
			experiment varchar(64) NOT NULL,
			variant varchar(64) NOT NULL,
			stream varchar(32) NOT NULL,
			platform varchar(32) NOT NULL,
			tier varchar(32) NOT NULL,
			exposures int NOT NULL DEFAULT 0,
			virtual_exposures int NOT NULL DEFAULT 0,
			sent int NOT NULL DEFAULT 0,
			delivered int NOT NULL DEFAULT 0,
			landing_clicked int NOT NULL DEFAULT 0,
			reason_answers int NOT NULL DEFAULT 0,
			keeps int NOT NULL DEFAULT 0,
			reactivation_7d int NOT NULL DEFAULT 0,
			reactivation_30d int NOT NULL DEFAULT 0,
			retention_90d int NOT NULL DEFAULT 0,
			pro_restart_30d int NOT NULL DEFAULT 0,
			unsubscribe int NOT NULL DEFAULT 0,
			complaint int NOT NULL DEFAULT 0,
			hard_bounce int NOT NULL DEFAULT 0,
			matured_days int NOT NULL DEFAULT 0,
			computed_at timestamp NOT NULL,

			PRIMARY KEY (cohort_day, experiment, variant, stream, platform, tier)
		)
	`

// The catalog monitor follows this immutable DDL wherever merges place it.
func ReengagementResultsDailySchemaMigrationVersion() int {
	return sqlMigrationVersion(reengagementResultsDailySchemaSql)
}

// The outbound campaigns' measures on the re-engagement results (QD-1482,
// QD-1493; reengagement/results_outbound.go says what each counts):
//   - reactivation_90d, a connection within 90 days of the first step, for
//     every stream;
//   - the Team launch's: teams_21d, cli_two_devices_21d,
//     teammates_invited_21d (invitations, the rest episodes) and the one-tap
//     answers by kind, answers_<answer>;
//   - the Burner and Bot relaunch's: bot_released and a reserved
//     burner_address_14d column. First address creation is local;
//   - measured, the bits of the measures above that the rollup which wrote the
//     row could read (reengagement.ResultsMeasures). A column whose bit is not
//     set was not measured. The team tables come with their own migration
//     groups. An unavailable count appears as null in the readout.
//
// Constant defaults: no table rewrite, and the rollup of an older binary,
// which does not name the columns, writes 0 and so sets no bit. The next
// nightly rollup fills available counts for its whole window.
const reengagementResultsOutboundSql = `
		SET LOCAL lock_timeout = '2s';
		ALTER TABLE reengagement_results_daily
			ADD COLUMN reactivation_90d integer NOT NULL DEFAULT 0,
			ADD COLUMN teams_21d integer NOT NULL DEFAULT 0,
			ADD COLUMN cli_two_devices_21d integer NOT NULL DEFAULT 0,
			ADD COLUMN teammates_invited_21d integer NOT NULL DEFAULT 0,
			ADD COLUMN answers_machines integer NOT NULL DEFAULT 0,
			ADD COLUMN answers_domain integer NOT NULL DEFAULT 0,
			ADD COLUMN answers_agents integer NOT NULL DEFAULT 0,
			ADD COLUMN answers_files integer NOT NULL DEFAULT 0,
			ADD COLUMN answers_security integer NOT NULL DEFAULT 0,
			ADD COLUMN answers_other integer NOT NULL DEFAULT 0,
			ADD COLUMN burner_address_14d integer NOT NULL DEFAULT 0,
			ADD COLUMN bot_released integer NOT NULL DEFAULT 0,
			ADD COLUMN measured integer NOT NULL DEFAULT 0
	`

// The version of the migration that adds the columns in this binary, found by
// its SQL, so the monitor's contract follows the migration to whatever
// position a merge gives it. Zero when the binary lacks it.
func ReengagementResultsOutboundMigrationVersion() int {
	return sqlMigrationVersion(reengagementResultsOutboundSql)
}

// The seven-choice launch adds two counters without reusing the files column.
// The coverage bit remains unset on rows written by previous releases.
const reengagementResultsTeamAnswersSql = `
        SET LOCAL lock_timeout = '2s';
        ALTER TABLE reengagement_results_daily
            ADD COLUMN answers_bill integer NOT NULL DEFAULT 0,
            ADD COLUMN answers_labs integer NOT NULL DEFAULT 0
    `

// Locate the two new counters in the migration list linked by this binary.
func ReengagementResultsTeamAnswersMigrationVersion() int {
	return sqlMigrationVersion(reengagementResultsTeamAnswersSql)
}
