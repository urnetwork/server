package monitor

import (
	"fmt"

	"github.com/urnetwork/server/v2026"
)

// The per client and day record of probed exits that differ from every
// network their provider connects from (server provider_egress_exit_day_schema.go),
// versioned by its position, until the migration that drops it.
var providerEgressExitDayMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(server.ProviderEgressExitDayMigrationVersion(), "provider exits that differ from the networks they connect from, per client and day",
		migrationFp2Table("provider_egress_exit_day"),
		snMainnetMigrationColumns("provider_egress_exit_day",
			snMainnetMigrationColumn{name: "day", kind: "date", notNull: true},
			snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "differs_count", kind: "integer", notNull: true},
			snMainnetMigrationColumn{name: "cross_family_count", kind: "integer", notNull: true},
			snMainnetMigrationColumn{name: "first_observed_at", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "last_observed_at", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("provider_egress_exit_day", "PRIMARY KEY (day, client_id)"),
	).removedAt(server.ProviderEgressExitDayDropMigrationVersion())
})

// The record stays dropped (owner 2026-12-12): a copy recreated under its name
// would again be a table nothing reads. The table was created inside the
// current suffix, so its absence alone also holds before its creating
// migration; the drop is certified only once the database's migrations reach
// the drop, as migration_audit records them.
var providerEgressExitDayDropMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	dropVersion := server.ProviderEgressExitDayDropMigrationVersion()
	return migrationCurrentSuffix(dropVersion, "provider exit day record dropped",
		fmt.Sprintf(`(%s AND (SELECT coalesce(max(end_version_number), 0) FROM migration_audit WHERE status = 'success') >= %d)`,
			migrationTableRemoved("provider_egress_exit_day"), dropVersion))
})
