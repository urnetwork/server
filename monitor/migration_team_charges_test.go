package monitor

import (
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// The contract follows the linked marker and stays absent in a release.
func TestTeamChargesMigrationFollowsItsMarker(t *testing.T) {
	version := server.SidecarTeamChargesMigrationVersion()
	contracts := teamChargesMigrationContracts()
	if !server.SidecarTeamChargesLinked() {
		if version != 0 || len(contracts) != 0 {
			t.Fatal("a release pinned the pending columns")
		}
		return
	}
	if version <= server.SidecarMailObservationMigrationVersion() || len(contracts) != 1 {
		t.Fatal("no contract of its own after the mail observations")
	}
	contract := migrationCurrentSuffixTestContract(t, version)
	for _, name := range []string{"network_team", "visitor_charges_allowed", "visitor_charges_end_time"} {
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
