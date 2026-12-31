// The providers whose pings contradict the country they are listed in (server
// provider_country_verdict_schema.go) belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table keyed by the provider, with no default. Every derivation
// replaces its rows, and they are not monitored here.
// Follow the migration's position after merges instead of pinning a number.
var providerCountryVerdictMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProviderCountryVerdictSchemaMigrationVersion(),
		"the providers whose pings contradict their listed country",
		migrationFp2Table("provider_country_verdict"),
		snMainnetMigrationColumns("provider_country_verdict",
			snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "listed_country_code", kind: "character varying(2)", notNull: true},
			snMainnetMigrationColumn{name: "measured_country_code", kind: "character varying(2)", notNull: true},
			snMainnetMigrationColumn{name: "act_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "last_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "expire_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "in_force", kind: "boolean", notNull: true}),
		snMainnetMigrationConstraints("provider_country_verdict", "PRIMARY KEY (client_id)"))
})
