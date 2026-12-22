//go:build sidecar_pending

// Each private field has a separate mutation. Every predicate must fail
// on a changed default, including one that would enable recovery or turn
// every month reserve off.
package monitor

import (
	"context"
	"testing"

	"github.com/urnetwork/server"
)

func TestComputeEnclaveBalanceMigration(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(tb testing.TB) {
		checkComputeEnclaveMigration(tb, server.ComputeEnclaveBalanceMigrationVersion(), []string{
			"ALTER TABLE compute_enclave ALTER COLUMN balance_stop_time SET DEFAULT now()",
			"ALTER TABLE compute_enclave ALTER COLUMN balance_restart SET DEFAULT true",
			"ALTER TABLE compute_enclave ALTER COLUMN balance_restart DROP NOT NULL",
		})
		checkComputeEnclaveMigration(tb, server.ComputeEnclaveMonthOffMigrationVersion(), []string{
			"ALTER TABLE compute_enclave ALTER COLUMN month_off SET DEFAULT true",
			"ALTER TABLE compute_enclave ALTER COLUMN month_off DROP NOT NULL",
			"ALTER TABLE compute_enclave DROP COLUMN month_off",
		})
	})
}

// The contract at version holds from its own step on, and not after any of faults.
func checkComputeEnclaveMigration(tb testing.TB, version int, faults []string) {
	tb.Helper()
	contract := migrationCurrentSuffixTestContract(tb, version)
	server.ApplyDbMigrationsUpTo(tb.Context(), version-1)
	snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
		snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, false)
	})
	server.ApplyDbMigrationsUpTo(tb.Context(), version)
	for _, fault := range faults {
		snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
			snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, true)
			if _, err := tx.Exec(ctx, fault); err != nil {
				tb.Fatal(err)
			}
			snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, false)
			checkComputeLedgerMigrationFault(tb, ctx, tx, contract.artifact)
		})
	}
}
