// The Google Play purchases moved from accounts that are gone (server
// play_purchase_move_schema.go) belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table keyed by the purchase token. credited_expiry_time is
// its one nullable column, and none has a default. The rows the migration adds to
// deleted_network are not monitored, as with every data step in this catalog.
// Follow the migration's position after merges instead of pinning a number.
var playPurchaseMoveMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.PlayPurchaseMoveSchemaMigrationVersion(),
		"Google Play purchases moved from accounts that are gone",
		migrationFp2Table("play_purchase_move"),
		snMainnetMigrationColumns("play_purchase_move",
			snMainnetMigrationColumn{name: "purchase_token", kind: "text", notNull: true},
			snMainnetMigrationColumn{name: "from_network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "to_network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "credited_expiry_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "move_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("play_purchase_move", "PRIMARY KEY (purchase_token)"))
})
