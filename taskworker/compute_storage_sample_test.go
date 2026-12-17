package taskworker

// compute_storage's sample (DESIGN-SECOND-PASS.md §48.11; tier-storage-charge): given only where this binary links
// network_quota_state (MG2) and the compute ledger (MG-C1), so compute_storage is scheduled there and bound queued-only
// everywhere else. Pure: no store is read.

import (
	"testing"

	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
)

func TestComputeStorageSampleNeedsItsTables(t *testing.T) {
	sampler := newComputeStorageSampler()
	linked := server.SidecarMg2Linked() && server.SidecarMgC1Linked()
	if (sampler != nil) != linked {
		t.Fatalf("a sample %v where the tables are linked %t", sampler, linked)
	}
	remove := work.InstallComputeJobDeps(&work.ComputeJobDeps{StorageSampler: sampler})
	defer remove()
	for _, job := range work.ComputeJobDesign(nil) {
		if job.Name != work.ComputeJobStorage {
			continue
		}
		if scheduled := job.Cadence == work.ComputeJobCadenceEvery; scheduled != linked {
			t.Fatalf("compute_storage %+v where the tables are linked %t", job, linked)
		}
		return
	}
	t.Fatal("compute_storage is not in the table")
}
