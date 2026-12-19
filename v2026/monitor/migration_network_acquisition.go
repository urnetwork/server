// Where a sign-up came from (server network_acquisition_schema.go,
// model/network_acquisition_model.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
// The default expressions are the catalog's own text on PostgreSQL 18.
var networkAcquisitionMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.NetworkAcquisitionMigrationVersion(),
		"network acquisition",
		migrationFp2Table("network_acquisition"),
		snMainnetMigrationColumns("network_acquisition",
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "channel", kind: "character varying(16)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "utm_source", kind: "character varying(64)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "utm_medium", kind: "character varying(64)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "utm_campaign", kind: "character varying(64)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "utm_content", kind: "character varying(64)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "utm_term", kind: "character varying(64)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "referrer_host", kind: "character varying(128)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "landing_path", kind: "character varying(128)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("network_acquisition", "PRIMARY KEY (network_id)"))
})
