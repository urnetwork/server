// The day a guest account was last used (server guest_use_day_schema.go) belongs to
// the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table keyed by the network, with no default. Its rows come and
// go with the plans of guest accounts, and are not monitored.
// Follow the migration's position after merges instead of pinning a number.
var guestUseDayMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.GuestUseDaySchemaMigrationVersion(),
		"the day a guest account was last used",
		migrationFp2Table("guest_use_day"),
		snMainnetMigrationColumns("guest_use_day",
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "use_day", kind: "date", notNull: true}),
		snMainnetMigrationConstraints("guest_use_day", "PRIMARY KEY (network_id)"))
})
