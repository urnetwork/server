// The kept destination catalog (server provider_egress_catalog_schema.go,
// model/provider_egress_catalog_model.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table of at most one row: the last catalog that loaded.
// Follow the migration's position after merges instead of pinning a number.
var providerEgressCatalogMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProviderEgressCatalogSchemaMigrationVersion(),
		"last destination catalog that loaded",
		migrationFp2Table("provider_egress_catalog"),
		snMainnetMigrationColumns("provider_egress_catalog",
			snMainnetMigrationColumn{name: "singleton", kind: "boolean", notNull: true, defaultExpression: "true"},
			snMainnetMigrationColumn{name: "config_version", kind: "character varying(128)", notNull: true},
			snMainnetMigrationColumn{name: "content", kind: "text", notNull: true},
			snMainnetMigrationColumn{name: "store_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("provider_egress_catalog", "PRIMARY KEY (singleton)", "CHECK (singleton)"))
})
