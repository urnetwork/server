// A Gamma purchase made while another one is being charged (server
// gamma_second_purchase_schema.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Two nullable columns without a default. Follow the migration's position after
// merges instead of pinning a number.
var gammaSecondPurchaseMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.GammaSecondPurchaseSchemaMigrationVersion(),
		"a Gamma purchase that waits for another one",
		snMainnetMigrationColumns("gamma_payment_intent",
			snMainnetMigrationColumn{name: "beside_intent_ids", kind: "uuid[]"},
			snMainnetMigrationColumn{name: "after_wait_expires_at", kind: "timestamp without time zone"}))
})
