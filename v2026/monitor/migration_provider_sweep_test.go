// The provider records sweep's three migrations (server
// extender_history_schema.go, provider_egress_exit_day_schema.go and
// sn_fleet_auto_prefix_schema.go, owner 2026-12-12) are catalog contracts; the
// faults below belong only to rolled-back disposable schemas.
package monitor

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The sweep's migrations in the order they are published.
func providerSweepMigrationVersionsForTest(t testing.TB) []int {
	t.Helper()
	versions := []int{
		server.ExtenderHistorySchemaVersion(),
		server.ProviderEgressExitDayDropMigrationVersion(),
		server.SnFleetAutoPrefixMigrationVersion(),
	}
	for i, version := range versions {
		if version < 1 || server.MigrationCount() < version || (0 < i && version <= versions[i-1]) {
			t.Fatalf("the provider sweep's migrations are not in the list in order: %v", versions)
		}
	}
	return versions
}

// Each published DDL yields false before its migration and true from it,
// through the production catalog query: the extender directory's radius, the
// exit day record dropped (whose table exists until then), and the Top 200
// member's nullable prefix (whose earlier contract pins it NOT NULL until then).
func TestMigrationsProviderSweepPublishedSchemas(t *testing.T) {
	versions := providerSweepMigrationVersionsForTest(t)
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, version := range versions {
			artifact := migrationCurrentSuffixTestContract(t, version).artifact
			for _, head := range []int{version - 1, version} {
				server.ApplyDbMigrationsUpTo(ctx, head)
				row, drift := migrationPingDatabaseCheck(t, ctx)
				if drift != "" || len(row) <= artifact.rowColumn || migrationBool(row[artifact.rowColumn]) != (head == version) {
					t.Fatalf("the artifact of migration %d at head %d did not follow its published schema (drift %q)", version, head, drift)
				}
			}
		}
	})
}

// Each migration's fact has an operative failure discriminator: the radius
// column gone or of another type, the dropped record recreated, and the
// member's prefix required again each page the owning migration's drift.
func TestMigrationsProviderSweepSchemaFaultsReachPublicSignal(t *testing.T) {
	versions := providerSweepMigrationVersionsForTest(t)
	faults := []struct {
		name    string
		version int
		sql     string
	}{
		{name: "missing extender radius", version: versions[0], sql: `ALTER TABLE network_extender DROP COLUMN accuracy_km`},
		{name: "integer extender radius", version: versions[0], sql: `ALTER TABLE network_extender ALTER COLUMN accuracy_km TYPE integer`},
		{name: "recreated exit day record", version: versions[1], sql: `CREATE TABLE provider_egress_exit_day (day date NOT NULL, client_id uuid NOT NULL, PRIMARY KEY (day, client_id))`},
		{name: "required member prefix", version: versions[2], sql: `UPDATE sn_fleet_auto_member SET prefix_hash = decode(repeat('00', 32), 'hex') WHERE prefix_hash IS NULL; ALTER TABLE sn_fleet_auto_member ALTER COLUMN prefix_hash SET NOT NULL`},
	}
	observed := []snMainnetMigrationAlertObservation{}
	snMainnetMigrationTestEnv().Run(t, func(t testing.TB) {
		if _, drift := migrationPingDatabaseCheck(t, t.Context()); drift != "" {
			t.Fatal("the healthy provider sweep schema reports drift before faults")
		}
		for _, fault := range faults {
			artifact := migrationCurrentSuffixTestContract(t, fault.version).artifact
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
			t.Fatal("rolled-back provider sweep faults changed the healthy schema")
		}
	})
	if len(observed) != len(faults) {
		t.Fatal("not every provider sweep schema fault reached the public signal")
	}
	for index, observation := range observed {
		alert := requireAlertClass(t, observation.alerts, "migration-schema-drift")
		if alert.Severity != SeverityPage || alert.unobservable || !strings.Contains(alert.Observed, observation.want) {
			t.Fatalf("%s lost its owning drift verdict: %+v", faults[index].name, alert)
		}
	}
}
