// Network ban warnings (server network_ban_warning_schema.go,
// model/network_ban_warning_model.go) belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table: a warned network, keyed by the network and the
// reason, with the time, and nothing else. Follow the migration's position
// after merges instead of pinning a number.
var networkBanWarningMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.NetworkBanWarningSchemaMigrationVersion(),
		"network ban warnings",
		migrationFp2Table("network_ban_warning"),
		snMainnetMigrationColumns("network_ban_warning",
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "reason", kind: "character varying(64)", notNull: true},
			snMainnetMigrationColumn{name: "warn_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("network_ban_warning", "PRIMARY KEY (network_id, reason)"))
})
