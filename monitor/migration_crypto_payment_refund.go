// Crypto payments unlinked at their credit, with a refund hash (server
// crypto_payment_refund_schema.go, model/crypto_payment_refund_model.go)
// belong to the migration catalog.
package monitor

import "github.com/urnetwork/server"

// Four nullable columns, a payment's refund secret while it is open and the
// refund hash its credit keeps, on both payment tables; a unique partial index
// on each refund hash; and a partial index on the invoices' codes. Follow the
// migration's position after merges instead of pinning a number.
var cryptoPaymentRefundMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.CryptoPaymentRefundSchemaMigrationVersion(),
		"crypto payments unlinked at their credit, with a refund hash",
		snMainnetMigrationColumns("crypto_payment_intent",
			snMainnetMigrationColumn{name: "refund_secret", kind: "bytea"},
			snMainnetMigrationColumn{name: "refund_hash", kind: "bytea"}),
		snMainnetMigrationColumns("solana_payment_intent",
			snMainnetMigrationColumn{name: "refund_secret", kind: "bytea"},
			snMainnetMigrationColumn{name: "refund_hash", kind: "bytea"}),
		migrationFp2Index("crypto_payment_intent", "crypto_payment_intent_refund_hash", "refund_hash", "(refund_hash IS NOT NULL)", true),
		migrationFp2Index("solana_payment_intent", "solana_payment_intent_refund_hash", "refund_hash", "(refund_hash IS NOT NULL)", true),
		migrationFp2Index("crypto_payment_intent", "crypto_payment_intent_balance_code", "balance_code_id", "(balance_code_id IS NOT NULL)", false))
})
