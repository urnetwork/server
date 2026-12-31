// The real country of a provider (server provider_real_country_schema.go) belongs to the
// migration catalog: nullable columns on two tables, a migration each.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migrations' positions after merges instead of pinning numbers.
var providerRealCountryMigrationContracts = migrationCatalogValue(func() []snMainnetMigrationContract {
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(
			server.ConnectionRealCountrySchemaMigrationVersion(),
			"the real country of a connection",
			snMainnetMigrationColumns("network_client_location",
				snMainnetMigrationColumn{name: "real_country_location_id", kind: "uuid"})),
		migrationCurrentSuffix(
			server.RollupRealCountrySchemaMigrationVersion(),
			"the connection's country beside a provider's real one",
			snMainnetMigrationColumns("network_client_location_reliability",
				snMainnetMigrationColumn{name: "connection_country_location_id", kind: "uuid"})),
	}
})
