// The verification originals' retention is three catalog contracts; the
// faults below belong only to rolled-back disposable schemas.
package monitor

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// Each contract is false before its migration and true from it, through the
// production catalog query, and v770 and v773 are not required from the
// guards' migration, which keeps their custody.
func TestMigrationsVerifyRetentionPublishedSchema(t *testing.T) {
	versions := []int{
		server.VerifyOriginalRequestTrailIndexMigrationVersion(),
		server.VerifyTrailCreateTimeIndexMigrationVersion(),
		server.VerifyRetentionMigrationVersion(),
	}
	if !slices.IsSorted(versions) || versions[0] < 1 || server.MigrationCount() < versions[2] {
		t.Fatalf("the verify retention migrations are not in the list in order: %v", versions)
	}
	for _, version := range []int{770, 773} {
		if removed := snMainnetMigrationTestContract(t, version).artifact.removedVersion; removed != versions[2] {
			t.Fatalf("v%d is superseded at %d, want the guards' migration %d", version, removed, versions[2])
		}
	}
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, version := range versions {
			artifact := migrationCurrentSuffixTestContract(t, version).artifact
			for _, head := range []int{version - 1, version} {
				server.ApplyDbMigrationsUpTo(ctx, head)
				row, drift := migrationPingDatabaseCheck(t, ctx)
				if drift != "" || len(row) <= artifact.rowColumn || migrationBool(row[artifact.rowColumn]) != (head == version) {
					t.Fatalf("the %q artifact at head %d did not follow its published schema (drift %q)", artifact.name, head, drift)
				}
			}
		}
	})
}

// Each guard, trigger and index has an operative failure discriminator, and
// so does the custody the guards' contract keeps of v770 and v773.
func TestMigrationsVerifyRetentionSchemaFaultsReachPublicSignal(t *testing.T) {
	guards := server.VerifyRetentionMigrationVersion()
	faults := []struct {
		name    string
		version int
		sql     string
	}{
		{name: "guard admits every delete", version: guards, sql: `CREATE OR REPLACE FUNCTION verify_retention_guard() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN OLD; END'`},
		{name: "trail guard dropped", version: guards, sql: `DROP TRIGGER verify_trail_retention_guard ON verify_trail`},
		{name: "request guard fires after the write", version: guards, sql: `DROP TRIGGER verify_original_request_retention_guard ON verify_original_request; CREATE TRIGGER verify_original_request_retention_guard AFTER UPDATE OR DELETE ON verify_original_request FOR EACH ROW EXECUTE FUNCTION verify_retention_guard()`},
		{name: "transition truncate guard dropped", version: guards, sql: `DROP TRIGGER verify_original_transition_no_truncate ON verify_original_transition`},
		{name: "append-only guard restored", version: guards, sql: `CREATE TRIGGER verify_trail_original_append_only BEFORE UPDATE OR DELETE ON verify_trail FOR EACH ROW EXECUTE FUNCTION verify_original_append_only_guard()`},
		{name: "kept v770 signature bound dropped", version: guards, sql: snMainnetMigrationDropConstraint("verify_original_transition", "c", "CHECK ((octet_length(original_signature) = 64))")},
		{name: "kept v773 lookup index dropped", version: guards, sql: `DROP INDEX verify_original_request_lookup_identity`},
		{name: "request index by transition dropped", version: server.VerifyOriginalRequestTrailIndexMigrationVersion(), sql: `DROP INDEX verify_original_request_trail`},
		{name: "trail index by time reordered", version: server.VerifyTrailCreateTimeIndexMigrationVersion(), sql: `DROP INDEX verify_trail_create_time; CREATE INDEX verify_trail_create_time ON verify_trail (trail_id, create_time)`},
	}
	observed := []snMainnetMigrationAlertObservation{}
	snMainnetMigrationTestEnv().Run(t, func(t testing.TB) {
		if _, drift := migrationPingDatabaseCheck(t, t.Context()); drift != "" {
			t.Fatal("healthy verify retention schema reports drift before faults")
		}
		for _, fault := range faults {
			snMainnetMigrationFaultTx(t, func(ctx context.Context, tx server.PgTx) {
				contract := migrationCurrentSuffixTestContract(t, fault.version)
				snMainnetMigrationAdmitted(t, ctx, tx, contract.query, true)
				if _, err := tx.Exec(ctx, fault.sql); err != nil {
					t.Fatalf("apply %s: %v", fault.name, err)
				}
				snMainnetMigrationAdmitted(t, ctx, tx, contract.query, false)
				alerts, err := NewMigrationsSignal().Run(ctx, syntheticSettings(&snMainnetMigrationTxSource{tx: tx}))
				if err != nil {
					t.Fatalf("observe %s: %v", fault.name, err)
				}
				observed = append(observed, snMainnetMigrationAlertObservation{alerts: alerts, want: contract.artifact.name})
			})
		}
		if _, drift := migrationPingDatabaseCheck(t, t.Context()); drift != "" {
			t.Fatal("rolled-back verify retention faults changed the healthy schema")
		}
	})
	if len(observed) != len(faults) {
		t.Fatal("not every verify retention schema fault reached the public signal")
	}
	for index, observation := range observed {
		alert := requireAlertClass(t, observation.alerts, "migration-schema-drift")
		if alert.Severity != SeverityPage || alert.unobservable || !strings.Contains(alert.Observed, observation.want) {
			t.Fatalf("%s lost its owning drift verdict: %+v", faults[index].name, alert)
		}
	}
}
