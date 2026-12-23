// The daily free grant's progress (server
// transfer_balance_grant_progress_schema.go, model/free_grant_day_model.go)
// belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table: a day's cursor, amounts and counts, keyed by the
// grant kind and the day. Follow the migration's position after merges instead
// of pinning a number.
var transferBalanceGrantProgressMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.TransferBalanceGrantProgressSchemaMigrationVersion(),
		"daily grant progress",
		migrationFp2Table("transfer_balance_grant_progress"),
		snMainnetMigrationColumns("transfer_balance_grant_progress",
			snMainnetMigrationColumn{name: "grant_kind", kind: "character varying(32)", notNull: true},
			snMainnetMigrationColumn{name: "start_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "end_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "byte_count", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "seeker_byte_count", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "pass", kind: "smallint", notNull: true},
			snMainnetMigrationColumn{name: "cursor_network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "scanned_count", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "granted_count", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "repaired_count", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "complete_time", kind: "timestamp without time zone"}),
		snMainnetMigrationConstraints("transfer_balance_grant_progress", "PRIMARY KEY (grant_kind, start_time)"))
})
