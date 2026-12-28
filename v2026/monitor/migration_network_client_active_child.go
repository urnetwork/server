// The descendant walk's index of active children by parent (server
// db_network_client_active_child_index.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Versioned by its position wherever a merge places it. The migration builds
// the index concurrently, so the contract reads it as the index catalog does:
// present only once valid and ready, with its complete definition and
// predicate.
var activeChildNetworkClientIndexMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ActiveChildNetworkClientIndexMigrationVersion(),
		"active child clients by parent",
		migrationFp2Index("network_client", "network_client_active_child_source_client_id", "source_client_id, client_id",
			"(active AND (source_client_id IS NOT NULL))", false))
})
