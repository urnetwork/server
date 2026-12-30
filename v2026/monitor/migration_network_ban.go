// Network bans (server network_ban_schema.go, model/network_ban_model.go)
// belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table: a banned network, keyed by the network, with the
// reason and the time, and nothing else. Follow the migration's position after
// merges instead of pinning a number.
var networkBanMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.NetworkBanSchemaMigrationVersion(),
		"network bans",
		migrationFp2Table("network_ban"),
		snMainnetMigrationColumns("network_ban",
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "reason", kind: "character varying(64)", notNull: true},
			snMainnetMigrationColumn{name: "ban_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("network_ban", "PRIMARY KEY (network_id)"))
})
