// The address a password reset code was sent to, kept as a keyed hash while
// the code lives (server user_auth_reset_address_schema.go), belongs to the
// migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One nullable uuid column without a default, and a partial index over the
// codes that keep one, by the time they were sent. Follow the migration's
// position after merges instead of pinning a number.
var userAuthResetAddressMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.UserAuthResetAddressSchemaMigrationVersion(),
		"the address a password reset code was sent to, kept while it lives",
		snMainnetMigrationColumns("user_auth_reset",
			snMainnetMigrationColumn{name: "user_auth_hash", kind: "uuid"}),
		migrationFp2Index("user_auth_reset", "user_auth_reset_user_auth_hash_time", "reset_time",
			"(user_auth_hash IS NOT NULL)", false))
})
