// The gated tier's ledger split, a client's rows without a country and a
// country's counts without a client (server extender_ledger_split_schema.go,
// owner 2026-12-11), belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
// Without the columns a release or a block report cannot be recorded, and
// without the count tables nothing can be counted. The columns are NOT NULL
// with a constant default, so every row stored before them reads false; the
// emptied country columns stay until a later release drops them.
var extenderLedgerSplitMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ExtenderLedgerSplitSchemaVersion(),
		"the extender ledger's client rows without a country and its country counts without a client",
		snMainnetMigrationColumns("network_extender_release",
			snMainnetMigrationColumn{name: "counted", kind: "boolean", notNull: true, defaultExpression: "false"}),
		snMainnetMigrationColumns("network_extender_block_report",
			snMainnetMigrationColumn{name: "counted", kind: "boolean", notNull: true, defaultExpression: "false"}),
		migrationFp2Table("network_extender_release_country"),
		snMainnetMigrationColumns("network_extender_release_country",
			snMainnetMigrationColumn{name: "count_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "extender_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "country_code", kind: "character varying", notNull: true},
			snMainnetMigrationColumn{name: "release_day", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("network_extender_release_country", "PRIMARY KEY (count_id)"),
		migrationFp2Index("network_extender_release_country", "network_extender_release_country_count", "extender_id, country_code, release_day", "", false),
		migrationFp2Index("network_extender_release_country", "network_extender_release_country_day", "release_day", "", false),
		migrationFp2Table("network_extender_block_country"),
		snMainnetMigrationColumns("network_extender_block_country",
			snMainnetMigrationColumn{name: "count_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "extender_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "country_code", kind: "character varying", notNull: true},
			snMainnetMigrationColumn{name: "report_hour", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("network_extender_block_country", "PRIMARY KEY (count_id)"),
		migrationFp2Index("network_extender_block_country", "network_extender_block_country_count", "extender_id, country_code, report_hour", "", false),
		migrationFp2Index("network_extender_block_country", "network_extender_block_country_hour", "report_hour", "", false))
})
