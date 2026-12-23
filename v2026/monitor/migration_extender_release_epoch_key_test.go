// The gated release's epoch keys (server extender_release_epoch_key_schema.go,
// owner 2026-12-12) are a catalog contract; the faults below belong only to
// rolled-back disposable schemas.
package monitor

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The published DDL yields false before its migration and true from it,
// through the production catalog query, and a missing table, a logged one, a
// missing key, a nullable expire time or a missing expiry lookup each page
// the migration's drift. A logged table would put every epoch's key in the
// WAL and the base backups, past its deletion.
func TestMigrationsExtenderReleaseEpochKeySchema(t *testing.T) {
	version := server.ExtenderReleaseEpochKeySchemaMigrationVersion()
	if version < 1 || server.MigrationCount() < version {
		t.Fatalf("the gated release's epoch keys are not in the migration list: %d", version)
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
		{name: "missing keys", sql: `DROP TABLE extender_release_epoch_key`},
		{name: "logged keys", sql: `ALTER TABLE extender_release_epoch_key SET LOGGED`},
		{name: "missing epoch identity", sql: `ALTER TABLE extender_release_epoch_key DROP CONSTRAINT extender_release_epoch_key_pkey`},
		{name: "nullable expire time", sql: `ALTER TABLE extender_release_epoch_key ALTER COLUMN expire_time DROP NOT NULL`},
		{name: "missing expiry lookup", sql: `DROP INDEX extender_release_epoch_key_expire_time`},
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
