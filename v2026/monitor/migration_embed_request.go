// Self-serve Embed (server embed_request_schema.go,
// model/network_embed_request_model.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Two durable ordinary tables from one migration: a network's request for an
// Embed starter pack with the owner's decision and offer, keyed by the
// network and read by status and request time; and each acceptance of the
// Embed terms, keyed by the acceptance and read by network and time. Follow
// the migration's position after merges instead of pinning a number. The
// default expression is the catalog's own text on PostgreSQL 18.
var embedRequestMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.EmbedRequestSchemaMigrationVersion(),
		"self-serve Embed requests and terms acceptances",
		migrationFp2Table("embed_request"),
		snMainnetMigrationColumns("embed_request",
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "user_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "app_name", kind: "character varying(128)", notNull: true},
			snMainnetMigrationColumn{name: "website", kind: "character varying(256)", notNull: true},
			snMainnetMigrationColumn{name: "use_case", kind: "character varying(4000)", notNull: true},
			snMainnetMigrationColumn{name: "expected_monthly_users", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "expected_monthly_byte_count", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "request_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "status", kind: "character varying(16)", notNull: true},
			snMainnetMigrationColumn{name: "decision_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "offer_client_limit", kind: "integer"},
			snMainnetMigrationColumn{name: "offer_monthly_byte_count", kind: "bigint"},
			snMainnetMigrationColumn{name: "offer_months", kind: "integer"},
			snMainnetMigrationColumn{name: "offer_terms_version", kind: "character varying(16)"},
			snMainnetMigrationColumn{name: "accept_time", kind: "timestamp without time zone"}),
		snMainnetMigrationConstraints("embed_request", "PRIMARY KEY (network_id)"),
		migrationFp2Index("embed_request", "embed_request_status_request_time", "status, request_time", "", false),
		migrationFp2Table("embed_terms_acceptance"),
		snMainnetMigrationColumns("embed_terms_acceptance",
			snMainnetMigrationColumn{name: "acceptance_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "user_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "terms_version", kind: "character varying(16)", notNull: true},
			snMainnetMigrationColumn{name: "terms_sha256", kind: "character(64)", notNull: true},
			snMainnetMigrationColumn{name: "accept_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "client_ip", kind: "character varying(64)", notNull: true, defaultExpression: "''::character varying"}),
		snMainnetMigrationConstraints("embed_terms_acceptance", "PRIMARY KEY (acceptance_id)"),
		migrationFp2Index("embed_terms_acceptance", "embed_terms_acceptance_network_accept_time", "network_id, accept_time", "", false))
})

// One durable ordinary table: each request a new request replaced, as it
// stood, with the time it was replaced, keyed by its own id and read by
// network and request time. Follow the migration's position after merges.
var embedRequestHistoryMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.EmbedRequestHistorySchemaMigrationVersion(),
		"self-serve Embed request history",
		migrationFp2Table("embed_request_history"),
		snMainnetMigrationColumns("embed_request_history",
			snMainnetMigrationColumn{name: "history_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "user_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "app_name", kind: "character varying(128)", notNull: true},
			snMainnetMigrationColumn{name: "website", kind: "character varying(256)", notNull: true},
			snMainnetMigrationColumn{name: "use_case", kind: "character varying(4000)", notNull: true},
			snMainnetMigrationColumn{name: "expected_monthly_users", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "expected_monthly_byte_count", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "request_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "status", kind: "character varying(16)", notNull: true},
			snMainnetMigrationColumn{name: "decision_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "offer_client_limit", kind: "integer"},
			snMainnetMigrationColumn{name: "offer_monthly_byte_count", kind: "bigint"},
			snMainnetMigrationColumn{name: "offer_months", kind: "integer"},
			snMainnetMigrationColumn{name: "offer_terms_version", kind: "character varying(16)"},
			snMainnetMigrationColumn{name: "accept_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "archive_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("embed_request_history", "PRIMARY KEY (history_id)"),
		migrationFp2Index("embed_request_history", "embed_request_history_network_request_time", "network_id, request_time", "", false))
})
