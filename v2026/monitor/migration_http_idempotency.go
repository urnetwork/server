// The durable idempotency records (server http_idempotency_schema.go,
// router/idempotency_store.go) belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table: a money route's keyed request, its claim or its
// sealed answer, keyed by a digest and read by expiry for its cleanup. Follow
// the migration's position after merges instead of pinning a number.
var httpIdempotencyMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.HttpIdempotencySchemaMigrationVersion(),
		"durable idempotency records",
		migrationFp2Table("http_idempotency_record"),
		snMainnetMigrationColumns("http_idempotency_record",
			snMainnetMigrationColumn{name: "record_key", kind: "bytea", notNull: true},
			snMainnetMigrationColumn{name: "value", kind: "bytea", notNull: true},
			snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "expire_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("http_idempotency_record", "PRIMARY KEY (record_key)"),
		migrationFp2Index("http_idempotency_record", "http_idempotency_record_expire_time", "expire_time", "", false))
})
