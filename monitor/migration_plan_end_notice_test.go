package monitor

import (
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// The contract follows the linked marker and stays absent in a release.
func TestPlanEndNoticeMigrationFollowsItsMarker(t *testing.T) {
	version := server.SidecarPlanEndNoticeMigrationVersion()
	contracts := planEndNoticeMigrationContracts()
	if !server.SidecarPlanEndNoticeLinked() {
		if version != 0 || len(contracts) != 0 {
			t.Fatal("a release pinned the pending tables")
		}
		return
	}
	if version <= server.SidecarPlanEndMigrationVersion() || len(contracts) != 1 {
		t.Fatal("no contract of its own after the plan's end")
	}
	contract := migrationCurrentSuffixTestContract(t, version)
	for _, name := range []string{"network_plan_end_deletion", "delete_time", "told_lead_days", "network_plan_end_notice", "message_key", "network_checkout_unpaid", "checkout_id"} {
		if !strings.Contains(contract.query, name) {
			t.Fatalf("the contract leaves out %s", name)
		}
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		row, drift := migrationPingDatabaseCheck(t, t.Context())
		if row[contract.artifact.rowColumn] != "t" || drift != "" {
			t.Fatalf("the schema at %d returned %q, drift %s", version, row[contract.artifact.rowColumn], drift)
		}
	})
}
