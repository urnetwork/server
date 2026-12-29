// The pg-freeze write heartbeat's table (server monitor_heartbeat_schema.go,
// SIGNALS.md §2.2b) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table: a slot, the time of its last write and a count
// of writes, keyed by the slot, and nothing else. Follow the migration's
// position after merges instead of pinning a number.
var monitorHeartbeatMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.MonitorHeartbeatSchemaMigrationVersion(),
		"monitor write heartbeat",
		migrationFp2Table("monitor_heartbeat"),
		snMainnetMigrationColumns("monitor_heartbeat",
			snMainnetMigrationColumn{name: "heartbeat_slot", kind: "smallint", notNull: true},
			snMainnetMigrationColumn{name: "beat_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "beat_count", kind: "bigint", notNull: true}),
		snMainnetMigrationConstraints("monitor_heartbeat", "PRIMARY KEY (heartbeat_slot)"))
})
