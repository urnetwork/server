// An extender's history matched to its readers (server
// extender_history_schema.go, owner 2026-12-12) belongs to the migration
// catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
// Without the column an activation cannot be stored. It is nullable with no
// default, so the rows stored before it read null until the migration fills
// them.
var extenderHistoryMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ExtenderHistorySchemaVersion(),
		"the extender directory's activation radius beside the place it keeps",
		snMainnetMigrationColumns("network_extender",
			snMainnetMigrationColumn{name: "accuracy_km", kind: "real"}))
})
