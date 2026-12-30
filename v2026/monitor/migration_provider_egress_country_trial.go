// The country sites' trial evidence and the comparison each trial began under
// (server db_provider_egress_country_trial.go) belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// The tally is a durable parent partitioned by its day. Which days exist is the
// partition registry's probes' to watch, not the catalog's.
const providerEgressCountryTrialTallyArtifactQuery = `COALESCE((SELECT relkind='p' AND relpersistence='p'
	AND pg_get_partkeydef(oid)='RANGE (tally_day)'
	FROM pg_class WHERE oid=to_regclass('public.provider_egress_country_trial_tally')), false)`

// Follow the migration's position after merges instead of pinning a number.
var providerEgressCountryTrialMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProviderEgressCountryTrialMigrationVersion(),
		"country site trial evidence, paired with each turn's own general load",
		providerEgressCountryTrialTallyArtifactQuery,
		snMainnetMigrationColumns("provider_egress_country_trial_tally",
			snMainnetMigrationColumn{name: "tally_day", kind: "date", notNull: true},
			snMainnetMigrationColumn{name: "name", kind: "character varying(128)", notNull: true},
			snMainnetMigrationColumn{name: "country_code", kind: "character varying(2)", notNull: true},
			snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "paired_load_count", kind: "integer", notNull: true, defaultExpression: "0"},
			snMainnetMigrationColumn{name: "paired_ok_count", kind: "integer", notNull: true, defaultExpression: "0"},
			snMainnetMigrationColumn{name: "expected_ok_sum", kind: "double precision", notNull: true, defaultExpression: "0"}),
		snMainnetMigrationConstraints("provider_egress_country_trial_tally", "PRIMARY KEY (name, country_code, client_id, tally_day)"),
		snMainnetMigrationColumns("provider_egress_country_site",
			snMainnetMigrationColumn{name: "trial_version", kind: "smallint", notNull: true, defaultExpression: "0"}))
})
