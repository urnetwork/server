//go:build sidecar_pending

package monitor

// Changes to a group's schema that leave each object in its place: the contract of the version that made the object
// fails, and the signal names it.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// A table, column, key, reference, check, index or guard changed after its version breaks the contract of the version
// that made it, by an object the contract's row names. TestMigrationGroupSchemaContractsMissNoBrokenObject takes every
// object away once; these are changed and still there, but for the last two.
func TestMigrationGroupSchemaFaultsReachSignal(t *testing.T) {
	linkedMigrationTestEnv().Run(t, func(tb testing.TB) {
		for _, test := range []struct {
			object, part string
			fault        string
		}{
			{object: "network_auth_key", part: "max_uses", fault: `ALTER TABLE network_auth_key ALTER COLUMN max_uses TYPE bigint`},
			{object: "network_auth_key", part: "use_count", fault: `ALTER TABLE network_auth_key ALTER COLUMN use_count SET DEFAULT 1`},
			{object: "network_auth_key", part: "secret_sha256", fault: `ALTER TABLE network_auth_key ALTER COLUMN secret_sha256 DROP NOT NULL`},
			{object: "network_auth_key", fault: `ALTER TABLE network_auth_key SET UNLOGGED`},
			{object: "network_sidecar_limit", part: "network_sidecar_limit_pkey", fault: `ALTER TABLE network_sidecar_limit DROP CONSTRAINT network_sidecar_limit_pkey`},
			{object: "team_seat", part: "team_seat_seat_count_check", fault: `ALTER TABLE team_seat DROP CONSTRAINT team_seat_seat_count_check; ALTER TABLE team_seat ADD CONSTRAINT team_seat_seat_count_check CHECK (seat_count >= 0)`},
			{object: "network_config_handback", part: "network_config_handback_network_id_fkey", fault: `ALTER TABLE network_config_handback DROP CONSTRAINT network_config_handback_network_id_fkey; ALTER TABLE network_config_handback ADD CONSTRAINT network_config_handback_network_id_fkey FOREIGN KEY (network_id) REFERENCES network_acl_head(network_id)`},
			{object: "network_member", part: "invited_role", fault: `ALTER TABLE network_member DROP COLUMN invited_role`},
			{object: "network_auth_key", part: "network_auth_key_expire_time", fault: `DROP INDEX network_auth_key_expire_time`},
			{object: "sidecar_identity", part: "sidecar_identity_network_id", fault: `DROP INDEX sidecar_identity_network_id; CREATE INDEX sidecar_identity_network_id ON sidecar_identity (sidecar_id, network_id)`},
			{object: "sidecar_identity_binding", part: "sidecar_identity_binding_client_id", fault: `DROP INDEX sidecar_identity_binding_client_id; CREATE INDEX sidecar_identity_binding_client_id ON sidecar_identity_binding (client_id)`},
			{object: "dns_label", part: "dns_label_network_id", fault: `DROP INDEX dns_label_network_id; CREATE INDEX dns_label_network_id ON dns_label (network_id, root, kind)`},
			{object: "dns_label", part: "dns_label_network_id", fault: `DROP INDEX dns_label_network_id; CREATE INDEX dns_label_network_id ON dns_label (network_id, root, kind) WHERE network_id IS NULL`},
			{object: "team_seat_change", part: "team_seat_change_open", fault: `DROP INDEX team_seat_change_open; CREATE UNIQUE INDEX team_seat_change_open ON team_seat_change (network_id)`},
			{object: "transfer_balance", part: "transfer_balance_pending_service_debit_guard", fault: `ALTER TABLE transfer_balance DISABLE TRIGGER transfer_balance_pending_service_debit_guard`},
			{object: "network_client_lease", fault: `DROP TABLE network_client_lease`},
		} {
			version := migrationGroupSchemaVersionForTest(test.object, test.part)
			if version == 0 {
				tb.Errorf("no row names %s %s", test.object, test.part)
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
		version := migrationGroupSchemaVersionForTest("network_auth_key", "network_auth_key_expire_time")
		contract := migrationCurrentSuffixTestContract(tb, version)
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
			if want := fmt.Sprintf("%s@v%d", contract.artifact.name, version); !strings.Contains(drift.Observed, want) {
				tb.Fatalf("the signal does not name %s: %s", want, drift.Observed)
			}
		})
	})
}

// The version whose row names an object, a part of a relation or a whole one, and which no later one changes; 0 for none.
func migrationGroupSchemaVersionForTest(object string, part string) int {
	for index := range migrationGroupSchemaRows {
		step := &migrationGroupSchemaRows[index]
		if step.unchangedSince == 0 && slices.ContainsFunc(step.items, func(item migrationSchemaItem) bool {
			return item.object == object && item.part == part && !item.removed && item.until == migrationSchemaPlace{}
		}) {
			return step.version()
		}
	}
	return 0
}
