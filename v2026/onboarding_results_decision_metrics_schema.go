package server

// The decision metrics of two onboarding experiments on the onboarding results
// (onboarding/results.go ComputeOutcomes), both counts of networks:
//   - pro_start_d1_14d, the networks whose first own Pro starts after their
//     first 24 hours and within 14 days: email_sequence_2's pre-registered
//     decision metric (factury research/email-sequence-2-preregistration-2026-11-30.md;
//     owner, 2026-11-30, "Register now, read 12-09, then 10%");
//   - connect_d7_21d, the networks with a connection in the two weeks after
//     day 7: the first connection of a never-connected network, the primary
//     metric of offer_never_connected_1 (setup help against the offer on day 7).
//
// Constant defaults: no table rewrite, and the rollup of an older binary,
// which does not name the columns, writes 0. The next nightly rollup fills
// them for its whole window.
const onboardingResultsDecisionMetricsSql = `
		SET LOCAL lock_timeout = '2s';
		ALTER TABLE onboarding_results_daily
			ADD COLUMN pro_start_d1_14d integer NOT NULL DEFAULT 0,
			ADD COLUMN connect_d7_21d integer NOT NULL DEFAULT 0
	`

// The version of the migration that adds the columns in this binary, found by
// its SQL, so the monitor's contract follows the migration to whatever
// position a merge gives it. Zero when the binary lacks it.
func OnboardingResultsDecisionMetricsMigrationVersion() int {
	return sqlMigrationVersion(onboardingResultsDecisionMetricsSql)
}
