package server

// The weekly pay-in sweep (controller/payin_sweep.go): the sweep's state, one
// versioned row per mode (shadow or live), and its append-only event ledger,
// which records every step and every write before or as it is made, for
// accounting and review. The state is the sweep's own JSON; it names no
// customer and holds no key.
//
// Two new tables and one index on the new ledger, created only when absent,
// under a five-second lock bound. The running release never reads them.
const payinSweepSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS payin_sweep_state (
		mode varchar(8) NOT NULL,
		version bigint NOT NULL,
		state text NOT NULL,
		update_time timestamp NOT NULL,
		PRIMARY KEY (mode)
	);
	CREATE TABLE IF NOT EXISTS payin_sweep_event (
		event_id uuid NOT NULL,
		mode varchar(8) NOT NULL,
		kind varchar(32) NOT NULL,
		event_time timestamp NOT NULL,
		data text NOT NULL,
		PRIMARY KEY (event_id)
	);
	CREATE INDEX IF NOT EXISTS payin_sweep_event_mode_time
	ON payin_sweep_event (mode, event_time);
`

// The position of the migration, for its tests and the monitor's contract.
func PayinSweepSchemaMigrationVersion() int {
	return sqlMigrationVersion(payinSweepSchemaSql)
}
