// The pending ledger steps have no published positions in a release build.
package monitor

import (
	"testing"

	"github.com/urnetwork/server"
)

// A registered contract must sit at its own step, before the group marker.
func TestComputeOverrunMigrationRegistration(t *testing.T) {
	steps := []string{"compute_charge_declared", "compute_overrun_question", "compute_op_binding", "compute_charge_binding"}
	if !server.SidecarMgC1Linked() {
		if len(computeOverrunMigrationContracts()) != 0 {
			t.Fatal("a release without the ledger published a provider contract")
		}
		for _, id := range steps {
			if version := server.ComputeOverrunMigrationVersion(id); version != 0 {
				t.Fatalf("unlinked %s has version %d", id, version)
			}
		}
		return
	}
	contracts := computeOverrunMigrationContracts()
	if len(contracts) != len(steps) {
		t.Fatalf("got %d overrun contracts, want %d", len(contracts), len(steps))
	}
	previous := 0
	for i, id := range steps {
		version := server.ComputeOverrunMigrationVersion(id)
		if version <= previous || version >= server.CodeMigrationVersion("sidecar_mg_c1") {
			t.Fatalf("%s version %d after %d", id, version, previous)
		}
		registered := migrationCurrentSuffixTestContract(t, version)
		if registered.query != contracts[i].query || registered.artifact.rowColumn != version-589 || registered.artifact.removedVersion != 0 {
			t.Fatalf("%s at %d has unexpected contract %+v", id, version, registered.artifact)
		}
		previous = version
	}
}
