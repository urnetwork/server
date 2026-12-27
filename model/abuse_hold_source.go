package model

import (
	"bytes"
	"context"
	"strconv"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
)

// Only the leases of the network's repos are read. A missing hash means no
// fields existed. A missing or inconsistent projection, failed object read or
// unavailable Redis is a failed snapshot.
type abuseHoldSource struct {
	host      *sidecar.ServiceHost
	leaseLife time.Duration
}

func NewAbuseHoldSoftStateSource(host *sidecar.ServiceHost, settings *evsservice.EvsSettings) AbuseHoldSoftStateSource {
	if settings == nil {
		settings = evsservice.DefaultEvsSettings()
	}
	return &abuseHoldSource{host: host, leaseLife: settings.LeaseLife}
}

func (s *abuseHoldSource) NetworkRepoIds(ctx context.Context, tx server.PgTx, networkId server.Id, at time.Time) ([]server.Id, error) {
	head, err := getNetworkAclHeadIn(ctx, tx, networkId)
	if err != nil {
		return nil, err
	}
	if head == nil {
		// a network that keeps its own storage has nothing hosted to snapshot
		if networkKeepsOwnStorageWithQuery(ctx, tx, networkId) {
			held, err := readHeldHostedCopiesIn(ctx, tx, networkId, at)
			if err != nil || held {
				return nil, ErrHoldPlacementSnapshotUnavailable
			}
			return nil, nil
		}
	}
	if s.host == nil || s.host.Blobs == nil {
		return nil, ErrHoldPlacementSnapshotUnavailable
	}
	cluster, err := s.host.Blobs.FirstCluster()
	if err != nil {
		return nil, err
	}
	// A placement does not reuse a process's cached projection. Verify the
	// retained chain afresh and require the pin Postgres records for it.
	sequencer := NewConfigLogSequencer(cluster, nil, nil)
	state, err := sequencer.CaughtUpState(ctx, networkId)
	if err != nil {
		return nil, err
	}
	if state == nil {
		if head != nil {
			return nil, ErrHoldPlacementSnapshotUnavailable
		}
		positions, _, err := sequencer.listPositions(ctx, networkId, 0, 1)
		if err != nil {
			return nil, err
		}
		if len(positions) != 0 {
			return nil, ErrHoldPlacementSnapshotUnavailable
		}
		return nil, nil
	}
	pin := state.Pin()
	if state.NetworkId() != sidecar.Id(networkId) || head == nil || head.Version != pin.GetVersion() || !bytes.Equal(head.Chain, pin.GetChain()) {
		return nil, ErrHoldPlacementSnapshotUnavailable
	}
	view, err := state.Acl()
	if err != nil {
		return nil, err
	}
	var repos []server.Id
	for _, id := range view.RepoIds() {
		repos = append(repos, server.Id(id))
	}
	return repos, nil
}

func (s *abuseHoldSource) RepoSoftState(ctx context.Context, id server.Id, at time.Time) ([]*AbuseHoldSoftStateKey, error) {
	if s.host == nil || s.host.Redis == nil {
		return nil, ErrHoldPlacementSnapshotUnavailable
	}
	key := evsservice.LeaseKey(sidecar.Id(id))
	fields, err := s.host.Redis.HashGetAll(ctx, key)
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		return nil, nil
	}
	entry := &AbuseHoldSoftStateKey{Key: key, Fields: make(map[string]string, len(fields))}
	for field, value := range fields {
		if !at.IsZero() && !s.leaseExistedAt(string(value), at) {
			return nil, ErrHoldPlacementSnapshotUnavailable
		}
		entry.Fields[field] = string(value)
	}
	return []*AbuseHoldSoftStateKey{entry}, nil
}

// EVS stores the seven-day expiry on each write. An overwrite after the placement cut makes the previous value
// unknowable.
func (s *abuseHoldSource) leaseExistedAt(value string, at time.Time) bool {
	ms, err := strconv.ParseInt(value, 10, 64)
	if err != nil || ms <= 0 {
		return false
	}
	return !time.UnixMilli(ms).Add(-s.leaseLife).After(at)
}
