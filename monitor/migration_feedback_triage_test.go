// A private deployment with the triage marker must have both attribution and cascade protection.
package monitor

import (
	"testing"

	"github.com/urnetwork/server"
)

// The release and pending legs expose different sets of migration contracts.
func TestTriageMigrationContract(t *testing.T) {
	contracts := feedbackTriageMigrationContracts()
	if !server.SidecarFeedbackTriageLinked() {
		if len(contracts) != 0 {
			t.Fatal("release monitor pinned the unlinked triage schema")
		}
		return
	}
	if len(contracts) != 1 {
		t.Fatal("missing triage schema contract")
	}
	contract := migrationCurrentSuffixTestContract(t, server.CodeMigrationVersion("sidecar_feedback_triage"))
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		row, drift := migrationPingDatabaseCheck(t, t.Context())
		if row[contract.artifact.rowColumn] != "t" || drift != "" {
			t.Fatalf("triage schema does not meet the contract: %s", drift)
		}
	})
}
