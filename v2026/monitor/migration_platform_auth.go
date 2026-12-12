// The fronts' post-quantum server keys (server platform_auth_schema.go,
// model/platform_auth_model.go) belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table: each server key the issuer made for a front
// host, its certificate and sealed seed, and who issued it, when and on
// which schedule, keyed by the certificate's hash and read by host and end,
// and by issue time. Follow the migration's position after merges instead of
// pinning a number.
var platformAuthServerKeyMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.PlatformAuthServerKeySchemaMigrationVersion(),
		"the fronts' post-quantum server keys",
		migrationFp2Table("platform_auth_server_key"),
		snMainnetMigrationColumns("platform_auth_server_key",
			snMainnetMigrationColumn{name: "certificate_hash", kind: "bytea", notNull: true},
			snMainnetMigrationColumn{name: "host", kind: "character varying(128)", notNull: true},
			snMainnetMigrationColumn{name: "purpose", kind: "smallint", notNull: true},
			snMainnetMigrationColumn{name: "issuer_key_id", kind: "bytea", notNull: true},
			snMainnetMigrationColumn{name: "not_before", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "not_after", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "issue_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "issuer_host", kind: "character varying(128)", notNull: true},
			snMainnetMigrationColumn{name: "schedule", kind: "character varying(16)", notNull: true},
			snMainnetMigrationColumn{name: "certificate", kind: "bytea", notNull: true},
			snMainnetMigrationColumn{name: "wrapped_seed", kind: "bytea", notNull: true}),
		snMainnetMigrationConstraints("platform_auth_server_key", "PRIMARY KEY (certificate_hash)"),
		migrationFp2Index("platform_auth_server_key", "platform_auth_server_key_host_not_after", "host, not_after", "", false),
		migrationFp2Index("platform_auth_server_key", "platform_auth_server_key_issue_time", "issue_time", "", false))
})
