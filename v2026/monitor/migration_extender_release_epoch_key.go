// The gated release's epoch keys (server extender_release_epoch_key_schema.go,
// owner 2026-12-12) belong to the migration catalog.
package monitor

import (
	"fmt"

	"github.com/urnetwork/server/v2026"
)

// Follow the migration's position after merges instead of pinning a number.
// Without the table a release with receipts cannot name a device's counts. The
// table is UNLOGGED on purpose, so no WAL record or base backup carries a key:
// a durable copy would keep each epoch's key past its deletion.
var extenderReleaseEpochKeyMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ExtenderReleaseEpochKeySchemaMigrationVersion(),
		"the gated release's epoch keys, unlogged",
		fmt.Sprintf(`EXISTS (SELECT 1 FROM pg_class WHERE oid=to_regclass('public.%s')
		AND relkind='r' AND relpersistence='u')`, "extender_release_epoch_key"),
		snMainnetMigrationColumns("extender_release_epoch_key",
			snMainnetMigrationColumn{name: "epoch", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "epoch_key", kind: "bytea", notNull: true},
			snMainnetMigrationColumn{name: "expire_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("extender_release_epoch_key", "PRIMARY KEY (epoch)"),
		migrationFp2Index("extender_release_epoch_key", "extender_release_epoch_key_expire_time", "expire_time", "", false))
})
