// Where a device's unique exit is drawn, placed by its exit's country in
// place of the country a row kept of its caller (server
// unique_exit_place_schema.go, owner 2026-12-10: a client that does not
// provide keeps no location), belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
// Without the column a unique-exit row cannot be read. It is NOT NULL with a
// constant default, so every row stored before it reads false until the
// rewrite after the deploy.
var uniqueExitPlaceMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.UniqueExitPlaceSchemaVersion(),
		"a device's unique exit placed by its exit's country in place of its caller's",
		snMainnetMigrationColumns("proxy_unique_exit",
			snMainnetMigrationColumn{name: "specs_in_exit_country", kind: "boolean", notNull: true, defaultExpression: "false"}))
})
