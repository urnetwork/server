// The re-engagement results' outbound measures through the public migration
// signal: a code head ahead of the database is migration lag, never schema
// drift, and from the columns' version every published shape fault is drift
// they own.
package monitor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// A database one version behind the code reads the columns as absent and only
// warns that it is behind. Once the database reaches the columns' version,
// absent columns page. The alert check is the census's, which judges any
// artifact at a head.
func TestMigrationsReengagementResultsOutboundPendingWarnsWithoutPaging(t *testing.T) {
	version := server.ReengagementResultsOutboundMigrationVersion()
	artifact := migrationCurrentSuffixTestContract(t, version).artifact
	if artifact.rowColumn != version-589 || artifact.removedVersion != 0 {
		t.Fatalf("re-engagement outbound measures contract is %+v", artifact)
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
func TestMigrationsReengagementResultsOutboundPublishedSchemaAndFaults(t *testing.T) {
	checkAnswerColumns(t, server.ReengagementResultsOutboundMigrationVersion(), []string{
		"reactivation_90d", "teams_21d", "cli_two_devices_21d", "teammates_invited_21d",
		"answers_machines", "answers_domain", "answers_agents", "answers_files", "answers_security", "answers_other",
		"burner_address_14d", "bot_released", "measured",
	})
}

// The new columns have no effect before their own version.
func TestMigrationsReengagementResultsTeamAnswersPublishedSchemaAndFaults(t *testing.T) {
	checkAnswerColumns(t, server.ReengagementResultsTeamAnswersMigrationVersion(), []string{"answers_bill", "answers_labs"})
}

// Exercise every column at the version immediately before and after publication.
func checkAnswerColumns(t *testing.T, version int, columns []string) {
	t.Helper()
	artifact := migrationCurrentSuffixTestContract(t, version).artifact
	owner := fmt.Sprintf("%s@v%d", artifact.name, version)
	faults := []struct{ name, sql string }{}
	for _, column := range columns {
		alter := `ALTER TABLE reengagement_results_daily `
		faults = append(faults,
			struct{ name, sql string }{column + " absent", alter + `DROP COLUMN ` + column},
			struct{ name, sql string }{column + " nullable", alter + `ALTER COLUMN ` + column + ` DROP NOT NULL`},
			struct{ name, sql string }{column + " without its default", alter + `ALTER COLUMN ` + column + ` DROP DEFAULT`},
			struct{ name, sql string }{column + " with an invented default", alter + `ALTER COLUMN ` + column + ` SET DEFAULT 1`},
			struct{ name, sql string }{column + " widened", alter + `ALTER COLUMN ` + column + ` TYPE bigint`},
		)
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
			t.Fatalf("rolled-back re-engagement outbound measures faults left drift: %s", drift)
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
		t.Fatalf("observed %d re-engagement outbound measures faults, want %d", len(observations), len(faults))
	}
	for index, alerts := range observations {
		if alert := requireAlertClass(t, alerts, "migration-schema-drift"); alert.Severity != SeverityPage || !strings.Contains(alert.Markdown(), owner) {
			t.Fatalf("%s lost its owning migration: %s", faults[index].name, alert.Markdown())
		}
	}
}
