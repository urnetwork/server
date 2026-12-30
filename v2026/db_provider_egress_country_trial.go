// The evidence of a country site's trial (model/provider_egress_country_trial.go).
//
// A country site that is not scored yet is loaded beside a turn's general load,
// never in its place, and its outcome is compared with that load's: the same
// provider, tunnel and minute. provider_egress_country_trial_tally keeps those
// pairs, one row per day, site and provider, in the columns of
// provider_egress_country_site_tally. That table's rows pair a drawn site with
// the provider's general outcomes of eight hours, so the two are kept apart: a
// trial is never judged on a mix of the comparisons, and the drawn sites, which
// are the scored ones, are still judged on that table.
//
// trial_version of provider_egress_country_site holds the comparison the site's
// trial began under. A row of an older one, as every row before this migration
// is, starts its trial again at the next refresh, so each trial has its whole
// week under one comparison.
//
// A provider in a country with a list has a row a day for most of the list's
// sites, all of them read for a week and useless after it, so the tally is
// partitioned by day and expires by partition drops: the registry creates and
// drops the days (model/provider_egress_country_trial_partition.go). The
// migration makes the days until the taskworker that knows the family runs, and a
// week more. The key leads with the site, since a site is judged by itself: its
// rows of one day are one range of that day's index.
//
// A new table, and a column with a constant default on a table of a few hundred
// rows, under a five-second lock bound. Nothing is rewritten. Old binaries name
// their columns, so they neither read nor write these. Apply before deploying
// the api, alt and taskworker that serve and store country checks.
package server

const ProviderEgressCountryTrialSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS provider_egress_country_trial_tally (
		tally_day date NOT NULL,
		name varchar(128) NOT NULL,
		country_code varchar(2) NOT NULL,
		client_id uuid NOT NULL,
		network_id uuid NOT NULL,
		load_count integer NOT NULL DEFAULT 0,
		ok_count integer NOT NULL DEFAULT 0,
		paired_load_count integer NOT NULL DEFAULT 0,
		paired_ok_count integer NOT NULL DEFAULT 0,
		expected_ok_sum double precision NOT NULL DEFAULT 0,
		tls_failure_count integer NOT NULL DEFAULT 0,
		update_time timestamp NOT NULL,
		PRIMARY KEY (name, country_code, client_id, tally_day)
	) PARTITION BY RANGE (tally_day);
	DO $provider_egress_country_trial_tally_days$
	DECLARE
		partition_day date;
	BEGIN
		FOR partition_day IN
			SELECT (date_trunc('day', now() AT TIME ZONE 'utc') + day_offset * interval '1 day')::date
			FROM generate_series(-1, 8) AS day_offset
		LOOP
			EXECUTE format(
				'CREATE TABLE IF NOT EXISTS %I PARTITION OF provider_egress_country_trial_tally FOR VALUES FROM (%L) TO (%L) WITH (fillfactor = 70)',
				'provider_egress_country_trial_tally_p' || to_char(partition_day, 'YYYYMMDD'),
				partition_day, partition_day + 1
			);
		END LOOP;
	END
	$provider_egress_country_trial_tally_days$;
	ALTER TABLE provider_egress_country_site
		ADD COLUMN IF NOT EXISTS trial_version smallint NOT NULL DEFAULT 0;
`

var providerEgressCountryTrialMigration = newSqlMigration(ProviderEgressCountryTrialSql)

// The migration's version: its position in the list, from 1.
func ProviderEgressCountryTrialMigrationVersion() int {
	for i, migration := range migrations {
		if migration == providerEgressCountryTrialMigration {
			return i + 1
		}
	}
	return 0
}
