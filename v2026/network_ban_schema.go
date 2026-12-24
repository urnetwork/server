package server

// Network bans (model/network_ban_model.go): a banned network mints no
// credential, so it signs in to nothing and creates no client or hosted proxy,
// and its hosted proxies are removed. The record is the network, the reason
// and the time, and nothing else: nothing of what caused the ban. One row per
// network. It goes with its network (model/network_deletion_cleanup.go).
//
// A new table only, under a five-second lock bound. The running release never
// reads it.
const networkBanSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS network_ban (
		network_id uuid NOT NULL,
		reason varchar(64) NOT NULL,
		ban_time timestamp NOT NULL,
		PRIMARY KEY (network_id)
	);
`

// The position of the migration, for its tests and the monitor's contract.
func NetworkBanSchemaMigrationVersion() int {
	return sqlMigrationVersion(networkBanSchemaSql)
}
