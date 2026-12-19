//go:build sidecar_pending

// The private migration fixture exercises the deployed catalog predicates.
package monitor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// Capture the signal's real catalog row on the transaction that owns a fault.
type computeLedgerMigrationProbe struct {
	snMainnetMigrationTxSource
	row Row
}

func (self *computeLedgerMigrationProbe) PostgreSQL(ctx context.Context, query string) ([]Row, error) {
	rows, err := self.snMainnetMigrationTxSource.PostgreSQL(ctx, query)
	if err == nil && migrationCensusFromContext(ctx) != nil && len(rows) == 1 {
		self.row = rows[0]
	}
	return rows, err
}

// The older pending groups may have gaps. A failed predicate reports drift
// only once the monitor has uninterrupted authority through this version.
func checkComputeLedgerMigrationFault(t testing.TB, ctx context.Context, tx server.PgTx, artifact migrationArtifact) {
	t.Helper()
	probe := &computeLedgerMigrationProbe{}
	probe.tx = tx
	alerts, err := NewMigrationsSignal().Run(ctx, syntheticSettings(probe))
	if err != nil {
		t.Fatal(err)
	}
	version := artifact.requiredVersion
	if len(probe.row) <= artifact.rowColumn || probe.row[0] != fmt.Sprint(version) || probe.row[artifact.rowColumn] != "f" {
		t.Fatalf("the signal missed %s at version %d", artifact.name, version)
	}
	if version > migrationCatalogAuthorityHead(migrationCurrentSuffixContracts()) {
		unknown := requireAlertClass(t, alerts, "cannot-observe")
		if !unknown.unobservable || requireAlertClassCount(alerts, "migration-schema-drift") != 0 {
			t.Fatalf("pending catalog gap reported as drift at version %d", version)
		}
		return
	}
	drift := requireAlertClass(t, alerts, "migration-schema-drift")
	if !strings.Contains(drift.Observed, fmt.Sprintf("%s@v%d", artifact.name, version)) {
		t.Fatal(drift.Markdown())
	}
}

// Verify each step at its registration boundary and introduce a rolled-back
// fault. A missing provider key would allow two choices for the same provider.
func TestComputeOverrunMigrationPredicates(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(tb testing.TB) {
		for _, step := range []struct {
			id    string
			fault string
		}{
			{id: "compute_charge_declared", fault: "ALTER TABLE compute_charge ALTER COLUMN declared_id SET DEFAULT 'unknown'"},
			{id: "compute_overrun_question", fault: "ALTER TABLE compute_overrun_question DROP CONSTRAINT compute_overrun_question_pkey"},
			{id: "compute_op_binding", fault: "ALTER TABLE compute_op ALTER COLUMN binding_budget SET NOT NULL"},
			{id: "compute_charge_binding", fault: "ALTER TABLE compute_charge ALTER COLUMN binding_budget SET DEFAULT 'agent_day'"},
		} {
			version := server.ComputeOverrunMigrationVersion(step.id)
			contract := migrationCurrentSuffixTestContract(tb, version)
			tb.Logf("checking %s at %d", step.id, version)
			server.ApplyDbMigrationsUpTo(tb.Context(), version-1)
			snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
				snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, false)
			})
			server.ApplyDbMigrationsUpTo(tb.Context(), version)
			snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
				snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, true)
				if _, err := tx.Exec(ctx, step.fault); err != nil {
					tb.Fatalf("apply fault to %s: %v", step.id, err)
				}
				snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, false)
				checkComputeLedgerMigrationFault(tb, ctx, tx, contract.artifact)
			})
		}
	})
}
