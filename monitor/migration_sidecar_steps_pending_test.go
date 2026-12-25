//go:build sidecar_pending

// The groups' derived contracts on PostgreSQL's own catalogs.
package monitor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// Each step's contract fails on the schema before its step and holds from it on, to the linked head, where the signal
// has no fault to tell. A marker follows its group's last step and the ledger's floor creates nothing, so both hold
// before their versions.
func TestSidecarStepContractsHoldFromTheirStepOn(t *testing.T) {
	derived := migrationSidecarStepVersionsForTest()
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		present := func(version int) (present bool) {
			t.Helper()
			query := migrationCurrentSuffixTestContract(t, version).query
			server.Db(ctx, func(conn server.PgConn) {
				present = finishedTaskContractPresent(t, ctx, conn, query)
			})
			return present
		}
		for _, step := range server.SidecarGroupSteps() {
			if !derived[step.Version] {
				continue
			}
			server.ApplyDbMigrationsUpTo(ctx, step.Version-1)
			created := step.Statement != "" && migrationCurrentSuffixTestContract(t, step.Version).artifact.name != "sidecar compute PostgreSQL floor"
			if created && present(step.Version) {
				t.Errorf("version %d holds before its step: %.160q", step.Version, step.Statement)
			}
			server.ApplyDbMigrationsUpTo(ctx, step.Version)
			if !present(step.Version) {
				t.Errorf("version %d does not hold at its step: %.160q\n%s", step.Version, step.Statement, migrationCurrentSuffixTestContract(t, step.Version).query)
			}
		}
		server.ApplyDbMigrationsUpTo(ctx, server.MigrationCount())
		for _, step := range server.SidecarGroupSteps() {
			if derived[step.Version] && !present(step.Version) {
				t.Errorf("version %d no longer holds at the linked head: %.160q", step.Version, step.Statement)
			}
		}
		if _, drift := migrationPingDatabaseCheck(t, ctx); drift != "" {
			t.Errorf("the linked head drifts: %s", drift)
		}
	})
}

// A table, column, key, reference, check, index or guard changed after its step breaks the contract of the step that
// made it, and the signal names it.
func TestSidecarStepFaultsReachSignal(t *testing.T) {
	linkedMigrationTestEnv().Run(t, func(tb testing.TB) {
		for _, test := range []struct {
			name  string
			fault string
		}{
			{name: "sidecar table network_auth_key", fault: `ALTER TABLE network_auth_key ALTER COLUMN max_uses TYPE bigint`},
			{name: "sidecar table network_auth_key", fault: `ALTER TABLE network_auth_key ALTER COLUMN use_count SET DEFAULT 1`},
			{name: "sidecar table network_auth_key", fault: `ALTER TABLE network_auth_key ALTER COLUMN secret_sha256 DROP NOT NULL`},
			{name: "sidecar table network_auth_key", fault: `ALTER TABLE network_auth_key SET UNLOGGED`},
			{name: "sidecar table network_sidecar_limit", fault: `ALTER TABLE network_sidecar_limit DROP CONSTRAINT network_sidecar_limit_pkey`},
			{name: "sidecar table team_seat_subscription", fault: `ALTER TABLE team_seat_subscription DROP CONSTRAINT team_seat_subscription_seat_count_check`},
			{name: "sidecar table team_seat_wait", fault: `ALTER TABLE team_seat_wait DROP CONSTRAINT team_seat_wait_member_id_fkey`},
			{name: "sidecar columns of network_member from invite_id", fault: `ALTER TABLE network_member DROP COLUMN invite_id`},
			{name: "sidecar index network_auth_key_expire_time", fault: `DROP INDEX network_auth_key_expire_time`},
			{name: "sidecar index sidecar_identity_network_id", fault: `DROP INDEX sidecar_identity_network_id; CREATE INDEX sidecar_identity_network_id ON sidecar_identity (sidecar_id, network_id)`},
			{name: "sidecar index sidecar_identity_binding_client_id", fault: `DROP INDEX sidecar_identity_binding_client_id; CREATE INDEX sidecar_identity_binding_client_id ON sidecar_identity_binding (client_id)`},
			{name: "sidecar index dns_label_network_id", fault: `DROP INDEX dns_label_network_id; CREATE INDEX dns_label_network_id ON dns_label (network_id, root, kind)`},
			{name: "sidecar index dns_label_network_id", fault: `DROP INDEX dns_label_network_id; CREATE INDEX dns_label_network_id ON dns_label (network_id, root, kind) WHERE network_id IS NULL`},
			{name: "sidecar index team_seat_order_pending", fault: `DROP INDEX team_seat_order_pending; CREATE UNIQUE INDEX team_seat_order_pending ON team_seat_order (network_id)`},
			{name: "sidecar pending service debit guard", fault: `ALTER TABLE transfer_balance DISABLE TRIGGER transfer_balance_pending_service_debit_guard`},
			{name: "sidecar group sidecar_mg1", fault: `DROP TABLE network_client_lease`},
		} {
			version := 0
			for _, contract := range sidecarGroupMigrationContracts() {
				if contract.artifact.name == test.name {
					version = contract.artifact.requiredVersion
				}
			}
			if version == 0 {
				tb.Errorf("no step is %s", test.name)
				continue
			}
			contract := migrationCurrentSuffixTestContract(tb, version)
			snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
				snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, true)
				if _, err := tx.Exec(ctx, test.fault); err != nil {
					tb.Fatalf("%s: %v", test.fault, err)
				}
				snMainnetMigrationAdmitted(tb, ctx, tx, contract.query, false)
			})
		}
		// one through the whole signal, which every contract takes alike
		for _, contract := range sidecarGroupMigrationContracts() {
			if contract.artifact.name != "sidecar index network_auth_key_expire_time" {
				continue
			}
			snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
				if _, err := tx.Exec(ctx, `DROP INDEX network_auth_key_expire_time`); err != nil {
					tb.Fatal(err)
				}
				source := &computePaygoMigrationSource{snMainnetMigrationTxSource: snMainnetMigrationTxSource{tx: tx}}
				alerts, err := NewMigrationsSignal().Run(ctx, syntheticSettings(source))
				if err != nil {
					tb.Fatal(err)
				}
				drift := requireAlertClass(tb, alerts, "migration-schema-drift")
				if want := fmt.Sprintf("%s@v%d", contract.artifact.name, contract.artifact.requiredVersion); !strings.Contains(drift.Observed, want) {
					tb.Fatalf("the signal does not name %s: %s", want, drift.Observed)
				}
			})
		}
	})
}
