package server

// A Gamma purchase made while another one of the account is being charged
// (controller/gamma_controller.go gammaStartPurchase): it waits, and is charged
// right after. It names the purchases it was made beside, and keeps the lifetime it
// gets once their charges are done; until then expires_at is the end of the wait.
//
// Two nullable columns without a default: a catalog change only, nothing
// rewritten, under a five-second lock bound. The running release reads and writes
// neither, and charges no purchase that waits: to it the purchase has expired, or
// another plan was paid since. Apply before deploying the api and the taskworker
// that write them.
const gammaSecondPurchaseSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE gamma_payment_intent
	ADD COLUMN IF NOT EXISTS beside_intent_ids uuid[] NULL,
	ADD COLUMN IF NOT EXISTS after_wait_expires_at timestamp NULL;
`

// The position of the migration, for its tests and the monitor's contract.
func GammaSecondPurchaseSchemaMigrationVersion() int {
	return sqlMigrationVersion(gammaSecondPurchaseSchemaSql)
}
