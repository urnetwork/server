// The providers held in reserve for the countries with too few (server
// provider_country_reserve_schema.go) belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table keyed by the provider, with no default. Every score
// export replaces its rows, and they are not monitored here.
// Follow the migration's position after merges instead of pinning a number.
var providerCountryReserveMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProviderCountryReserveSchemaMigrationVersion(),
		"the providers held in reserve for countries with too few",
		migrationFp2Table("provider_country_reserve"),
		snMainnetMigrationColumns("provider_country_reserve",
			snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "serving", kind: "boolean", notNull: true},
			snMainnetMigrationColumn{name: "expire_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("provider_country_reserve", "PRIMARY KEY (client_id)"))
})
