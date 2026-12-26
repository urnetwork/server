// The payout holds' record of their networks' extenders (server
// st_payout_hold_extender_schema.go, owner decision 56, 2026-12-12) belongs to
// the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table, a row per held network and extender id. Follow
// the migration's position after merges instead of pinning a number. Without
// it a held epoch's census cannot be built, and an account deletion of a held
// network cannot stub its extenders.
var stPayoutHoldExtenderMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.StPayoutHoldExtenderSchemaMigrationVersion(),
		"the payout holds' record of their networks' extenders",
		migrationFp2Table("st_payout_hold_extender"),
		snMainnetMigrationColumns("st_payout_hold_extender",
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "extender_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "record_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "hold_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("st_payout_hold_extender", "PRIMARY KEY (network_id, extender_id)"))
})
