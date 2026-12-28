// The purchases' reuse slots (server purchase_reuse_schema.go): one open
// purchase per account and item, among the Gamma intents and the crypto
// invoices, belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One nullable boolean column, without a default, on each of the two intent
// tables, and a unique partial index on each over the open holders of a
// purchase's slot. Follow the migration's position after merges instead of
// pinning a number.
var purchaseReuseMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.PurchaseReuseSchemaMigrationVersion(),
		"one open purchase per account and item",
		snMainnetMigrationColumns("gamma_payment_intent",
			snMainnetMigrationColumn{name: "reusable", kind: "boolean"}),
		migrationFp2Index("gamma_payment_intent", "gamma_payment_intent_reusable", "network_id, hotkey, item, delivery",
			"(reusable AND (credited_at IS NULL) AND (voided_at IS NULL))", true),
		snMainnetMigrationColumns("crypto_payment_intent",
			snMainnetMigrationColumn{name: "reusable", kind: "boolean"}),
		migrationFp2Index("crypto_payment_intent", "crypto_payment_intent_reusable", "network_id, asset, item, delivery",
			"(reusable AND (credited_at IS NULL) AND (voided_at IS NULL))", true))
})
