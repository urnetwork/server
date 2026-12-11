// The re-engagement results' decision metrics (server
// reengagement_results_decision_metrics_schema.go): reengage_never_1's
// reactivation_14d and reengage_trial_1's trial_to_paid_35d on
// reengagement_results_daily.
package monitor

import "github.com/urnetwork/server/v2026"

// Two integer columns, NOT NULL with a constant default. The contract pins the
// columns alone: the table is the re-engagement results migration's. The
// default expressions are the catalog's own text on PostgreSQL 18.
var reengagementResultsDecisionMetricsMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(server.ReengagementResultsDecisionMetricsMigrationVersion(), "re-engagement results decision metrics",
		snMainnetMigrationColumns("reengagement_results_daily",
			snMainnetMigrationColumn{name: "reactivation_14d", kind: "integer", notNull: true, defaultExpression: "0"},
			snMainnetMigrationColumn{name: "trial_to_paid_35d", kind: "integer", notNull: true, defaultExpression: "0"}))
})
