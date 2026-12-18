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
	testFeedbackSchemaFault(t, contract.artifact, "ALTER TABLE feedback_pause DROP CONSTRAINT feedback_pause_network_id_fkey")
}
