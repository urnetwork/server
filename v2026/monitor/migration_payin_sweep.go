// The weekly pay-in sweep (server payin_sweep_schema.go,
// model/payin_sweep_model.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Two durable ordinary tables: the sweep's state, one versioned row per mode,
// and its append-only event ledger, keyed by event id and read by mode and
// time. Follow the migration's position after merges instead of pinning a
// number.
var payinSweepMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.PayinSweepSchemaMigrationVersion(),
		"the weekly pay-in sweep",
		migrationFp2Table("payin_sweep_state"),
		snMainnetMigrationColumns("payin_sweep_state",
			snMainnetMigrationColumn{name: "mode", kind: "character varying(8)", notNull: true},
			snMainnetMigrationColumn{name: "version", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "state", kind: "text", notNull: true},
			snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("payin_sweep_state", "PRIMARY KEY (mode)"),
		migrationFp2Table("payin_sweep_event"),
		snMainnetMigrationColumns("payin_sweep_event",
			snMainnetMigrationColumn{name: "event_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "mode", kind: "character varying(8)", notNull: true},
			snMainnetMigrationColumn{name: "kind", kind: "character varying(32)", notNull: true},
			snMainnetMigrationColumn{name: "event_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "data", kind: "text", notNull: true}),
		snMainnetMigrationConstraints("payin_sweep_event", "PRIMARY KEY (event_id)"),
		migrationFp2Index("payin_sweep_event", "payin_sweep_event_mode_time", "mode, event_time", "", false))
})
