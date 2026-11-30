package server

// The schema of the residential exit lock (HOSTED-PROXY-RESIDENTIAL-LOCK.md,
// model/proxy_exit_class_model.go). Both statements are additive: columns
// with constant defaults, a catalog change that rewrites no row, so they apply
// before or after the deploy, and the running release never reads them.
//
// While ADD COLUMN waits for its ACCESS EXCLUSIVE lock, new readers of the
// table queue behind it, so the lock timeout bounds that wait: a busy table
// makes the migration give up, and a rerun applies it.

// The class the egress ingest gave the address its key was taken from:
// residential, risk, excluded, unknown, ambiguous, or empty for unclassified.
// The epoch is the build epoch of the ARIN database that classified it, and
// the observed time is the key's (both are written in one statement). The
// address itself is still never stored.
const proxyResidentialLockEgressClassColumnsSql = `
    SET LOCAL lock_timeout = '2s';
    ALTER TABLE provider_egress_location
        ADD COLUMN IF NOT EXISTS egress_class varchar(16) NOT NULL DEFAULT '',
        ADD COLUMN IF NOT EXISTS egress_class_epoch bigint NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS egress_class_observed_at timestamp NULL
`

// The exit class a unique-exit proxy requires: empty for any, or residential.
const proxyResidentialLockUniqueExitClassColumnSql = `
    SET LOCAL lock_timeout = '2s';
    ALTER TABLE proxy_unique_exit
        ADD COLUMN IF NOT EXISTS exit_class varchar(16) NOT NULL DEFAULT ''
`

// The versions of the lock's migrations, each its position in the list, for
// a monitor schema contract.
type ProxyResidentialLockMigrationVersions struct {
	EgressClassColumns    int
	UniqueExitClassColumn int
}

func ProxyResidentialLockMigrationVersion() ProxyResidentialLockMigrationVersions {
	return ProxyResidentialLockMigrationVersions{
		EgressClassColumns:    sqlMigrationVersion(proxyResidentialLockEgressClassColumnsSql),
		UniqueExitClassColumn: sqlMigrationVersion(proxyResidentialLockUniqueExitClassColumnSql),
	}
}
