// The descendant walk's index (model readActiveChildrenByParentInTx): a
// parent's active children, by the parent. The walk runs on every client a
// removal, a revocation's cleanup, a proxy trim or a prober retirement
// deactivates, and it used to find a parent's children by reading the parent's
// device from the parent's mint on. A hosted proxy's device holds every window
// it ever minted, active or retired and kept for the reap, so that read grew
// with the device's history rather than with the children: on 2026-12-18 a
// device of about 200,000 rows still cost each session cleanup transaction
// three reads of its whole range, near the maintenance stage's one-second
// budget. Through this index the walk reads only the parents' active children.
//
// Partial on active children: about a quarter of network_client's rows on
// Main (2026-12-18), the retired children and the top-level clients left out.
// A child enters at its mint and its row version leaves at its deactivation,
// which already writes every other index of the table, so connect's
// has_connected and price_tier writes stay HOT.
//
// Built CONCURRENTLY: reads and writes continue, the build reads the table's
// heap twice and holds the vacuum horizon while it builds, as a partial index
// does. An interrupted build leaves an invalid index, which the rerun drops
// before it builds again. Enrolled in completion recovery, so an index built
// out of band with the same statement is kept, not rebuilt. The release that
// ships with it reads children through it, so binaries require it.
package server

const activeChildNetworkClientIndexRecoverySql = `
	DROP INDEX CONCURRENTLY IF EXISTS network_client_active_child_source_client_id
`

const activeChildNetworkClientIndexSql = `
	CREATE INDEX CONCURRENTLY network_client_active_child_source_client_id
	ON network_client (source_client_id, client_id)
	WHERE active AND source_client_id IS NOT NULL
`

const activeChildNetworkClientIndexAuditSql = `
	DROP INDEX IF EXISTS network_client_active_child_source_client_id;
	CREATE INDEX network_client_active_child_source_client_id
	ON network_client (source_client_id, client_id)
	WHERE active AND source_client_id IS NOT NULL
`

// The index as PostgreSQL renders it, which completion recovery compares.
const activeChildNetworkClientIndexDefinition = "CREATE INDEX network_client_active_child_source_client_id ON public.network_client USING btree (source_client_id, client_id) WHERE (active AND (source_client_id IS NOT NULL))"

const activeChildNetworkClientIndexPredicate = "(active AND (source_client_id IS NOT NULL))"

var activeChildNetworkClientIndexMigration = newRestartableOnlineSqlMigration(
	activeChildNetworkClientIndexRecoverySql,
	activeChildNetworkClientIndexSql,
	activeChildNetworkClientIndexAuditSql,
)

// Enrolls the build in completion recovery under its version, which is its
// position, known only once the list is built.
func init() {
	version := ActiveChildNetworkClientIndexMigrationVersion()
	migrations[version-1].(*OnlineSqlMigration).withIndexCompletion(
		int32(version),
		"network_client",
		"network_client_active_child_source_client_id",
		activeChildNetworkClientIndexDefinition,
		activeChildNetworkClientIndexPredicate,
	)
}

// Versions are positions in the migration list, and branches merge in any
// order, so the monitor looks its contract up by migration content.
func ActiveChildNetworkClientIndexMigrationVersion() int {
	return migrationVersionOf(activeChildNetworkClientIndexSql)
}
