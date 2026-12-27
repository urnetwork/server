package sidecarrestore

// What evs holds of the repos of a network that moved its log home (model/network_storage_home.go): whether every one of
// them left. A repo stays active here until the store that took it has proven that it holds all of it, so one that is
// anything but moved, or gone by a deletion of its own, may be the only whole copy, whatever the log's move says.

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The network has no head row, so nothing says that the log here names every repo it had.
var errNetworkStorageHomeNoHead = errors.New("the network's log has no head here")

// Whether nothing of the repo is needed here any more, and when it left, zero for one that held nothing here or that its
// own people deleted. A repo of another network, whatever the log says of it, is not this one's to wait for.
func repoLeftHome(networkId server.Id, read *EvsRepoRead) (leftTime time.Time, left bool) {
	if read == nil || read.Object == nil || repoNamesAnotherNetwork(read.Object, networkId) {
		return time.Time{}, true
	}
	switch read.Object.GetState() {
	case protocol.EvsRepoState_EVS_REPO_MOVED:
		return time.UnixMilli(read.Object.GetStateMs()).UTC(), true
	case protocol.EvsRepoState_EVS_REPO_SHREDDING, protocol.EvsRepoState_EVS_REPO_SHREDDED:
		return time.Time{}, true
	}
	return time.Time{}, false
}

// When the last repo of the network left, by its log at its head row, its config repo among them, and whether every one
// has. An error where the log or a repo does not read.
func NetworkStorageHome(ctx context.Context, blobs sidecar.BlobStore, sequencer *model.ConfigLogSequencer, networkId server.Id) (homeTime time.Time, home bool, returnErr error) {
	if blobs == nil {
		return time.Time{}, false, ErrDowngradeGraceDeleteDeps
	}
	if sequencer == nil {
		var err error
		if sequencer, err = model.CurrentWorkerConfigLogSequencer(); err != nil {
			return time.Time{}, false, err
		}
	}
	head, err := model.GetNetworkAclHead(ctx, networkId)
	if err != nil {
		return time.Time{}, false, err
	}
	if head == nil {
		return time.Time{}, false, errNetworkStorageHomeNoHead
	}
	repoIds, err := model.DowngradeGraceRepoIds(ctx, sequencer, &model.DowngradeGraceDue{NetworkId: networkId, Head: head})
	if err != nil {
		return time.Time{}, false, err
	}
	firstCluster, err := blobs.FirstCluster()
	if err != nil {
		return time.Time{}, false, err
	}
	for _, repoId := range repoIds {
		read, err := ReadPlacedRepo(ctx, blobs, firstCluster, networkId, repoId)
		if err != nil {
			return time.Time{}, false, err
		}
		leftTime, left := repoLeftHome(networkId, read)
		if !left {
			return time.Time{}, false, nil
		}
		if homeTime.Before(leftTime) {
			homeTime = leftTime
		}
	}
	return homeTime, true, nil
}
