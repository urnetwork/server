package server

// The record of a provider judged by a probed exit that differs from every
// network it connects from: one row per client and UTC day of the probes'
// observations, counting the differing judgements of that day and those among
// them with no connection in the exit's address family. It holds no address.
//
// Unused since 2026-11-21. The owner decided a proxied or bridged address
// counts the same as an owned one, so judging a provider by its probed exit
// and the SN25 exit rule that read this record were reverted, and nothing read
// or wrote it since. Migrations are append-only and Main applied this one, so
// it stays; the table and the rows written before the revert are dropped by
// the migration below (owner 2026-12-12, probed egresses: "the unused
// provider_egress_exit_day table dropped").
const providerEgressExitDaySchemaSql = `
	CREATE TABLE IF NOT EXISTS provider_egress_exit_day (
		day date NOT NULL,
		client_id uuid NOT NULL,
		network_id uuid NOT NULL,
		differs_count integer NOT NULL,
		cross_family_count integer NOT NULL,
		first_observed_at timestamp NOT NULL,
		last_observed_at timestamp NOT NULL,
		PRIMARY KEY (day, client_id)
	)
`

// The position of the migration that creates the record, for the monitor's
// contract.
func ProviderEgressExitDayMigrationVersion() int {
	return sqlMigrationVersion(providerEgressExitDaySchemaSql)
}

// Drops the record. No release since 2026-11-21 reads or writes it, so the
// running release is unaffected; the drop waits at most two seconds for the
// table's lock, and a rerun after a lock timeout drops it then.
const providerEgressExitDayDropSql = `
	SET LOCAL lock_timeout = '2s';
	DROP TABLE IF EXISTS provider_egress_exit_day;
`

// The position of the migration that drops the record, for the monitor's
// contract.
func ProviderEgressExitDayDropMigrationVersion() int {
	return sqlMigrationVersion(providerEgressExitDayDropSql)
}
