// What a purchase keeps of its country (owner, 2026-12-10: "Rule outcomes
// only", for purchases on 2026-12-11; model/purchase_outcomes_model.go): the
// outcomes the country resolves to, never the country.
//
//   - stripe_customer: price_tier, the pro.yml tier the card's billing country
//     resolves to; no_marketing, no_offer and evidence_needed, the mail
//     policy's outcomes for it; and mail_language, the email locale it
//     resolves to (onboarding.CountryLanguage), "" for none. All NULL when no
//     country was recorded. They replace billing_country.
//   - subscription_renewal: the same outcomes and mail_language for the App
//     Store storefront or the Google Play region a store sold the row in,
//     beside the price_tier the row already keeps from the same value. They
//     replace country.
//
// The columns are nullable with no default, so PostgreSQL adds them in the
// catalog and every stored row reads NULL until it is filled. They are added
// only when absent, under a two-second lock bound, safe to retry. The fill
// resolves each kept country's mail language by the onboarding package's
// rule, which this package cannot import, so it runs from model
// (model.ReplaceKeptPurchaseCountries): the nightly onboarding results job
// fills every row that keeps a country, keeping the country while the release
// before may still run (ReleaseBeforeMayRun), which prices and mails from it,
// and from two days after the migration removes it; `bringyourctl db
// replace-kept-places` fills and removes at once after the deploy. Until a
// row is filled, its readers resolve its outcomes from its country, as the
// release before did.
//
// A later release, once no service of a release before this one runs, drops
// the emptied columns stripe_customer.billing_country and
// subscription_renewal.country.
package server

import (
	"context"
)

// The migration's columns.
const purchaseOutcomesColumnsSql = `
	SET LOCAL lock_timeout = '2s';
	ALTER TABLE stripe_customer
		ADD COLUMN IF NOT EXISTS price_tier varchar(32) NULL,
		ADD COLUMN IF NOT EXISTS no_marketing bool NULL,
		ADD COLUMN IF NOT EXISTS no_offer bool NULL,
		ADD COLUMN IF NOT EXISTS evidence_needed bool NULL,
		ADD COLUMN IF NOT EXISTS mail_language varchar(16) NULL;
	ALTER TABLE subscription_renewal
		ADD COLUMN IF NOT EXISTS no_marketing bool NULL,
		ADD COLUMN IF NOT EXISTS no_offer bool NULL,
		ADD COLUMN IF NOT EXISTS evidence_needed bool NULL,
		ADD COLUMN IF NOT EXISTS mail_language varchar(16) NULL;
`

const purchaseOutcomesMigrationId = "20261211_purchase_outcomes"

var purchaseOutcomesMigration = newSchemaCodeMigration(purchaseOutcomesMigrationId, purchaseOutcomesColumnsSql, migration_20261211_PurchaseOutcomes)

// Adds the columns. The countries are filled from and removed after
// (model.ReplaceKeptPurchaseCountries).
func migration_20261211_PurchaseOutcomes(ctx context.Context) {
	MaintenanceTx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, purchaseOutcomesColumnsSql))
	})
}

// The version of the migration in this binary, found by its id, so a test
// and the replacement follow it to whatever position a merge gives it. Zero
// when the binary lacks it.
func PurchaseOutcomesSchemaVersion() int {
	return CodeMigrationVersion(purchaseOutcomesMigrationId)
}
