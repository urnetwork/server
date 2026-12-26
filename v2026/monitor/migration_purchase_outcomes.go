// What a purchase keeps of its country, the outcomes the country resolves to
// in place of it (server purchase_outcomes_schema.go, owner 2026-12-10: "Rule
// outcomes only"), belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
// Without the columns a Stripe card's billing country and a store's country
// cannot be recorded. Every one is nullable with no default, so every row
// stored before them reads NULL until the replacement fills it; the emptied
// country columns stay until a later release drops them.
var purchaseOutcomesMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.PurchaseOutcomesSchemaVersion(),
		"the outcomes of a purchase's country in place of the country",
		snMainnetMigrationColumns("stripe_customer",
			snMainnetMigrationColumn{name: "price_tier", kind: "character varying(32)"},
			snMainnetMigrationColumn{name: "no_marketing", kind: "boolean"},
			snMainnetMigrationColumn{name: "no_offer", kind: "boolean"},
			snMainnetMigrationColumn{name: "evidence_needed", kind: "boolean"},
			snMainnetMigrationColumn{name: "mail_language", kind: "character varying(16)"}),
		snMainnetMigrationColumns("subscription_renewal",
			snMainnetMigrationColumn{name: "no_marketing", kind: "boolean"},
			snMainnetMigrationColumn{name: "no_offer", kind: "boolean"},
			snMainnetMigrationColumn{name: "evidence_needed", kind: "boolean"},
			snMainnetMigrationColumn{name: "mail_language", kind: "character varying(16)"}))
})
