// The provider list's hourly transfer rollup (server
// provider_transfer_rollup_schema.go, model/provider_transfer_rollup.go)
// belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Three durable ordinary tables: a day row per provider client with the day's
// hourly settled bytes, kept half empty for its hourly rewrites; a row per
// rolled hour; and the contracts an hour counted before their outcome. Follow
// the migration's position after merges instead of pinning a number. From the
// fillfactor migration on, its contract below keeps this custody with the day
// rows packed to 90%.
var providerTransferRollupMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProviderTransferRollupSchemaMigrationVersion(),
		"the provider list's hourly transfer rollup",
		providerTransferRollupCustody(50)...,
	).removedAt(server.ProviderTransferDayFillfactorMigrationVersion())
})

// The rollup's day rows keep a tenth of each page free, not half, since most
// are never rewritten: the rollup's tables, keys and indexes as its migration
// published them, with provider_transfer_day's fillfactor at 90. Versioned by
// its position.
var providerTransferDayFillfactorMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProviderTransferDayFillfactorMigrationVersion(),
		"the provider list's hourly transfer rollup, its day rows packed to 90%",
		providerTransferRollupCustody(90)...,
	)
})

// The rollup's tables, their keys and indexes, and the day rows' fillfactor,
// in the order the rollup's contract published them.
func providerTransferRollupCustody(dayFillfactor int) []string {
	return []string{
		migrationFp2Table("provider_transfer_day"),
		snMainnetMigrationColumns("provider_transfer_day",
			snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "day", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "hour_byte_counts", kind: "bigint[]", notNull: true}),
		snMainnetMigrationConstraints("provider_transfer_day", "PRIMARY KEY (client_id, day)"),
		migrationFillfactor("provider_transfer_day", dayFillfactor),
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
		migrationFp2Index("provider_transfer_unresolved", "provider_transfer_unresolved_hour_start", "hour_start, contract_id", "", false),
	}
}
