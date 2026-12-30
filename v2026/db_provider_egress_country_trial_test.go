package server

import (
	"strings"
	"testing"
)

// The trial's tally is a new table with the columns the evidence read shares with
// the drawn sites' tally, a partition a day, and the comparison is a column no
// older row holds: both under a lock bound, each at most once, and nothing is
// rewritten or deleted.
func TestProviderEgressCountryTrialMigrationIsAdditiveAndBounded(t *testing.T) {
	version := ProviderEgressCountryTrialMigrationVersion()
	if version < 1 || len(migrations) < version || migrations[version-1] != providerEgressCountryTrialMigration {
		t.Fatalf("country trial migration version %d is not its position", version)
	}
	if source := ProviderEgressUrlSourceVersion(); version <= source {
		t.Fatalf("country trial migration %d is not after the table it extends, at %d", version, source)
	}
	sql := providerEgressCountryTrialMigration.sql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS provider_egress_country_trial_tally (`,
		`ADD COLUMN IF NOT EXISTS trial_version smallint NOT NULL DEFAULT 0;`,
		`PRIMARY KEY (name, country_code, client_id, tally_day)`,
		`) PARTITION BY RANGE (tally_day);`,
		`CREATE TABLE IF NOT EXISTS %I PARTITION OF provider_egress_country_trial_tally FOR VALUES FROM (%L) TO (%L) WITH (fillfactor = 70)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("country trial migration lacks %q", marker)
		}
	}
	for _, forbidden := range []string{"UPDATE ", "DELETE ", "DROP ", "INSERT "} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("country trial migration holds %q", forbidden)
		}
	}
	columns := func(sql string, table string) string {
		_, rest, _ := strings.Cut(sql, table+" (")
		body, _, _ := strings.Cut(rest, "PRIMARY KEY")
		return strings.Join(strings.Fields(body), " ")
	}
	trial := columns(sql, "provider_egress_country_trial_tally")
	if drawn := columns(providerEgressUrlSourceMigration.sql, "provider_egress_country_site_tally"); trial == "" || trial != drawn {
		t.Errorf("the tallies' columns differ:\n%s\n%s", trial, drawn)
	}
}
