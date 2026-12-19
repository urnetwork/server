// The early access tables through the public migration signal: a code head
// ahead of the database is migration lag, never schema drift, and from the
// tables' version every published shape fault is drift they own.
package monitor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// A database one version behind the code reads the tables as absent and only
// warns that it is behind. Once the database reaches the tables' version,
// absent tables page.
func TestMigrationsEarlyAccessPendingWarnsWithoutPaging(t *testing.T) {
	version := server.EarlyAccessMigrationVersion()
	artifact := migrationCurrentSuffixTestContract(t, version).artifact
	if artifact.rowColumn != version-589 || artifact.removedVersion != 0 {
		t.Fatalf("early access contract is %+v", artifact)
	}
	owner := fmt.Sprintf("%s@v%d", artifact.name, version)
	for _, test := range []struct {
		name           string
		head           int
		present, drift bool
	}{
		{name: "pending tables", head: version - 1},
		{name: "missing published tables", head: version, drift: true},
		{name: "published tables", head: version, present: true},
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

// The real schema before and at the tables' version, then rolled-back shape
// faults of each table, each drift owned by the tables' contract.
func TestMigrationsEarlyAccessPublishedSchemaAndFaults(t *testing.T) {
	version := server.EarlyAccessMigrationVersion()
	artifact := migrationCurrentSuffixTestContract(t, version).artifact
	owner := fmt.Sprintf("%s@v%d", artifact.name, version)
	faults := []struct{ name, sql string }{
		{name: "waitlist absent", sql: `DROP TABLE network_early_access`},
		{name: "waitlist state rule absent", sql: `ALTER TABLE network_early_access DROP CONSTRAINT network_early_access_state_check`},
		{name: "waitlist order index absent", sql: `DROP INDEX network_early_access_program_state_request`},
		{name: "waitlist order index without the network tie", sql: `DROP INDEX network_early_access_program_state_request; CREATE INDEX network_early_access_program_state_request ON network_early_access (program, state, request_time)`},
		{name: "waitlist program widened", sql: `ALTER TABLE network_early_access ALTER COLUMN program TYPE varchar(64)`},
		{name: "waitlist request time required", sql: `ALTER TABLE network_early_access ALTER COLUMN request_time SET NOT NULL`},
		{name: "waitlist with an address column", sql: `ALTER TABLE network_early_access DROP COLUMN admit_run_date, ADD COLUMN admit_run_date inet`},
		{name: "runs absent", sql: `DROP TABLE early_access_run`},
		{name: "run mode rule absent", sql: `ALTER TABLE early_access_run DROP CONSTRAINT early_access_run_mode_check`},
		{name: "run count rule absent", sql: `ALTER TABLE early_access_run DROP CONSTRAINT early_access_run_count_check`},
		{name: "run count without its default", sql: `ALTER TABLE early_access_run ALTER COLUMN admitted_fifo_count DROP DEFAULT`},
		{name: "manual count without its default", sql: `ALTER TABLE early_access_run ALTER COLUMN admitted_manual_count DROP DEFAULT`},
		{name: "run digest widened", sql: `ALTER TABLE early_access_run ALTER COLUMN config_digest TYPE varchar(128)`},
		{name: "run finish required", sql: `ALTER TABLE early_access_run ALTER COLUMN finish_time SET NOT NULL`},
		{name: "pause absent", sql: `DROP TABLE early_access_state`},
		{name: "pause reason rule absent", sql: `ALTER TABLE early_access_state DROP CONSTRAINT early_access_state_reason_check`},
		{name: "pause switch nullable", sql: `ALTER TABLE early_access_state ALTER COLUMN paused DROP NOT NULL`},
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
			t.Fatalf("rolled-back early access faults left drift: %s", drift)
		}
	})
	pending, published := prefixes[version-1], prefixes[version]
	if pending.row == nil || published.row == nil {
		t.Fatal("a published prefix was not observed")
	}
	if pending.row[artifact.rowColumn] != "f" || published.row[artifact.rowColumn] != "t" {
		t.Fatalf("the tables read %q one version behind and %q at their version", pending.row[artifact.rowColumn], published.row[artifact.rowColumn])
	}
	verifyCohortCensusRequireAlerts(t, "pending tables", version-1, pending.alerts, false, owner)
	verifyCohortCensusRequireAlerts(t, "published tables", version, published.alerts, false, owner)
	if len(observations) != len(faults) {
		t.Fatalf("observed %d early access faults, want %d", len(observations), len(faults))
	}
	for index, alerts := range observations {
		if alert := requireAlertClass(t, alerts, "migration-schema-drift"); alert.Severity != SeverityPage || !strings.Contains(alert.Markdown(), owner) {
			t.Fatalf("%s lost its owning migration: %s", faults[index].name, alert.Markdown())
		}
	}
}
