package server

// Network ban warnings (model/network_ban_warning_model.go; owner 2026-12-20:
// "Warn first, ban on repeat"): the first hosted proxy SMTP attempt of a
// network records a warning, not a ban, and a repeat within the warning's
// window bans. The record is the network, the reason and the time of the
// warning, and nothing else: nothing of what caused it. One row per network
// and reason, so every api and proxy process reads the same window across
// restarts. It goes with its network (model/network_deletion_cleanup.go).
//
// A new table only, under a five-second lock bound. The running release never
// reads it.
const networkBanWarningSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS network_ban_warning (
		network_id uuid NOT NULL,
		reason varchar(64) NOT NULL,
		warn_time timestamp NOT NULL,
		PRIMARY KEY (network_id, reason)
	);
`

// The position of the migration, for its tests and the monitor's contract.
func NetworkBanWarningSchemaMigrationVersion() int {
	return sqlMigrationVersion(networkBanWarningSchemaSql)
}
