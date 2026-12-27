// The onboarding results' decision metrics (server
// onboarding_results_decision_metrics_schema.go): email_sequence_2's
// pre-registered pro_start_d1_14d and offer_never_connected_1's connect_d7_21d
// on onboarding_results_daily.
package monitor

import "github.com/urnetwork/server/v2026"

// Two integer columns, NOT NULL with a constant default. The contract pins the
// columns alone: the table is the 648 artifact's. The default expressions are
// the catalog's own text on PostgreSQL 18.
var onboardingResultsDecisionMetricsMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(server.OnboardingResultsDecisionMetricsMigrationVersion(), "onboarding results decision metrics",
		snMainnetMigrationColumns("onboarding_results_daily",
			snMainnetMigrationColumn{name: "pro_start_d1_14d", kind: "integer", notNull: true, defaultExpression: "0"},
			snMainnetMigrationColumn{name: "connect_d7_21d", kind: "integer", notNull: true, defaultExpression: "0"}))
})
