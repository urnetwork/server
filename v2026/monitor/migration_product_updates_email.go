// The product-updates email of a network with no email login (server
// product_updates_email_schema.go, model/product_updates_email.go) belongs to
// the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table keyed by the consent: the address with its
// consent evidence and its double opt-in. The partial unique index keeps at
// most one live consent per network, the confirmation link finds its row by
// the token's hash, and the network and address lookups have their indexes.
// Follow the migration's position after merges instead of pinning a number.
// The default expressions are the catalog's own text on PostgreSQL 18. The
// evidence keeps a no-marketing bit in place of consent_ip_country since the
// mail policy outcomes migration (mailPolicyOutcomesMigrationContract, owner
// 2026-12-10), which empties the country column; a later release drops it.
var productUpdatesEmailMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProductUpdatesEmailSchemaMigrationVersion(),
		"product updates email",
		migrationFp2Table("network_product_updates_email"),
		snMainnetMigrationColumns("network_product_updates_email",
			snMainnetMigrationColumn{name: "consent_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "email", kind: "character varying(256)", notNull: true},
			snMainnetMigrationColumn{name: "consent_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "consent_text_version", kind: "character varying(64)", notNull: true},
			snMainnetMigrationColumn{name: "consent_platform", kind: "character varying(16)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "consent_app_version", kind: "character varying(64)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "consent_locale", kind: "character varying(32)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "consent_surface", kind: "character varying(16)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "consent_ip_country", kind: "character varying(2)", notNull: true, defaultExpression: "''::character varying"},
			snMainnetMigrationColumn{name: "confirm_token_hash", kind: "bytea"},
			snMainnetMigrationColumn{name: "confirm_sent_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "confirm_send_count", kind: "integer", notNull: true, defaultExpression: "0"},
			snMainnetMigrationColumn{name: "confirm_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "end_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "end_reason", kind: "character varying(32)", notNull: true, defaultExpression: "''::character varying"}),
		snMainnetMigrationConstraints("network_product_updates_email", "PRIMARY KEY (consent_id)"),
		migrationFp2Index("network_product_updates_email", "network_product_updates_email_live", "network_id", "(end_time IS NULL)", true),
		migrationFp2Index("network_product_updates_email", "network_product_updates_email_network_consent_time", "network_id, consent_time", "", false),
		migrationFp2Index("network_product_updates_email", "network_product_updates_email_confirm_token", "confirm_token_hash", "", true),
		migrationFp2Index("network_product_updates_email", "network_product_updates_email_lower_email", "lower((email)::text)", "", false))
})
