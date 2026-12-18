// A release must not require the support tables. The private pending schema
// must satisfy the real monitor and detect loss of replay protection.
package monitor

import (
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// Exercise the catalog against a migrated private database and then remove one required index.
func TestFeedbackMigrationContractFollowsTheMarker(t *testing.T) {
	contracts := feedbackMigrationContracts()
	if !server.SidecarMgF1Linked() {
		if len(contracts) != 0 {
			t.Fatal("unlinked feedback tables affected the release monitor")
		}
		return
	}
	if len(contracts) != 1 {
		t.Fatal("missing feedback contract")
	}
	contract := migrationCurrentSuffixTestContract(t, server.CodeMigrationVersion("sidecar_mg_f1"))
	for _, table := range []string{"feedback_entry", "feedback_thread", "feedback_event", "feedback_attachment", "feedback_blob_cleanup", "feedback_coalesced_ref"} {
		if !strings.Contains(contract.query, table) {
			t.Fatalf("contract omitted %s", table)
		}
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		row, drift := migrationPingDatabaseCheck(t, ctx)
		if row[contract.artifact.rowColumn] != "t" || drift != "" {
			t.Fatalf("feedback schema does not meet the contract: %s", drift)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "DROP INDEX feedback_entry_client_ref"))
		})
		row, drift = migrationPingDatabaseCheck(t, ctx)
		if row[contract.artifact.rowColumn] != "f" || !strings.Contains(drift, contract.artifact.name) {
			t.Fatal("missing feedback replay index escaped the monitor")
		}
	})
}
