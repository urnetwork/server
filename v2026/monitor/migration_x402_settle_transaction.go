// The x402 renewals' unique settle transaction index (server
// x402_settle_transaction_schema.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// The x402 renewals that carry a transaction, as the index catalog renders
// the predicate.
const x402SettleTransactionIndexPredicate = "(((market)::text = 'x402'::text) AND ((transaction_id)::text <> ''::text))"

// Versioned by its position wherever a merge places it. The migration builds
// the index concurrently, so the contract reads it as the index catalog does:
// present only once valid and ready, unique, with its complete definition and
// predicate.
var x402SettleTransactionIndexMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.X402SettleTransactionIndexMigrationVersion(),
		"an x402 settle transaction's renewal, once",
		migrationFp2Index("subscription_renewal", "subscription_renewal_x402_transaction",
			"transaction_id", x402SettleTransactionIndexPredicate, true))
})
