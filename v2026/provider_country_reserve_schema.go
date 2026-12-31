package server

// The providers the score export holds in reserve for the countries with too few
// providers (model/provider_country_reserve.go): one small table, a row per provider,
// replaced by every export. A row says that the provider's website checks go on although
// its connection is not judged steady yet, and with serving, that it is offered too. It
// ends by itself at its expire time.
//
// Nothing existing is locked or rewritten, and the running release does not read the
// table. Apply before deploying the taskworker, the api and connect, which read it with
// the reliability rule.
const providerCountryReserveSchemaSql = `
		CREATE TABLE provider_country_reserve (
			client_id uuid NOT NULL,
			serving boolean NOT NULL,
			expire_time timestamp NOT NULL,

			PRIMARY KEY (client_id)
		)
	`

// The position of the migration, for its tests and the monitor's contract.
func ProviderCountryReserveSchemaMigrationVersion() int {
	return sqlMigrationVersion(providerCountryReserveSchemaSql)
}
