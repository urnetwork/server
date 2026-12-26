package monitor

import (
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// The contract follows the linked marker and stays absent in a release.
func TestMemberSuspensionMigrationFollowsItsMarker(t *testing.T) {
	version := server.SidecarMemberSuspensionMigrationVersion()
	contracts := memberSuspensionMigrationContracts()
	if !server.SidecarMemberSuspensionLinked() {
		if version != 0 || len(contracts) != 0 {
			t.Fatal("a release pinned the pending columns")
		}
		return
	}
	if version <= server.SidecarTeamChargesMigrationVersion() || len(contracts) != 1 {
		t.Fatal("no contract of its own after the team charges")
	}
	contract := migrationCurrentSuffixTestContract(t, version)
	for _, name := range []string{"network_member", "suspend_time", "removal_wait_time", "network_member_removal_wait_time"} {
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
