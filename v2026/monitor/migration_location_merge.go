// The merged location ids (server location_merge_schema.go,
// model/location_merge_model.go) belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table: each merged row's id with the row it was merged
// into. Follow the migration's position after merges instead of pinning a number.
var locationMergeMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.LocationMergeSchemaMigrationVersion(),
		"merged location ids",
		migrationFp2Table("location_merge"),
		snMainnetMigrationColumns("location_merge",
			snMainnetMigrationColumn{name: "merged_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "location_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "merge_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("location_merge", "PRIMARY KEY (merged_id)"))
})
