package server

// Crypto payments unlinked with a refund hash
// (model/crypto_payment_refund_model.go; owner, 2026-12-10, and decisions 30
// and 31, 2026-12-11):
//   - crypto_payment_intent and solana_payment_intent each gain refund_secret,
//     the secret behind the refund code the buyer receives with the invoice,
//     kept until the payment is unlinked, and refund_hash, the keyed hash of
//     it that the unlink keeps in its place. A unique partial index on each
//     refund_hash finds the payment a refund code names;
//   - crypto_payment_intent gains a partial index on balance_code_id, which
//     now holds only the code of a data code invoice whose code is not
//     redeemed yet: the redemption of a code drops the invoice's link to it
//     in its own transaction, by this index.
//
// Four nullable columns with no default, added only when absent, which
// PostgreSQL keeps in the catalog: no row is rewritten. The indexes are
// partial over rows no release before this one writes (a refund hash), or
// over the few invoices that hold a code, on the two small payment tables,
// each created only when absent; everything runs under a five-second lock
// bound, so a failed lock wait is safe to retry.
//
// Deploy order: apply this before the api and the taskworker that read and
// write the columns. A release before it names the columns it reads and
// writes, so it neither sees nor needs them, and keeps running during the
// deploy: an invoice an older api makes has no refund secret, and is unlinked
// with the old pointers keyed by its id; a credit an older taskworker or api
// makes leaves the link, which the new taskworker's unlink job clears on its
// next run (CryptoPaymentUnlink).
const cryptoPaymentRefundSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE crypto_payment_intent
		ADD COLUMN IF NOT EXISTS refund_secret bytea NULL,
		ADD COLUMN IF NOT EXISTS refund_hash bytea NULL;
	ALTER TABLE solana_payment_intent
		ADD COLUMN IF NOT EXISTS refund_secret bytea NULL,
		ADD COLUMN IF NOT EXISTS refund_hash bytea NULL;
	CREATE UNIQUE INDEX IF NOT EXISTS crypto_payment_intent_refund_hash
		ON crypto_payment_intent (refund_hash)
		WHERE refund_hash IS NOT NULL;
	CREATE UNIQUE INDEX IF NOT EXISTS solana_payment_intent_refund_hash
		ON solana_payment_intent (refund_hash)
		WHERE refund_hash IS NOT NULL;
	CREATE INDEX IF NOT EXISTS crypto_payment_intent_balance_code
		ON crypto_payment_intent (balance_code_id)
		WHERE balance_code_id IS NOT NULL;
`

func CryptoPaymentRefundSchemaMigrationVersion() int {
	return sqlMigrationVersion(cryptoPaymentRefundSchemaSql)
}
