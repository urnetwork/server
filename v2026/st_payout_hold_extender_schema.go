package server

// The extender ids each payout hold's network had while the hold named it
// (owner decision 56, 2026-12-12, "Holds match extender ids";
// controller/st_ledger_v2_payout_hold.go, model/st_payout_hold_extender.go):
// one row per held network and extender id, with when it was first recorded
// and when a hold last named its network. A hold matches its network's
// extender census rows by these ids, so an account deletion, which stubs the
// account's extenders at once and leaves them naming no network, does not take
// them out of the hold.
//
// The taskworker writes it, and the account deletion for a held network; the
// migration writes no row. A new table, created only when absent, under a
// five-second lock bound. Nothing existing is locked, read or rewritten, and
// the running release never reads it. Apply before deploying the taskworker
// and the api that use it.
const stPayoutHoldExtenderSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS st_payout_hold_extender (
		network_id uuid NOT NULL,
		extender_id uuid NOT NULL,
		record_time timestamp NOT NULL,
		hold_time timestamp NOT NULL,
		PRIMARY KEY (network_id, extender_id)
	);
`

// The position of the migration, for its tests and the monitor's contract.
func StPayoutHoldExtenderSchemaMigrationVersion() int {
	return sqlMigrationVersion(stPayoutHoldExtenderSchemaSql)
}
