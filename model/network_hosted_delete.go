package model

// What a network's deletion hands the job that takes its hosted store (sidecar DESIGN.md §11.13.1's delete row, which
// names it: a network's deletion deletes its evs data, each repo by §11.12's shred phases with no restore window, then
// the network's gkm objects, proj/ and projrows/; §2.8's evs-1, gkm-1, gkm-4, gkm-5 and api-7, whose objects live as
// long as the network at most; §21.9 for a held network). The deletion's transaction deletes the rows the job would
// read, the head and the sidecars' identities, so what it needs of them goes in the requests themselves, which commit
// with the deletion or not at all:
//
//	store     one request: the head's version, which the store's log must reach before a repo is taken by it
//	sidecars  one request for each page of the network's sidecars, revoked ones included, whose gkm objects go
//
// The store stage queues the last one, log, once nothing of the network's repos is left to shred.
//
// The job itself is sidecarrestore/network_hosted_delete.go's, in taskworker, which alone writes the clusters.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The job's name in taskworker's sidecar job registry.
const NetworkHostedDeleteJobName = "network.hosted_delete"

// The stages.
const (
	NetworkHostedDeleteStageStore    = "store"
	NetworkHostedDeleteStageLog      = "log"
	NetworkHostedDeleteStageSidecars = "sidecars"
)

// Args that name no stage or network: no run of them can succeed, and none touched anything.
var ErrNetworkHostedDeleteArgs = errors.New("network.hosted_delete args invalid")

// The tunables of what a deletion queues.
type NetworkHostedDeleteQueueSettings struct {
	// The most sidecars one request names, whose ids are its args.
	SidecarPageCount int
	// How long after the deletion the sidecars' gkm objects go: past every write a request admitted before the deletion
	// can still make, as the last pass of a repo's shred waits (§11.12).
	SidecarsAfter time.Duration
	// How long one run may take.
	RunMaxTime time.Duration
}

// The defaults, the only place one is set.
func DefaultNetworkHostedDeleteQueueSettings() *NetworkHostedDeleteQueueSettings {
	return &NetworkHostedDeleteQueueSettings{
		SidecarPageCount: 256,
		SidecarsAfter:    10 * time.Minute,
		RunMaxTime:       30 * time.Minute,
	}
}

// The job's args: ids and counts alone (sidecar's host_tasks.go), the same for every request under one once key.
type NetworkHostedDeleteArgs struct {
	Stage     string    `json:"stage"`
	NetworkId server.Id `json:"network_id"`
	// the store stage's: the head's version at the deletion, 0 for a network that had none
	HeadVersion uint64 `json:"head_version,omitempty"`
	// a sidecars stage's page and its sidecars
	Page       int         `json:"page,omitempty"`
	SidecarIds []server.Id `json:"sidecar_ids,omitempty"`
}

// Reads a run's args, ErrNetworkHostedDeleteArgs for those that name nothing to delete.
func ParseNetworkHostedDeleteArgs(argsBytes []byte) (*NetworkHostedDeleteArgs, error) {
	args := &NetworkHostedDeleteArgs{}
	if err := json.Unmarshal(argsBytes, args); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNetworkHostedDeleteArgs, err)
	}
	if args.NetworkId == (server.Id{}) {
		return nil, fmt.Errorf("%w: no network", ErrNetworkHostedDeleteArgs)
	}
	switch args.Stage {
	case NetworkHostedDeleteStageStore, NetworkHostedDeleteStageLog:
	case NetworkHostedDeleteStageSidecars:
		if len(args.SidecarIds) == 0 {
			return nil, fmt.Errorf("%w: a page of no sidecars", ErrNetworkHostedDeleteArgs)
		}
	default:
		return nil, fmt.Errorf("%w: stage %q", ErrNetworkHostedDeleteArgs, args.Stage)
	}
	return args, nil
}

// The once key: a network is deleted once, so its id names its store and log stages, and its page each sidecars stage.
func (self *NetworkHostedDeleteArgs) OnceKey() string {
	key := fmt.Sprintf("%s.%s.%s", NetworkHostedDeleteJobName, self.Stage, self.NetworkId)
	if self.Stage == NetworkHostedDeleteStageSidecars {
		return fmt.Sprintf("%s.%d", key, self.Page)
	}
	return key
}

// The request that runs args at runAt, for at most maxTime (zero: the host's default).
func (self *NetworkHostedDeleteArgs) Request(runAt time.Time, maxTime time.Duration) *sidecar.TaskRequest {
	// ids, a short string and integers alone: the marshal cannot fail
	argsBytes, _ := json.Marshal(self)
	return &sidecar.TaskRequest{
		Name:    NetworkHostedDeleteJobName,
		OnceKey: self.OnceKey(),
		Args:    argsBytes,
		RunAt:   runAt,
		MaxTime: maxTime,
	}
}

// What to queue with networkId's deletion at now, read in its transaction before its rows go: none for a network that
// has neither a head nor a sidecar, which never had anything hosted.
func NetworkHostedDeleteRequestsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time, settings *NetworkHostedDeleteQueueSettings) []*sidecar.TaskRequest {
	if settings == nil {
		settings = DefaultNetworkHostedDeleteQueueSettings()
	}
	var head *NetworkAclHead
	if server.SidecarMg2Linked() {
		var err error
		head, err = getNetworkAclHeadInTx(ctx, tx, networkId)
		server.Raise(err)
	}
	sidecarIds := []server.Id{}
	if server.SidecarMg1Linked() {
		result, err := tx.Query(
			ctx,
			`SELECT sidecar_id FROM sidecar_identity WHERE network_id = $1 ORDER BY sidecar_id`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var sidecarId server.Id
				server.Raise(result.Scan(&sidecarId))
				sidecarIds = append(sidecarIds, sidecarId)
			}
		})
	}
	if head == nil && len(sidecarIds) == 0 {
		return nil
	}
	store := &NetworkHostedDeleteArgs{Stage: NetworkHostedDeleteStageStore, NetworkId: networkId}
	if head != nil {
		store.HeadVersion = head.Version
	}
	requests := []*sidecar.TaskRequest{store.Request(now, settings.RunMaxTime)}
	pageCount := max(settings.SidecarPageCount, 1)
	for page := 0; page*pageCount < len(sidecarIds); page += 1 {
		args := &NetworkHostedDeleteArgs{
			Stage:      NetworkHostedDeleteStageSidecars,
			NetworkId:  networkId,
			Page:       page,
			SidecarIds: sidecarIds[page*pageCount : min((page+1)*pageCount, len(sidecarIds))],
		}
		requests = append(requests, args.Request(now.Add(settings.SidecarsAfter), settings.RunMaxTime))
	}
	return requests
}

// The store's log ends before the version the network's head had at its deletion: it lost entries that may name repos,
// so nothing is taken by what is left of it.
var ErrNetworkHostedDeleteLogShort = errors.New("the deleted network's log ends before its head")

// The repos a deleted network's hosted log names, held to the head it had (sequencer.RestoreRepoIds's read), false when
// the store holds no log for it.
func NetworkHostedDeleteRepoIds(ctx context.Context, sequencer *ConfigLogSequencer, networkId server.Id, headVersion uint64) (repoIds []sidecar.Id, found bool, returnErr error) {
	err := sequencer.withFreshLog(ctx, networkId, func(log *sidecar.ConfigLog) error {
		if log == nil {
			return nil
		}
		if tip := log.State().Pin().GetVersion(); tip < headVersion {
			return fmt.Errorf("%w: at %d under %d", ErrNetworkHostedDeleteLogShort, tip, headVersion)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return sequencer.RestoreRepoIds(ctx, networkId)
}
