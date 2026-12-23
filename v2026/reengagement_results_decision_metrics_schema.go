package server

// The decision metrics of two re-engagement tests on the re-engagement results
// (reengagement/results.go ComputeEpisodeOutcomes), both counts of episodes:
//   - reactivation_14d, a connection within 14 days of the episode's first
//     step: the first connection of a never-activated network, the primary
//     metric of reengage_never_1;
//   - trial_to_paid_35d, a paid period beginning within 35 days of the first
//     step (a store trial window never counts, a Google Play charge counts at
//     the trial's end): the primary metric of reengage_trial_1, the trial
//     stream's first email.
//
// Constant defaults: no table rewrite, and the rollup of an older binary,
// which does not name the columns, writes 0. The next nightly rollup fills
// them for its whole window.
const reengagementResultsDecisionMetricsSql = `
		SET LOCAL lock_timeout = '2s';
		ALTER TABLE reengagement_results_daily
			ADD COLUMN reactivation_14d integer NOT NULL DEFAULT 0,
			ADD COLUMN trial_to_paid_35d integer NOT NULL DEFAULT 0
	`

// The version of the migration that adds the columns in this binary, found by
// its SQL, so the monitor's contract follows the migration to whatever
// position a merge gives it. Zero when the binary lacks it.
func ReengagementResultsDecisionMetricsMigrationVersion() int {
	return sqlMigrationVersion(reengagementResultsDecisionMetricsSql)
}
