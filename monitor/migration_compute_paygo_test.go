// Verify linked billing artifacts and detect drift after individual columns or indexes change.
package monitor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// Capture the real signal's artifact row inside the rolled-back fault. A gap
// in older pending groups can withhold a schema verdict without changing the
// catalog predicates for MG-C1 itself.
type computePaygoMigrationSource struct {
	snMainnetMigrationTxSource
	row Row
}

// Keep the same transaction for the observation and its migration history.
func (self *computePaygoMigrationSource) PostgreSQL(ctx context.Context, query string) ([]Row, error) {
	rows, err := self.snMainnetMigrationTxSource.PostgreSQL(ctx, query)
	if err == nil && len(rows) == 1 && !strings.Contains(query, "FROM migration_catalog") {
		self.row = rows[0]
	}
	return rows, err
}

// A release without MG-C1 has no metering artifacts. In a linked binary the
// signal must see each artifact at its own version and report changes to its
// key, default or index under that version even as other groups move it.
func TestMigrationsComputePaygo(t *testing.T) {
	steps := []struct {
		id    string
		fault string
	}{
		{"compute_paygo", `ALTER TABLE compute_paygo ALTER COLUMN cap_nano_usd DROP NOT NULL`},
		{"compute_paygo_setup", `ALTER TABLE compute_paygo_setup DROP CONSTRAINT compute_paygo_setup_setup_id_key`},
		{"compute_paygo_usage", `ALTER TABLE compute_paygo_usage ALTER COLUMN paid SET DEFAULT true`},
		{"compute_paygo_usage_period", `DROP INDEX compute_paygo_usage_period`},
		{"compute_paygo_sub", `DROP INDEX compute_paygo_sub; CREATE INDEX compute_paygo_sub ON compute_paygo (stripe_sub)`},
	}
	if !server.SidecarMgC1Linked() {
		for _, step := range steps {
			if server.ComputePaygoMigrationVersion(step.id) != 0 || len(computePaygoMigrationContracts()) != 0 {
				t.Fatalf("unlinked ledger published %s", step.id)
			}
		}
		return
	}
	versions := make([]int, len(steps))
	for i, step := range steps {
		versions[i] = server.ComputePaygoMigrationVersion(step.id)
		if versions[i] < 1 || (i > 0 && versions[i] <= versions[i-1]) {
			t.Fatalf("%s has an invalid migration position in %v", step.id, versions)
		}
	}
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(tb testing.TB) {
		for _, head := range append([]int{versions[0] - 1}, versions...) {
			server.ApplyDbMigrationsUpTo(tb.Context(), head)
			row, drift := migrationPingDatabaseCheck(tb, tb.Context())
			if drift != "" {
				tb.Fatalf("metered billing prefix %d reports drift: %s", head, drift)
			}
			for i, version := range versions {
				column := migrationCurrentSuffixTestContract(tb, version).artifact.rowColumn
				if column >= len(row) || migrationBool(row[column]) != (head >= version) {
					tb.Fatalf("%s has unexpected presence at version %d", steps[i].id, head)
				}
			}
		}
		for i, step := range steps {
			snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
				if _, err := tx.Exec(ctx, step.fault); err != nil {
					tb.Fatal(err)
				}
				source := &computePaygoMigrationSource{snMainnetMigrationTxSource: snMainnetMigrationTxSource{tx: tx}}
				alerts, err := NewMigrationsSignal().Run(ctx, syntheticSettings(source))
				if err != nil {
					tb.Fatal(err)
				}
				artifact := migrationCurrentSuffixTestContract(tb, versions[i]).artifact
				if artifact.rowColumn >= len(source.row) || migrationBool(source.row[artifact.rowColumn]) {
					tb.Fatalf("monitor accepted the fault in %s", step.id)
				}
				if versions[len(versions)-1] > migrationCatalogAuthorityHead(migrationCurrentSuffixContracts()) {
					unknown := requireAlertClass(tb, alerts, "cannot-observe")
					if !strings.Contains(unknown.Observed, "unqualified_artifact_predicates=1") {
						tb.Fatalf("%s fault was not isolated: %s", step.id, unknown.Observed)
					}
					return
				}
				alert := requireAlertClass(tb, alerts, "migration-schema-drift")
				if !strings.Contains(alert.Markdown(), fmt.Sprintf("%s@v%d", artifact.name, versions[i])) {
					tb.Fatalf("%s lost its owning migration: %s", step.id, alert.Markdown())
				}
			})
		}
	})
}
