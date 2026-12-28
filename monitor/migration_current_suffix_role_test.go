// A published predicate can hold early when a migration skips the pool role
// or a data migration or marker checks an existing schema.
package monitor

import (
	"context"
	"testing"

	"github.com/urnetwork/server"
)

// The fixture role is observed on its own returned application connection;
// neither a username nor privilege inferred from the launcher is authority.
func migrationPoolRoleSuperuserForTest(t testing.TB, ctx context.Context) bool {
	t.Helper()
	var superuser bool
	server.Db(ctx, func(conn server.PgConn) {
		if err := conn.QueryRow(ctx, "SELECT "+transactionTimeoutPoolRoleSuperuserQuery).Scan(&superuser); err != nil {
			t.Fatal(err)
		}
	})
	return superuser
}

// A data-only migration's schema predicate first holds at its target table's
// migration. The transaction bound also accepts a superuser before its migration.
func migrationCurrentSuffixExpectedPresenceForTest(artifact migrationArtifact, head int, poolRoleSuperuser bool) bool {
	if artifact.requiredVersion == 0 {
		return false
	}
	if since, ok := migrationGroupSchemaSince(artifact.requiredVersion); ok {
		return since <= head
	}
	switch artifact.requiredVersion {
	case server.SidecarMailDnsMigrationVersion(), server.CodeMigrationVersion("sidecar_mg_f1"),
		server.CodeMigrationVersion("sidecar_feedback_triage"), server.SidecarMailPolicyMigrationVersion(),
		server.SidecarMailObservationMigrationVersion(), server.SidecarTeamChargesMigrationVersion(),
		server.CodeMigrationVersion("services_inquiry"), server.SidecarMemberSuspensionMigrationVersion(),
		server.SidecarPlanEndMigrationVersion(), server.SidecarPlanEndNoticeMigrationVersion():
		// Each of these no-op markers follows its last required DDL.
		// The raw schema predicate sees that DDL one prefix before
		// the monitor requires it at the published marker.
		return artifact.requiredVersion-1 <= head
	case deletedNetworkBackfillMigrationContract().artifact.requiredVersion:
		return deletedNetworkMigrationContract().artifact.requiredVersion <= head
	case networkFounderCutoffMigrationContract().artifact.requiredVersion:
		return networkFounderMigrationContract().artifact.requiredVersion <= head
	}
	return artifact.requiredVersion <= head || poolRoleSuperuser &&
		artifact.requiredVersion == server.CodeMigrationVersion(server.ApplicationTransactionTimeoutMigrationId)
}

// The Founder cutoff checks the existing table's schema in either pool role.
func TestMigrationCurrentSuffixFounderCutoffPrefixExpectations(t *testing.T) {
	schemaVersion := server.NetworkFounderSchemaMigrationVersion()
	cutoffVersion := server.NetworkFounderCutoffMigrationVersion()
	if schemaVersion < 1 || cutoffVersion != schemaVersion+1 {
		t.Fatalf("Founder table and cutoff migrations at %d and %d are not consecutive", schemaVersion, cutoffVersion)
	}
	for _, version := range []int{schemaVersion, cutoffVersion} {
		artifact := migrationCurrentSuffixTestContract(t, version).artifact
		for _, head := range []int{schemaVersion - 1, schemaVersion, cutoffVersion} {
			for _, superuser := range []bool{false, true} {
				want := schemaVersion <= head
				if got := migrationCurrentSuffixExpectedPresenceForTest(artifact, head, superuser); got != want {
					t.Fatalf("Founder artifact %d at prefix %d (superuser %t) present=%t, want %t", version, head, superuser, got, want)
				}
			}
		}
	}
}

// The old universal-false expectation contradicted the actual superuser
// predicate at prefix 793. Ordinary roles and unrelated versions keep their
// complete before/at/after checks; there is no skip or future-artifact waiver.
func TestMigrationCurrentSuffixTransactionBoundRoleExpectations(t *testing.T) {
	version := server.CodeMigrationVersion(server.ApplicationTransactionTimeoutMigrationId)
	if version <= migrationCurrentSuffixFirstVersion {
		t.Fatal("transaction-bound fixture requires its published later version")
	}
	artifact := migrationCurrentSuffixTestContract(t, version).artifact
	for _, superuser := range []bool{false, true} {
		for _, head := range []int{migrationCurrentSuffixFirstVersion - 1, version - 1, version, version + 1} {
			want := superuser || version <= head
			if got := migrationCurrentSuffixExpectedPresenceForTest(artifact, head, superuser); got != want {
				t.Fatalf("transaction-bound role=%t head=%d present=%t want=%t", superuser, head, got, want)
			}
			for _, other := range migrationCurrentSuffixContracts() {
				if other.artifact.requiredVersion == version {
					continue
				}
				if got := migrationCurrentSuffixExpectedPresenceForTest(other.artifact, head, superuser); got != (other.artifact.requiredVersion <= head) {
					t.Fatalf("role=%t changed unrelated artifact %d at head %d", superuser, other.artifact.requiredVersion, head)
				}
			}
		}
	}
}

// The same native role fact used by the complete-prefix test agrees with the
// real unmodified predicate on both sides of this migration's boundary.
func TestMigrationsTransactionTimeoutPublishedPrefixesFollowPoolRole(t *testing.T) {
	version := server.CodeMigrationVersion(server.ApplicationTransactionTimeoutMigrationId)
	contract := migrationCurrentSuffixTestContract(t, version)
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(tb testing.TB) {
		superuser := migrationPoolRoleSuperuserForTest(tb, tb.Context())
		for _, head := range []int{migrationCurrentSuffixFirstVersion - 1, version - 1, version} {
			server.ApplyDbMigrationsUpTo(tb.Context(), head)
			row, drift := migrationPingDatabaseCheck(tb, tb.Context())
			want := migrationCurrentSuffixExpectedPresenceForTest(contract.artifact, head, superuser)
			if drift != "" || len(row) <= contract.artifact.rowColumn || migrationBool(row[contract.artifact.rowColumn]) != want {
				tb.Fatalf("transaction-bound role=%t prefix=%d want=%t drift=%s", superuser, head, want, drift)
			}
		}
	})
}
