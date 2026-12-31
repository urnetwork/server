package server

// The providers whose pings place them in another country than the one they are listed
// in (model/provider_country_verdict.go): one small table, a row per provider, replaced
// by every derivation. A row names both countries, the measured one empty where the
// pings only rule the listed one out. A row with a measured country is the provider's
// real country (model/provider_real_country.go). One without drops the provider, and only
// while the score export has set in_force. Both end by themselves at the expire time.
//
// Nothing existing is locked or rewritten, and the running release does not read the
// table. Apply before deploying the taskworker, the api, connect and the proxies, which
// read it with their other evidence of a provider.
const providerCountryVerdictSchemaSql = `
		CREATE TABLE provider_country_verdict (
			client_id uuid NOT NULL,
			listed_country_code varchar(2) NOT NULL,
			measured_country_code varchar(2) NOT NULL,
			act_time timestamp NOT NULL,
			last_time timestamp NOT NULL,
			expire_time timestamp NOT NULL,
			in_force boolean NOT NULL,

			PRIMARY KEY (client_id)
		)
	`

// The position of the migration, for its tests and the monitor's contract.
func ProviderCountryVerdictSchemaMigrationVersion() int {
	return sqlMigrationVersion(providerCountryVerdictSchemaSql)
}
