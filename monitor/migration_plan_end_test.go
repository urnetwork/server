package monitor

import (
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// The contract follows the linked marker and stays absent in a release.
func TestPlanEndMigrationFollowsItsMarker(t *testing.T) {
	version := server.SidecarPlanEndMigrationVersion()
	contracts := planEndMigrationContracts()
	if !server.SidecarPlanEndLinked() {
		if version != 0 || len(contracts) != 0 {
			t.Fatal("a release pinned the pending table")
		}
		return
	}
	if version <= server.SidecarTeamChargesMigrationVersion() || len(contracts) != 1 {
		t.Fatal("no contract of its own after the team charges")
	}
	contract := migrationCurrentSuffixTestContract(t, version)
	for _, name := range []string{"network_plan_end", "plan_end_time", "chosen", "unpaid_time"} {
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
