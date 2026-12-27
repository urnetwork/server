// The unique exits' address under a cutover's second key (server
// db_proxy_unique_exit_schema.go, provider sweep Q5) belongs to the migration
// catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
// Nullable with no default: a probe ingest writes it only while two secrets
// key the exits, and the 24-hour clear empties it with the key.
var proxyUniqueExitEgressKeyAltMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProxyUniqueExitEgressKeyAltMigrationVersion(),
		"the unique exits' probed address under a cutover's second key",
		snMainnetMigrationColumns("provider_egress_location",
			snMainnetMigrationColumn{name: "egress_key_alt", kind: "bytea"}))
})
