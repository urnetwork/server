// The re-engagement results' decision metrics through the public migration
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
func TestMigrationsReengagementResultsDecisionMetricsPendingWarnsWithoutPaging(t *testing.T) {
	version := server.ReengagementResultsDecisionMetricsMigrationVersion()
	artifact := migrationCurrentSuffixTestContract(t, version).artifact
	if artifact.rowColumn != version-589 || artifact.removedVersion != 0 {
		t.Fatalf("re-engagement decision metrics contract is %+v", artifact)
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
func TestMigrationsReengagementResultsDecisionMetricsPublishedSchemaAndFaults(t *testing.T) {
	version := server.ReengagementResultsDecisionMetricsMigrationVersion()
	artifact := migrationCurrentSuffixTestContract(t, version).artifact
	owner := fmt.Sprintf("%s@v%d", artifact.name, version)
	faults := []struct{ name, sql string }{
		{"reactivation in 14 days count absent", `ALTER TABLE reengagement_results_daily DROP COLUMN reactivation_14d`},
		{"reactivation in 14 days count nullable", `ALTER TABLE reengagement_results_daily ALTER COLUMN reactivation_14d DROP NOT NULL`},
		{"reactivation in 14 days count without its default", `ALTER TABLE reengagement_results_daily ALTER COLUMN reactivation_14d DROP DEFAULT`},
		{"invented reactivation in 14 days count default", `ALTER TABLE reengagement_results_daily ALTER COLUMN reactivation_14d SET DEFAULT 1`},
		{"reactivation in 14 days count widened", `ALTER TABLE reengagement_results_daily ALTER COLUMN reactivation_14d TYPE bigint`},
		{"trial to paid in 35 days count absent", `ALTER TABLE reengagement_results_daily DROP COLUMN trial_to_paid_35d`},
		{"trial to paid in 35 days count nullable", `ALTER TABLE reengagement_results_daily ALTER COLUMN trial_to_paid_35d DROP NOT NULL`},
		{"trial to paid in 35 days count without its default", `ALTER TABLE reengagement_results_daily ALTER COLUMN trial_to_paid_35d DROP DEFAULT`},
		{"invented trial to paid in 35 days count default", `ALTER TABLE reengagement_results_daily ALTER COLUMN trial_to_paid_35d SET DEFAULT 1`},
		{"trial to paid in 35 days count widened", `ALTER TABLE reengagement_results_daily ALTER COLUMN trial_to_paid_35d TYPE bigint`},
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
			t.Fatalf("rolled-back re-engagement decision metrics faults left drift: %s", drift)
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
		t.Fatalf("observed %d re-engagement decision metrics faults, want %d", len(observations), len(faults))
	}
	for index, alerts := range observations {
		if alert := requireAlertClass(t, alerts, "migration-schema-drift"); alert.Severity != SeverityPage || !strings.Contains(alert.Markdown(), owner) {
			t.Fatalf("%s lost its owning migration: %s", faults[index].name, alert.Markdown())
		}
	}
}
