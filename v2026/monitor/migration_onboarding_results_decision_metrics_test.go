// The onboarding results' decision metrics through the public migration
// signal: a code head ahead of the database is migration lag, never schema
// drift, and from the columns' version every published shape fault is drift
// they own. Verified by the monitor developer (these tests do not run on the
// campaign branch's machine).
package monitor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A database one version behind the code reads the columns as absent and only
// warns that it is behind. Once the database reaches the columns' version,
// absent columns page. The alert check is the census's, which judges any
// artifact at a head.
func TestMigrationsOnboardingResultsDecisionMetricsPendingWarnsWithoutPaging(t *testing.T) {
	version := server.OnboardingResultsDecisionMetricsMigrationVersion()
	artifact := migrationCurrentSuffixTestContract(t, version).artifact
	if artifact.rowColumn != version-589 || artifact.removedVersion != 0 {
		t.Fatalf("onboarding decision metrics contract is %+v", artifact)
	}
	owner := fmt.Sprintf("%s@v%d", artifact.name, version)
	for _, test := range []struct {
		name           string
		head           int
		present, drift bool
	}{
		{name: "pending columns", head: version - 1},
		{name: "missing published columns", head: version, drift: true},
		{name: "published columns", head: version, present: true},
	} {
		row := syntheticMigrationArtifactRow(test.head)
		row[artifact.rowColumn] = "f"
		if test.present {
			row[artifact.rowColumn] = "t"
		}
		source := &syntheticSource{postgresFn: func(query string) ([]Row, error) {
			if strings.Contains(query, "FROM migration_catalog") {
				return syntheticMigrationCatalogRows(test.head), nil
			}
			return []Row{row}, nil
		}}
		alerts, err := NewMigrationsSignal().Run(context.Background(), syntheticSettings(source))
		if err != nil {
			t.Fatal(err)
		}
		verifyCohortCensusRequireAlerts(t, test.name, test.head, alerts, test.drift, owner)
	}
}

// The real schema before and at the columns' version, then rolled-back shape
// faults of each published column, each drift owned by the columns' contract.
func TestMigrationsOnboardingResultsDecisionMetricsPublishedSchemaAndFaults(t *testing.T) {
	version := server.OnboardingResultsDecisionMetricsMigrationVersion()
	artifact := migrationCurrentSuffixTestContract(t, version).artifact
	owner := fmt.Sprintf("%s@v%d", artifact.name, version)
	faults := []struct{ name, sql string }{
		{"pro start after day one count absent", `ALTER TABLE onboarding_results_daily DROP COLUMN pro_start_d1_14d`},
		{"pro start after day one count nullable", `ALTER TABLE onboarding_results_daily ALTER COLUMN pro_start_d1_14d DROP NOT NULL`},
		{"pro start after day one count without its default", `ALTER TABLE onboarding_results_daily ALTER COLUMN pro_start_d1_14d DROP DEFAULT`},
		{"invented pro start after day one count default", `ALTER TABLE onboarding_results_daily ALTER COLUMN pro_start_d1_14d SET DEFAULT 1`},
		{"pro start after day one count widened", `ALTER TABLE onboarding_results_daily ALTER COLUMN pro_start_d1_14d TYPE bigint`},
		{"connect in days 7 to 21 count absent", `ALTER TABLE onboarding_results_daily DROP COLUMN connect_d7_21d`},
		{"connect in days 7 to 21 count nullable", `ALTER TABLE onboarding_results_daily ALTER COLUMN connect_d7_21d DROP NOT NULL`},
		{"connect in days 7 to 21 count without its default", `ALTER TABLE onboarding_results_daily ALTER COLUMN connect_d7_21d DROP DEFAULT`},
		{"invented connect in days 7 to 21 count default", `ALTER TABLE onboarding_results_daily ALTER COLUMN connect_d7_21d SET DEFAULT 1`},
		{"connect in days 7 to 21 count widened", `ALTER TABLE onboarding_results_daily ALTER COLUMN connect_d7_21d TYPE bigint`},
	}
	type prefix struct {
		row    Row
		alerts []Alert
	}
	prefixes := map[int]prefix{}
	var observations [][]Alert
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		for _, head := range []int{version - 1, version} {
			server.ApplyDbMigrationsUpTo(t.Context(), head)
			source := &migrationPingDatabaseSource{}
			alerts, err := NewMigrationsSignal().Run(t.Context(), syntheticSettings(source))
			if err != nil {
				t.Fatal(err)
			}
			prefixes[head] = prefix{row: source.artifactRow, alerts: alerts}
		}
		for _, fault := range faults {
			snMainnetMigrationFaultTx(t, func(ctx context.Context, tx server.PgTx) {
				if _, err := tx.Exec(ctx, fault.sql); err != nil {
					t.Fatalf("apply %s: %v", fault.name, err)
				}
				alerts, err := NewMigrationsSignal().Run(ctx, syntheticSettings(&snMainnetMigrationTxSource{tx: tx}))
				if err != nil {
					t.Fatalf("inspect %s: %v", fault.name, err)
				}
				observations = append(observations, alerts)
			})
		}
		if _, drift := migrationPingDatabaseCheck(t, t.Context()); drift != "" {
			t.Fatalf("rolled-back onboarding decision metrics faults left drift: %s", drift)
		}
	})
	pending, published := prefixes[version-1], prefixes[version]
	if pending.row == nil || published.row == nil {
		t.Fatal("a published prefix was not observed")
	}
	if pending.row[artifact.rowColumn] != "f" || published.row[artifact.rowColumn] != "t" {
		t.Fatalf("the columns read %q one version behind and %q at their version", pending.row[artifact.rowColumn], published.row[artifact.rowColumn])
	}
	verifyCohortCensusRequireAlerts(t, "pending columns", version-1, pending.alerts, false, owner)
	verifyCohortCensusRequireAlerts(t, "published columns", version, published.alerts, false, owner)
	if len(observations) != len(faults) {
		t.Fatalf("observed %d onboarding decision metrics faults, want %d", len(observations), len(faults))
	}
	for index, alerts := range observations {
		if alert := requireAlertClass(t, alerts, "migration-schema-drift"); alert.Severity != SeverityPage || !strings.Contains(alert.Markdown(), owner) {
			t.Fatalf("%s lost its owning migration: %s", faults[index].name, alert.Markdown())
		}
	}
}
