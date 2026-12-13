// The provider list's hourly transfer rollup (server
// provider_transfer_rollup_schema.go, model/provider_transfer_rollup.go)
// belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Three durable ordinary tables: a day row per provider client with the day's
// hourly settled bytes, kept half empty for its hourly rewrites; a row per
// rolled hour; and the contracts an hour counted before their outcome. Follow
// the migration's position after merges instead of pinning a number.
var providerTransferRollupMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProviderTransferRollupSchemaMigrationVersion(),
		"the provider list's hourly transfer rollup",
		migrationFp2Table("provider_transfer_day"),
		snMainnetMigrationColumns("provider_transfer_day",
			snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "day", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "hour_byte_counts", kind: "bigint[]", notNull: true}),
		snMainnetMigrationConstraints("provider_transfer_day", "PRIMARY KEY (client_id, day)"),
		migrationFillfactor("provider_transfer_day", 50),
		migrationFp2Index("provider_transfer_day", "provider_transfer_day_day", "day", "", false),
		migrationFp2Table("provider_transfer_hour"),
		snMainnetMigrationColumns("provider_transfer_hour",
			snMainnetMigrationColumn{name: "hour_start", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "roll_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "contract_count", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "byte_count", kind: "bigint", notNull: true}),
		snMainnetMigrationConstraints("provider_transfer_hour", "PRIMARY KEY (hour_start)"),
		migrationFp2Table("provider_transfer_unresolved"),
		snMainnetMigrationColumns("provider_transfer_unresolved",
			snMainnetMigrationColumn{name: "contract_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "hour_start", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "byte_count", kind: "bigint", notNull: true}),
		snMainnetMigrationConstraints("provider_transfer_unresolved", "PRIMARY KEY (contract_id, hour_start)"),
		migrationFp2Index("provider_transfer_unresolved", "provider_transfer_unresolved_hour_start", "hour_start, contract_id", "", false))
})
