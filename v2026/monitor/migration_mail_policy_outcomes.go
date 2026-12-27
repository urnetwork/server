// What the mail programs keep of a reader's country, the mail policy's
// outcomes and the price tier in place of the country and the time zone
// (server mail_policy_outcomes_schema.go, owner 2026-12-10: "Rule outcomes
// only"), belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
// Without the columns a sign-up cannot be enrolled, an episode opened or a
// product-updates opt-in recorded. Every one is nullable with no default, so
// every row stored before them reads NULL until the migration fills it; the
// emptied country and zone columns stay until a later release drops them.
var mailPolicyOutcomesMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.MailPolicyOutcomesSchemaVersion(),
		"the mail policy's outcomes and the price tier in place of a reader's country and zone",
		snMainnetMigrationColumns("network_onboarding",
			snMainnetMigrationColumn{name: "no_marketing", kind: "boolean"},
			snMainnetMigrationColumn{name: "no_offer", kind: "boolean"},
			snMainnetMigrationColumn{name: "evidence_needed", kind: "boolean"},
			snMainnetMigrationColumn{name: "price_tier", kind: "character varying(32)"}),
		snMainnetMigrationColumns("network_reengagement",
			snMainnetMigrationColumn{name: "no_marketing", kind: "boolean"},
			snMainnetMigrationColumn{name: "no_offer", kind: "boolean"},
			snMainnetMigrationColumn{name: "evidence_needed", kind: "boolean"},
			snMainnetMigrationColumn{name: "price_tier", kind: "character varying(32)"}),
		snMainnetMigrationColumns("network_product_updates_email",
			snMainnetMigrationColumn{name: "consent_no_marketing", kind: "boolean"}))
})
