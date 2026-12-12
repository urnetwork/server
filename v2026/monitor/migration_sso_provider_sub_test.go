// The migration of SSO sign-ins keyed by the provider's subject is one catalog
// contract; the faults below belong only to rolled-back disposable schemas.
package monitor

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The published DDL yields false before its migration and true from it,
// through the production catalog query, the partial index predicate included.
func TestMigrationsSsoProviderSubPublishedSchema(t *testing.T) {
	version := server.SsoProviderSubSchemaMigrationVersion()
	if version < 1 || server.MigrationCount() < version {
		t.Fatal("the SSO provider subject migration is not in the list")
	}
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		artifact := migrationCurrentSuffixTestContract(t, version).artifact
		for _, head := range []int{version - 1, version} {
			server.ApplyDbMigrationsUpTo(ctx, head)
			row, drift := migrationPingDatabaseCheck(t, ctx)
			if drift != "" || len(row) <= artifact.rowColumn || migrationBool(row[artifact.rowColumn]) != (head == version) {
				t.Fatalf("the SSO provider subject artifact at head %d did not follow its published schema", head)
			}
		}
	})
}

// The column and the index each have an operative failure discriminator: a
// missing column, a column of another type, a subject lookup that is not
// partial or keyed otherwise, and a missing lookup each page the migration's
// drift.
func TestMigrationsSsoProviderSubSchemaFaultsReachPublicSignal(t *testing.T) {
	version := server.SsoProviderSubSchemaMigrationVersion()
	faults := []struct {
		name string
		sql  string
	}{
		{name: "missing provider subject", sql: `ALTER TABLE network_user_auth_sso DROP COLUMN provider_sub CASCADE`},
		{name: "text provider subject", sql: `ALTER TABLE network_user_auth_sso ALTER COLUMN provider_sub TYPE text`},
		{name: "unfiltered subject lookup", sql: `DROP INDEX network_user_auth_sso_provider_sub; CREATE INDEX network_user_auth_sso_provider_sub ON network_user_auth_sso (auth_type, provider_sub)`},
		{name: "subject lookup without its provider", sql: `DROP INDEX network_user_auth_sso_provider_sub; CREATE INDEX network_user_auth_sso_provider_sub ON network_user_auth_sso (provider_sub) WHERE provider_sub IS NOT NULL`},
		{name: "missing subject lookup", sql: `DROP INDEX network_user_auth_sso_provider_sub`},
	}
	observed := []snMainnetMigrationAlertObservation{}
	snMainnetMigrationTestEnv().Run(t, func(t testing.TB) {
		if _, drift := migrationPingDatabaseCheck(t, t.Context()); drift != "" {
			t.Fatal("healthy SSO provider subject schema reports drift before faults")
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
			t.Fatal("rolled-back SSO provider subject faults changed the healthy schema")
		}
	})
	if len(observed) != len(faults) {
		t.Fatal("not every SSO provider subject schema fault reached the public signal")
	}
	for index, observation := range observed {
		alert := requireAlertClass(t, observation.alerts, "migration-schema-drift")
		if alert.Severity != SeverityPage || alert.unobservable || !strings.Contains(alert.Observed, observation.want) {
			t.Fatalf("%s lost its owning drift verdict: %+v", faults[index].name, alert)
		}
	}
}
