package server

// The stored latency split of the reliability blocks
// (model/subnet_latency_split.go, model/subnet_latency_split_drain.go): each
// valid row of a subnet the split applies to carries its share of the subnet's
// block in parts per billion, written once by the drain and never updated, so
// a block's contribution to the running sums stays exactly what it was when it
// entered them. A row without a share, every row before this and every row the
// split does not apply to, keeps 1/k.
//
// One nullable column without a default on the partitioned table: a catalog
// change only, nothing rewritten, under a five-second lock bound. The running
// release never reads it. Apply before deploying the taskworker that writes it.
const clientReliabilityLatencyShareSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE client_reliability ADD COLUMN IF NOT EXISTS latency_share_ppb bigint NULL;
`

// The position of the migration, for its tests and the monitor's contract.
func ClientReliabilityLatencyShareSchemaMigrationVersion() int {
	return sqlMigrationVersion(clientReliabilityLatencyShareSchemaSql)
}
