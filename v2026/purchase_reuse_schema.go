package server

// One open purchase per account and item (controller/gamma_controller.go
// gammaPurchaseStart.issue, controller/crypto_pay_controller.go
// cryptoStartIntent): a purchase for an account, or for a named network, is
// handed its open Gamma intent or crypto invoice again rather than a second
// one, and the biller charges every open Gamma intent its deposit can pay.
// Two copies of one purchase that both looked before either recorded (a
// resend that arrives while the first copy still runs, or two copies sent
// together) recorded two. The open purchase that is handed out again now
// holds its purchase's slot (reusable), and one unique index per table keeps
// one holder per purchase: a Gamma intent's network, deposit hotkey, item and
// delivery; a crypto invoice's network, coin, item and delivery. A holder
// leaves the slot when it is paid or voided (the index's predicate), and an
// expired one, or one no longer handed out (passed over since another plan
// was paid, or held for review), when the next purchase takes the slot. Open
// cannot be the predicate itself: it depends on the time.
//
// One nullable boolean column, without a default, on each table, and one
// unique partial index on each, which no row matches until the release that
// sets the column runs; created only when absent, under a five-second lock
// bound. Nothing is rewritten: each index build reads its table once, holding
// the table's writes for that read (purchase tables, small next to the
// contract and usage tables; an operator may build the indexes CONCURRENTLY
// out of band first, after the columns, which the IF NOT EXISTS gates then
// keep). The running release neither reads nor writes the column, and its
// inserts leave it null, outside the indexes.
const purchaseReuseSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE gamma_payment_intent ADD COLUMN IF NOT EXISTS reusable bool NULL;
	CREATE UNIQUE INDEX IF NOT EXISTS gamma_payment_intent_reusable
	ON gamma_payment_intent (network_id, hotkey, item, delivery)
	WHERE reusable AND credited_at IS NULL AND voided_at IS NULL;
	ALTER TABLE crypto_payment_intent ADD COLUMN IF NOT EXISTS reusable bool NULL;
	CREATE UNIQUE INDEX IF NOT EXISTS crypto_payment_intent_reusable
	ON crypto_payment_intent (network_id, asset, item, delivery)
	WHERE reusable AND credited_at IS NULL AND voided_at IS NULL;
`

// The position of the migration, for its tests and the monitor's contract.
func PurchaseReuseSchemaMigrationVersion() int {
	return sqlMigrationVersion(purchaseReuseSchemaSql)
}
