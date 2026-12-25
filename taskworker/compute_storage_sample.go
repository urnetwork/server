package taskworker

// compute_storage's sample (DESIGN-SECOND-PASS.md §48.11, D-TIER-25, Q-TIER-23; tier-storage-charge): what this
// process gives sidecar/work's hourly storage charge through work.ComputeJobDeps.StorageSampler, the networks whose
// hosted storage is on credits and holds more than their plan includes, with the logical stored bytes above it
// (model/network_storage_included.go), read by model.NetworkStorageChargeSampleNetworks from network_quota_state, which
// evs's nightly count and usage batches keep (§20.7). A binary that links neither MG2's quota state nor MG-C1's ledger
// gives none, so compute_storage stays bound and queued-only there.

import (
	"context"
	"fmt"

	operator "github.com/urnetwork/operator-core"

	sidecarcontroller "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// See the file header.
type computeStorageSampler struct{}

// The sample this process gives compute_storage, nil where it does not link the tables the sample reads.
func newComputeStorageSampler() sidecarcontroller.ComputeStorageSampler {
	if !server.SidecarMg2Linked() || !server.SidecarMgC1Linked() {
		return nil
	}
	return computeStorageSampler{}
}

func (computeStorageSampler) StorageSample(ctx context.Context, after *operator.Id, limit int) (samples []*sidecarcontroller.ComputeStorageSample, returnErr error) {
	// the model raises a store's error; the run answers it as its own
	defer func() {
		if r := recover(); r != nil {
			samples, returnErr = nil, fmt.Errorf("compute storage sample: %v", r)
		}
	}()
	var serverAfter *server.Id
	if after != nil {
		id := server.Id(*after)
		serverAfter = &id
	}
	page, err := model.NetworkStorageChargeSampleNetworks(ctx, serverAfter, limit)
	if err != nil {
		return nil, err
	}
	samples = make([]*sidecarcontroller.ComputeStorageSample, 0, len(page))
	for _, sample := range page {
		samples = append(samples, &sidecarcontroller.ComputeStorageSample{
			NetworkId:       operator.Id(sample.NetworkId),
			StoredByteCount: sample.StoredByteCount,
		})
	}
	return samples, nil
}
