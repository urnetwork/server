// The payout holds' record of their networks' extenders (server
// st_payout_hold_extender_schema.go, owner decision 56, 2026-12-12) is a
// catalog contract; the faults below belong only to rolled-back disposable
// schemas.
package monitor

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The published DDL yields false before its migration and true from it,
// through the production catalog query, and a missing record, a missing key
// or a nullable hold time each page the migration's drift.
func TestMigrationsStPayoutHoldExtenderSchema(t *testing.T) {
	version := server.StPayoutHoldExtenderSchemaMigrationVersion()
	if version < 1 || server.MigrationCount() < version {
		t.Fatalf("the payout holds' extender record is not in the migration list: %d", version)
	}
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		artifact := migrationCurrentSuffixTestContract(t, version).artifact
		for _, head := range []int{version - 1, version} {
			server.ApplyDbMigrationsUpTo(ctx, head)
			row, drift := migrationPingDatabaseCheck(t, ctx)
			if drift != "" || len(row) <= artifact.rowColumn || migrationBool(row[artifact.rowColumn]) != (head == version) {
				t.Fatalf("the artifact of migration %d at head %d did not follow its published schema (drift %q)", version, head, drift)
			}
		}
	})

	faults := []struct {
		name string
		sql  string
	}{
		{name: "missing record", sql: `DROP TABLE st_payout_hold_extender`},
		{name: "missing key", sql: `ALTER TABLE st_payout_hold_extender DROP CONSTRAINT st_payout_hold_extender_pkey`},
		{name: "nullable hold time", sql: `ALTER TABLE st_payout_hold_extender ALTER COLUMN hold_time DROP NOT NULL`},
	}
	observed := []snMainnetMigrationAlertObservation{}
	snMainnetMigrationTestEnv().Run(t, func(t testing.TB) {
		if _, drift := migrationPingDatabaseCheck(t, t.Context()); drift != "" {
			t.Fatal("the healthy schema reports drift before faults")
		}
		artifact := migrationCurrentSuffixTestContract(t, version).artifact
		for _, fault := range faults {
			snMainnetMigrationFaultTx(t, func(ctx context.Context, tx server.PgTx) {
				if _, err := tx.Exec(ctx, fault.sql); err != nil {
					t.Fatalf("apply %s: %v", fault.name, err)
				}
				alerts, err := NewMigrationsSignal().Run(ctx, syntheticSettings(&snMainnetMigrationTxSource{tx: tx}))
				if err != nil {
					t.Fatalf("observe %s: %v", fault.name, err)
				}
				observed = append(observed, snMainnetMigrationAlertObservation{alerts: alerts, want: artifact.name})
			})
		}
		if _, drift := migrationPingDatabaseCheck(t, t.Context()); drift != "" {
			t.Fatal("rolled-back faults changed the healthy schema")
		}
	})
	if len(observed) != len(faults) {
		t.Fatal("not every schema fault reached the public signal")
	}
	for index, observation := range observed {
		alert := requireAlertClass(t, observation.alerts, "migration-schema-drift")
		if alert.Severity != SeverityPage || alert.unobservable || !strings.Contains(alert.Observed, observation.want) {
			t.Fatalf("%s lost its owning drift verdict: %+v", faults[index].name, alert)
		}
	}
}
