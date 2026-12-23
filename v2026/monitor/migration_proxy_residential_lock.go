// The residential exit lock's schema (server db_proxy_residential_lock_schema.go,
// HOSTED-PROXY-RESIDENTIAL-LOCK.md §3.2) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Two additive migrations, each versioned by its position in the migration
// list, so the contracts follow them wherever a merge places them. Both add
// columns only, with constant defaults where they are not null; neither
// publishes an index or a check. The default expressions are the catalog's
// own text on PostgreSQL 18.
var proxyResidentialLockMigrationContracts = migrationCatalogValue(func() []snMainnetMigrationContract {
	return proxyResidentialLockMigrationContractsFor(server.ProxyResidentialLockMigrationVersion())
})

func proxyResidentialLockMigrationContractsFor(v server.ProxyResidentialLockMigrationVersions) []snMainnetMigrationContract {
	return []snMainnetMigrationContract{
		// the class the egress ingest gave the address its key was taken from,
		// the ARIN database epoch that classified it, and when
		migrationCurrentSuffix(v.EgressClassColumns, "the residential lock's egress class on provider egress locations",
			snMainnetMigrationColumns("provider_egress_location",
				snMainnetMigrationColumn{name: "egress_class", kind: "character varying(16)", notNull: true, defaultExpression: "''::character varying"},
				snMainnetMigrationColumn{name: "egress_class_epoch", kind: "bigint", notNull: true, defaultExpression: "0"},
				snMainnetMigrationColumn{name: "egress_class_observed_at", kind: "timestamp without time zone"})),
		// the exit class a unique-exit proxy requires: empty for any
		migrationCurrentSuffix(v.UniqueExitClassColumn, "the exit class a unique-exit proxy requires",
			snMainnetMigrationColumns("proxy_unique_exit",
				snMainnetMigrationColumn{name: "exit_class", kind: "character varying(16)", notNull: true, defaultExpression: "''::character varying"})),
	}
}
