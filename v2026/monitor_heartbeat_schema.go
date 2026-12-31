package server

// The monitor's write heartbeat (monitor pg_freeze_heartbeat.go, SIGNALS.md
// §2.2b): the continuous watcher rewrites one row every 100 ms on its own
// direct session, and a write that takes a second or more measures a
// whole-database freeze. The row is a slot number, the time of the last write
// and a count of writes: no id. No service reads or writes it.
//
// A new table only, under a five-second lock bound. The running release never
// reads it.
const monitorHeartbeatSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS monitor_heartbeat (
		heartbeat_slot smallint NOT NULL,
		beat_time timestamp NOT NULL,
		beat_count bigint NOT NULL,
		PRIMARY KEY (heartbeat_slot)
	);
`

// The position of the migration, for its tests and the monitor's contract.
func MonitorHeartbeatSchemaMigrationVersion() int {
	return sqlMigrationVersion(monitorHeartbeatSchemaSql)
}
