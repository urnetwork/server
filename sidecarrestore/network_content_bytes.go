package sidecarrestore

// What of a network our servers hold beside its settings, counted for the mails after its plan's end (owner decision
// 1504; model.NetworkPlanEndNoticeDeps.ContentBytes): the bytes of every repo that goes (model.PlanEndContentKind). Reads
// alone.

import (
	"context"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

type NetworkContentDeps struct {
	Host *sidecar.ServiceHost
	Evs  *evsservice.EvsSettings
	// nil for the worker's
	Sequencer *model.ConfigLogSequencer
}

// The network's bytes with us beside its settings, by its log exactly at its head row. An error where the log stands
// anywhere else or a repo doesn't read, and never a count that leaves something out. A repo that moved away, or whose
// keys are gone, counts nothing.
func NetworkContentBytes(ctx context.Context, deps *NetworkContentDeps, networkId server.Id) (int64, error) {
	if deps == nil || deps.Host == nil || deps.Host.Blobs == nil {
		return 0, ErrDowngradeGraceDeleteDeps
	}
	sequencer := deps.Sequencer
	if sequencer == nil {
		var err error
		if sequencer, err = model.CurrentWorkerConfigLogSequencer(); err != nil {
			return 0, err
		}
	}
	head, err := model.GetNetworkAclHead(ctx, networkId)
	if err != nil {
		return 0, err
	}
	named, err := model.ReadNetworkPlanEndRepos(ctx, sequencer, networkId, head)
	if err != nil {
		return 0, err
	}
	firstCluster, err := deps.Host.Blobs.FirstCluster()
	if err != nil {
		return 0, err
	}
	total := int64(0)
	for _, repoId := range named.Content {
		read, err := ReadPlacedRepo(ctx, deps.Host.Blobs, firstCluster, networkId, repoId)
		if err != nil {
			return 0, err
		}
		if read.Object == nil || repoNamesAnotherNetwork(read.Object, networkId) {
			continue
		}
		switch read.Object.GetState() {
		case protocol.EvsRepoState_EVS_REPO_SHREDDING, protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_MOVED:
			continue
		}
		byteCount, err := storedRepoBytes(ctx, deps.Host, deps.Evs, read.Cluster, repoId, networkId)
		if err != nil {
			return 0, err
		}
		total += byteCount
	}
	return total, nil
}

// One repo's bytes, as the nightly count counts them.
func storedRepoBytes(ctx context.Context, host *sidecar.ServiceHost, evs *evsservice.EvsSettings, cluster sidecar.BlobCluster, repoId sidecar.Id, networkId server.Id) (int64, error) {
	counter, err := evsservice.NewNightlyPass(host, &evsservice.NightlyPassDeps{EvsSettings: evs})
	if err != nil {
		return 0, err
	}
	return counter.StoredRepoBytes(ctx, cluster, repoId, sidecar.Id(networkId))
}
