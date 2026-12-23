// The Embed monthly data grant (server network_embed_grant_schema.go,
// model/network_embed_grant_model.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table keyed by the network: the monthly allowance with
// its term, and the month it last granted with that grant's balance. Follow
// the migration's position after merges instead of pinning a number.
var networkEmbedGrantMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.NetworkEmbedGrantSchemaMigrationVersion(),
		"network embed grant",
		migrationFp2Table("network_embed_grant"),
		snMainnetMigrationColumns("network_embed_grant",
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "monthly_byte_count", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "start_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "end_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "cycle_start_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "balance_id", kind: "uuid"},
			snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("network_embed_grant", "PRIMARY KEY (network_id)"))
})
