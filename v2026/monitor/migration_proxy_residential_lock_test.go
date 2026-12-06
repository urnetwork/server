// The residential exit lock's contracts (migration_proxy_residential_lock.go):
// registered at their migrations' versions, and each predicate admits exactly
// the columns its migration publishes. The predicates are evaluated directly,
// as the URL evidence contract's are.
package monitor

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The contracts follow their migrations' positions in the server's list, in
// order, and pin their versions' row columns with no retirement.
func TestMigrationsProxyResidentialLockContractsFollowTheirVersions(t *testing.T) {
	versions := server.ProxyResidentialLockMigrationVersion()
	head := server.MigrationCount()
	if versions.EgressClassColumns < 1 || versions.UniqueExitClassColumn != versions.EgressClassColumns+1 || head < versions.UniqueExitClassColumn {
		t.Fatalf("residential lock migrations are not published in order: %+v head=%d", versions, head)
	}
	for _, version := range []int{versions.EgressClassColumns, versions.UniqueExitClassColumn} {
		contract := migrationCurrentSuffixTestContract(t, version)
		if contract.artifact.rowColumn != version-589 || contract.artifact.removedVersion != 0 {
			t.Fatalf("residential lock contract at %d is %+v", version, contract.artifact)
		}
	}
}

// One version behind, a migration's columns are absent and its predicate
// refuses them; at its version the real schema is admitted; and each
// rolled-back shape fault of a published column is refused.
func TestMigrationsProxyResidentialLockAdmitsThePublishedColumns(t *testing.T) {
	versions := server.ProxyResidentialLockMigrationVersion()
	for _, test := range []struct {
		version int
		faults  []struct{ name, sql string }
	}{
		{versions.EgressClassColumns, []struct{ name, sql string }{
			{"egress class absent", `ALTER TABLE provider_egress_location DROP COLUMN egress_class`},
			{"egress class widened", `ALTER TABLE provider_egress_location ALTER COLUMN egress_class TYPE varchar(32)`},
			{"egress class nullable", `ALTER TABLE provider_egress_location ALTER COLUMN egress_class DROP NOT NULL`},
			{"egress class without its default", `ALTER TABLE provider_egress_location ALTER COLUMN egress_class DROP DEFAULT`},
			{"egress class with another default", `ALTER TABLE provider_egress_location ALTER COLUMN egress_class SET DEFAULT 'residential'`},
			{"egress class epoch absent", `ALTER TABLE provider_egress_location DROP COLUMN egress_class_epoch`},
			{"egress class epoch narrowed", `ALTER TABLE provider_egress_location ALTER COLUMN egress_class_epoch TYPE integer`},
			{"egress class epoch nullable", `ALTER TABLE provider_egress_location ALTER COLUMN egress_class_epoch DROP NOT NULL`},
			{"egress class epoch with another default", `ALTER TABLE provider_egress_location ALTER COLUMN egress_class_epoch SET DEFAULT 1`},
			{"egress class time absent", `ALTER TABLE provider_egress_location DROP COLUMN egress_class_observed_at`},
			{"egress class time with a zone", `ALTER TABLE provider_egress_location ALTER COLUMN egress_class_observed_at TYPE timestamp with time zone`},
			{"egress class time not null", `ALTER TABLE provider_egress_location ALTER COLUMN egress_class_observed_at SET NOT NULL`},
		}},
		{versions.UniqueExitClassColumn, []struct{ name, sql string }{
			{"exit class absent", `ALTER TABLE proxy_unique_exit DROP COLUMN exit_class`},
			{"exit class widened", `ALTER TABLE proxy_unique_exit ALTER COLUMN exit_class TYPE varchar(32)`},
			{"exit class nullable", `ALTER TABLE proxy_unique_exit ALTER COLUMN exit_class DROP NOT NULL`},
			{"exit class without its default", `ALTER TABLE proxy_unique_exit ALTER COLUMN exit_class DROP DEFAULT`},
			{"exit class defaults to residential", `ALTER TABLE proxy_unique_exit ALTER COLUMN exit_class SET DEFAULT 'residential'`},
		}},
	} {
		contract := migrationCurrentSuffixTestContract(t, test.version)
		(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
			server.ApplyDbMigrationsUpTo(t.Context(), test.version-1)
			snMainnetMigrationFaultTx(t, func(ctx context.Context, tx server.PgTx) {
				snMainnetMigrationAdmitted(t, ctx, tx, contract.query, false)
			})
			server.ApplyDbMigrationsUpTo(t.Context(), test.version)
			for _, fault := range test.faults {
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
}
