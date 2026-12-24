// network_client's pages kept a tenth free and its vacuum at a pace of its own
// (server network_client_storage_schema.go, owner 2026-12-14) belong to the
// migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// The table's own autovacuum pace: a 2 ms delay and a limit of 1000 a round,
// outside the budget the workers on tables without cost settings share.
const networkClientVacuumPaceArtifactQuery = `EXISTS (SELECT 1 FROM pg_class relation
		WHERE relation.oid = to_regclass('public.network_client')
		AND coalesce(relation.reloptions, ARRAY[]::text[]) @> ARRAY['autovacuum_vacuum_cost_delay=2','autovacuum_vacuum_cost_limit=1000']::text[])`

// Follow the migration's position after merges instead of pinning a number.
// Table settings only: the fillfactor keeps connect's write of has_connected
// and price_tier on its page, and the pace lets a vacuum pass end.
var networkClientStorageMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.NetworkClientStorageMigrationVersion(),
		"network_client's pages kept a tenth free, its vacuum at a pace of its own",
		migrationFillfactor("network_client", 90),
		networkClientVacuumPaceArtifactQuery)
})
