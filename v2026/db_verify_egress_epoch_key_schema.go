package server

// The egress hash key of each scoring window (model/verify_egress_epoch_key_model.go,
// provider sweep Q5): 32 bytes of crypto/rand per window, the settlement
// epoch's ("e<epoch>") or, without an epoch mirror, a UTC hour's ("h<hour>"),
// drawn by the first process that needs it and shared through this table. A
// row is deleted once its expire_time passes, about eight days after an epoch
// starts, and with it every way to tell which address a hash of the window was
// made from.
//
// UNLOGGED, so no WAL record carries a key, a physical base backup copies none
// (pg_basebackup leaves an unlogged table's data out), and a restored copy
// starts with the table empty; the logical dumps leave its rows out too
// (pg_dump --exclude-table-data, xops db-archive). The cost: a crash of the
// primary empties it. The processes that hold a window's key store it again
// within seconds, and a key another process drew for the window meanwhile
// gives way to it (model verifyEgressKeyHolder.check).
//
// The key column keeps no planner statistics (key_column_statistics_schema.go).
const verifyEgressEpochKeyTableSql = `
    CREATE UNLOGGED TABLE IF NOT EXISTS verify_egress_epoch_key (
        key_window  varchar(32) NOT NULL PRIMARY KEY,
        egress_key  bytea NOT NULL,
        start_time  timestamp NOT NULL,
        expire_time timestamp NOT NULL
    )
`

// The version of the table's migration in this binary, found by its body, so
// the monitor's contract follows it to whatever position a merge gives it.
// Zero when the binary lacks it.
func VerifyEgressEpochKeyMigrationVersion() int {
	return sqlMigrationVersion(verifyEgressEpochKeyTableSql)
}
