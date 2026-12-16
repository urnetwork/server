// The escrow revision trigger's bounded body (migration_net_escrow_revision_bounds.go,
// server db_net_escrow_revision_bounds.go): its contract is registered at its
// migration's version, and its predicate admits exactly the function that
// migration installs, body and plan setting. The predicate is evaluated
// directly, as the residential lock's are.
package monitor

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// The contract follows its migration's position in the server's list and pins
// that version's row column with no retirement.
func TestMigrationsNetEscrowBoundedRevisionContractFollowsItsVersion(t *testing.T) {
	version := server.NetEscrowContractsBoundedRevisionMigrationVersion()
	if version < migrationCurrentSuffixFirstVersion || server.MigrationCount() < version {
		t.Fatalf("the bounded revision migration is at %d, head %d", version, server.MigrationCount())
	}
	contract := migrationCurrentSuffixTestContract(t, version)
	if contract.artifact.rowColumn != version-589 || contract.artifact.removedVersion != 0 {
		t.Fatalf("bounded revision contract at %d is %+v", version, contract.artifact)
	}
	if contract.query != netEscrowContractsBoundedRevisionArtifactQuery() {
		t.Fatalf("bounded revision contract query is not the function's predicate: %s", contract.query)
	}
}

// One version behind, the function has the earlier body without the plan
// setting, and the predicate refuses it; at its version the installed
// function is admitted; and a rolled-back body fault and each configuration
// fault are refused.
func TestMigrationsNetEscrowBoundedRevisionAdmitsTheInstalledFunction(t *testing.T) {
	version := server.NetEscrowContractsBoundedRevisionMigrationVersion()
	contract := migrationCurrentSuffixTestContract(t, version)
	planSetting := strings.Replace(server.NetEscrowContractsBoundedRevisionFunctionConfig, "=", " = ", 1)
	faults := []struct{ name, sql string }{
		{"the earlier body with the plan setting", `CREATE OR REPLACE FUNCTION transfer_contract_escrow_revision() RETURNS trigger LANGUAGE plpgsql SET ` +
			planSetting + ` AS $body$` + server.NetEscrowContractsRevisionLegacyFunctionBodySql + `$body$`},
		{"without its plan setting", `ALTER FUNCTION transfer_contract_escrow_revision() RESET plan_cache_mode`},
		{"with a generic plan", `ALTER FUNCTION transfer_contract_escrow_revision() SET plan_cache_mode = force_generic_plan`},
		{"security definer", `ALTER FUNCTION transfer_contract_escrow_revision() SECURITY DEFINER`},
	}
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		server.ApplyDbMigrationsUpTo(t.Context(), version-1)
		snMainnetMigrationFaultTx(t, func(ctx context.Context, tx server.PgTx) {
			snMainnetMigrationAdmitted(t, ctx, tx, contract.query, false)
		})
		server.ApplyDbMigrationsUpTo(t.Context(), version)
		for _, fault := range faults {
			snMainnetMigrationFaultTx(t, func(ctx context.Context, tx server.PgTx) {
				snMainnetMigrationAdmitted(t, ctx, tx, contract.query, true)
				if _, err := tx.Exec(ctx, fault.sql); err != nil {
					t.Fatalf("apply %s: %v", fault.name, err)
				}
				snMainnetMigrationAdmitted(t, ctx, tx, contract.query, false)
			})
		}
	})
}
