// One-click unsubscribe (server email_unsubscribe_schema.go,
// model/email_unsubscribe_model.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table: an address's opt-out of one stream, keyed by the
// digest of the address and the stream, with the time, and nothing else.
// Follow the migration's position after merges instead of pinning a number.
var emailUnsubscribeMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.EmailUnsubscribeSchemaMigrationVersion(),
		"one-click unsubscribe",
		migrationFp2Table("email_unsubscribe"),
		snMainnetMigrationColumns("email_unsubscribe",
			snMainnetMigrationColumn{name: "user_auth_hash", kind: "bytea", notNull: true},
			snMainnetMigrationColumn{name: "stream", kind: "character varying(32)", notNull: true},
			snMainnetMigrationColumn{name: "unsubscribe_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("email_unsubscribe", "PRIMARY KEY (user_auth_hash, stream)"))
})
