//go:build sidecar_pending

// Each private field has a separate mutation. Both predicates must fail
// on a changed default, including a default that would enable recovery.
package monitor

import (
	"context"
	"testing"

	"github.com/urnetwork/server"
)

func TestComputeEnclaveBalanceMigration(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(tb testing.TB) {
		version := server.ComputeEnclaveBalanceMigrationVersion()
		contract := migrationCurrentSuffixTestContract(tb, version)
		server.ApplyDbMigrationsUpTo(tb.Context(), version-1)
		snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
			snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, false)
		})
		server.ApplyDbMigrationsUpTo(tb.Context(), version)
		for _, fault := range []string{
			"ALTER TABLE compute_enclave ALTER COLUMN balance_stop_time SET DEFAULT now()",
			"ALTER TABLE compute_enclave ALTER COLUMN balance_restart SET DEFAULT true",
			"ALTER TABLE compute_enclave ALTER COLUMN balance_restart DROP NOT NULL",
		} {
			snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
				snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, true)
				if _, err := tx.Exec(ctx, fault); err != nil {
					tb.Fatal(err)
				}
				snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, false)
				checkComputeLedgerMigrationFault(tb, ctx, tx, contract.artifact)
			})
		}
	})
}

// A default that called every room a keeper's start, or none of them stopped by a person, would be a wrong answer about
// who acted, so each one fails, as does a second key's place taken by default.
func TestComputeEnclaveIndexerMigration(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(tb testing.TB) {
		version := server.ComputeEnclaveIndexerMigrationVersion()
		contract := migrationCurrentSuffixTestContract(tb, version)
		server.ApplyDbMigrationsUpTo(tb.Context(), version-1)
		snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
			snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, false)
		})
		server.ApplyDbMigrationsUpTo(tb.Context(), version)
		for _, fault := range []string{
			"ALTER TABLE compute_enclave ALTER COLUMN keeper_start SET DEFAULT true",
			"ALTER TABLE compute_enclave ALTER COLUMN keeper_start DROP NOT NULL",
			"ALTER TABLE compute_enclave ALTER COLUMN stop_asked SET DEFAULT true",
			"ALTER TABLE compute_enclave ALTER COLUMN stop_asked DROP NOT NULL",
			"ALTER TABLE compute_enclave ALTER COLUMN auth_key_id SET DEFAULT gen_random_uuid()",
		} {
			snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
				snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, true)
				if _, err := tx.Exec(ctx, fault); err != nil {
					tb.Fatal(err)
				}
				snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, false)
				checkComputeLedgerMigrationFault(tb, ctx, tx, contract.artifact)
			})
		}
	})
}
