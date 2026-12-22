// The enclave meter is installed with its tables, not with an enclave's configuration.
package taskworker

import (
	"testing"

	"github.com/urnetwork/sidecar/work"
)

// A binary without one of the groups installs no meter, so the job says so rather than touching a table it does not
// have; one with them all installs it, and takes it away with its worker.
func TestComputeEnclaveMeterInstallsWithItsTables(t *testing.T) {
	if work.RegisteredJob(work.ComputeJobEnclaveMeter) == nil {
		t.Fatal("the enclave meter is not in the work registry")
	}
	for _, unlinked := range []string{work.ComputeJobGroupLedger, work.ComputeJobGroupProviders, work.ComputeJobGroupEnclaves} {
		remove := installComputeEnclaveMeter(nil, func(group string) bool { return group != unlinked })
		if work.ComputeEnclaveMeterInstalled() {
			t.Fatalf("a binary without %s installed the meter", unlinked)
		}
		remove()
	}
	remove := installComputeEnclaveMeter(nil, testComputeGroupsLinked)
	if !work.ComputeEnclaveMeterInstalled() {
		t.Fatal("a worker with the enclaves' tables installed no meter")
	}
	remove()
	if work.ComputeEnclaveMeterInstalled() {
		t.Fatal("the meter outlived its worker")
	}
}
