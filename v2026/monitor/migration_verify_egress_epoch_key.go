// The verify egress key of each scoring window (server
// db_verify_egress_epoch_key_schema.go, provider sweep Q5) belongs to the
// migration catalog.
package monitor

import (
	"fmt"

	"github.com/urnetwork/server/v2026"
)

// Follow the migration's position after merges instead of pinning a number.
// The table is UNLOGGED on purpose, so no WAL record or base backup carries a
// key: a durable copy would keep every window's key past its deletion.
var verifyEgressEpochKeyMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.VerifyEgressEpochKeyMigrationVersion(),
		"the verify egress key of each scoring window, unlogged",
		fmt.Sprintf(`EXISTS (SELECT 1 FROM pg_class WHERE oid=to_regclass('public.%s')
		AND relkind='r' AND relpersistence='u')`, "verify_egress_epoch_key"),
		snMainnetMigrationColumns("verify_egress_epoch_key",
			snMainnetMigrationColumn{name: "key_window", kind: "character varying(32)", notNull: true},
			snMainnetMigrationColumn{name: "egress_key", kind: "bytea", notNull: true},
			snMainnetMigrationColumn{name: "start_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "expire_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("verify_egress_epoch_key", "PRIMARY KEY (key_window)"))
})
