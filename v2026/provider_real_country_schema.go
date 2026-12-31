package server

// The real country of a provider (model/provider_real_country.go): the one its confirmed
// pings place it in, where that is another country than its connection is listed in. Two
// migrations that each lock one table, so none waits for one while it holds another
// (db_arindb_canary.go). Both columns are nullable without a default: nothing is
// rewritten, and no index reads one. A running release reads neither. Apply before
// deploying the api, connect and the taskworker, which read and write them.

// The first: the real country on a live connection's location, NULL for none.
const connectionRealCountrySchemaSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE network_client_location
		ADD COLUMN real_country_location_id uuid NULL;
`

// The second: the country the provider's connection is listed in, on its rollup, where
// the rollup lists the provider in its real country, NULL where it doesn't.
const rollupRealCountrySchemaSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE network_client_location_reliability
		ADD COLUMN connection_country_location_id uuid NULL;
`

// The positions of the migrations, for their tests and the monitor's contracts.
func ConnectionRealCountrySchemaMigrationVersion() int {
	return sqlMigrationVersion(connectionRealCountrySchemaSql)
}

func RollupRealCountrySchemaMigrationVersion() int {
	return sqlMigrationVersion(rollupRealCountrySchemaSql)
}
