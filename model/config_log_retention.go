package model

// §7.9's retention row at api: each network's entries are kept from the
// retention point, min(the previous base, the newest base's folded_through +
// 1), on for the network's life; older entries, and the rows no retained base
// names, are deleted 30 days after the newer base, a pass's work bounded and
// every pass resumable, since a pass only deletes what is past the point and a
// later pass finds what an earlier left.
//
//	point    the newest base at least KeepAfterNewerBase old decides: its
//	         retention point, from its own folded_through and the base before
//	         it; the first base keeps everything (folded_through 0)
//	entries  proj/<network_id>/<n>/_ for 0 < n below the point; entry 0, the
//	         Signed Genesis, is kept for the network's life
//	rows     projrows/<network_id>/<sha256>/_ objects no base at or past the
//	         point names, once they are KeepAfterNewerBase old, so a base's rows
//	         written ahead of its entry are never taken
//
// The bases come from the sequencer's verifier, which loads every entry the
// store holds, so a pass in a process with no sequencer deletes nothing. A pass
// runs through the worker's sequencer, taskworker's, whose first cluster user
// deletes, and through api's only where the process holds no worker's
// (CurrentWorkerConfigLogSequencer): api's user deletes nothing (§19.4's api
// row as xops' policy-api.json.j2 renders it), so there each DELETE is
// refused and the entries stay.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Tunables of retention.
type ConfigLogRetentionSettings struct {
	// Whether a pass deletes at all. Off until every reader checks a log that
	// starts at a base through the records of its config head: the chain from
	// the Genesis to the first kept entry, and those records' statements
	// replayed, so that the base's signer could sign there and its rows hold
	// what the log gives. Before that a new device takes the first base it is
	// served as it finds it, so a base signed by a removed device's key could
	// show it members and roles the log never gave. Turn it on only when the
	// check is in every released app, ur, the daemon and api.
	// A log adopted again after a site loss (config_log_reseed.go) can start at
	// a base with this off as well, and needs the same check.
	Enabled bool
	// How long the entries a newer base retires stay: 30 days (§7.9), so a
	// device that started at the previous base still finds them.
	KeepAfterNewerBase time.Duration
	// The most objects one network's pass deletes; the next pass goes on.
	DeleteMaxCount int
	// The most networks one pass looks at; the next starts after the last.
	NetworkMaxCount int
	// The page one List asks for.
	ListPageCount int
}

func DefaultConfigLogRetentionSettings() *ConfigLogRetentionSettings {
	return &ConfigLogRetentionSettings{
		KeepAfterNewerBase: 30 * 24 * time.Hour,
		DeleteMaxCount:     1000,
		NetworkMaxCount:    100,
		ListPageCount:      500,
	}
}

// The retention point bases set at nowMs: the newest base at least keep old
// sets it from its folded_through and the base before it, else nothing is
// retired and the point is 1. bases are in position order.
func configLogRetentionPoint(bases []*configLogBaseInfo, nowMs int64, keep time.Duration) uint64 {
	for i := len(bases) - 1; 0 <= i; i -= 1 {
		if nowMs-bases[i].timeMs < keep.Milliseconds() {
			continue
		}
		point := bases[i].foldedThrough + 1
		if 0 < i {
			point = min(point, bases[i-1].n)
		}
		return max(point, 1)
	}
	return 1
}

// The rows the bases at or past point name.
func configLogRetainedRows(bases []*configLogBaseInfo, point uint64) map[string]bool {
	retained := map[string]bool{}
	for _, base := range bases {
		if point <= base.n {
			retained[string(base.rowsSha256)] = true
		}
	}
	return retained
}

// What one network's pass did.
type ConfigLogRetentionNetworkResult struct {
	Point        uint64
	DeletedCount int
	// it stopped at DeleteMaxCount, with more past the point
	More bool
}

// One network's pass at now: the entries below its retention point and the
// rows no retained base names, at most DeleteMaxCount objects. With settings
// not enabled it retires nothing.
func (self *ConfigLogSequencer) RetainNetwork(ctx context.Context, networkId server.Id, now time.Time, settings *ConfigLogRetentionSettings) (*ConfigLogRetentionNetworkResult, error) {
	if !settings.Enabled {
		return &ConfigLogRetentionNetworkResult{Point: 1}, nil
	}
	// the bases the store holds, read through the core, which verifies the log
	// first: a pass deletes nothing of a log that does not verify
	if _, err := self.CaughtUpState(ctx, networkId); err != nil {
		return nil, err
	}
	var bases []*configLogBaseInfo
	if err := self.withSide(ctx, networkId, func(side *configLogSide) error {
		bases = append([]*configLogBaseInfo{}, side.bases...)
		return nil
	}); err != nil {
		return nil, err
	}
	if len(bases) == 0 {
		return &ConfigLogRetentionNetworkResult{Point: 1}, nil
	}
	point := configLogRetentionPoint(bases, now.UnixMilli(), settings.KeepAfterNewerBase)
	return retainConfigLogBelow(ctx, self.spend, sidecar.Id(networkId), point, configLogRetainedRows(bases, point), now, settings)
}

// Deletes the network's entries below point, entry 0 never, and then its rows
// that retained does not name and that are KeepAfterNewerBase old, at most
// DeleteMaxCount objects, on spend's cluster. A point of 1 deletes nothing.
// Each DELETE is P0 of kind log (QD-084), spent at §11.13's delete row once
// the store shows it took effect (api_write_spend.go): the LIST that found the
// object is the read before it, and one whose outcome was unknown HEADs the
// key again, gone counting as deleted.
func retainConfigLogBelow(
	ctx context.Context,
	spend *apiWriteSpend,
	networkId sidecar.Id,
	point uint64,
	retained map[string]bool,
	now time.Time,
	settings *ConfigLogRetentionSettings,
) (*ConfigLogRetentionNetworkResult, error) {
	result := &ConfigLogRetentionNetworkResult{Point: point}
	if point <= 1 {
		return result, nil
	}
	cluster := spend.cluster
	deleteListed := func(info *sidecar.BlobInfo) error {
		return spend.deleteObject(ctx, info.Key, info.Etag, func() (bool, []byte, string, error) {
			held, err := cluster.Head(ctx, info.Key)
			if errors.Is(err, sidecar.ErrBlobNotFound) {
				return false, nil, "", nil
			}
			if err != nil {
				return false, nil, "", err
			}
			return true, nil, held.Etag, nil
		})
	}
	startAfter := sidecar.ConfigEntryKey(networkId, 0)
	for {
		infos, more, err := cluster.List(ctx, sidecar.ConfigEntryKeyPrefix(networkId), startAfter, settings.ListPageCount)
		if err != nil {
			return nil, err
		}
		stop := !more || len(infos) == 0
		for _, info := range infos {
			startAfter = info.Key
			n, ok := sidecar.ParseConfigEntryKey(networkId, info.Key)
			if !ok || n == 0 {
				continue
			}
			if point <= n {
				stop = true
				break
			}
			if settings.DeleteMaxCount <= result.DeletedCount {
				result.More = true
				return result, nil
			}
			if err := deleteListed(info); err != nil {
				return nil, err
			}
			result.DeletedCount += 1
		}
		if stop {
			break
		}
	}

	// the rows no retained base names, once old enough that no append can be
	// writing them ahead of its entry
	startAfter = ""
	for {
		infos, more, err := cluster.List(ctx, configLogRowsKeyPrefix(networkId), startAfter, settings.ListPageCount)
		if err != nil {
			return nil, err
		}
		for _, info := range infos {
			startAfter = info.Key
			rowsSha256, ok := configLogParseRowsKey(networkId, info.Key)
			if !ok || retained[string(rowsSha256)] || now.Sub(info.LastModified) < settings.KeepAfterNewerBase {
				continue
			}
			if settings.DeleteMaxCount <= result.DeletedCount {
				result.More = true
				return result, nil
			}
			if err := deleteListed(info); err != nil {
				return nil, err
			}
			result.DeletedCount += 1
		}
		if !more || len(infos) == 0 {
			return result, nil
		}
	}
}

// projrows/<network_id>/, the prefix of the network's rows (sidecar.ConfigRowsKey).
func configLogRowsKeyPrefix(networkId sidecar.Id) string {
	return "projrows/" + networkId.String() + "/"
}

// The rows_sha256 a projrows key of the network names, false for another key.
func configLogParseRowsKey(networkId sidecar.Id, key string) ([]byte, bool) {
	rest, found := strings.CutPrefix(key, configLogRowsKeyPrefix(networkId))
	if !found {
		return nil, false
	}
	hexText, found := strings.CutSuffix(rest, "/_")
	if !found {
		return nil, false
	}
	rowsSha256, err := hex.DecodeString(hexText)
	if err != nil || len(rowsSha256) != 32 || sidecar.ConfigRowsKey(networkId, rowsSha256) != key {
		return nil, false
	}
	return rowsSha256, true
}

// Where a retention pass stopped.
type ConfigLogRetentionResult struct {
	NetworkCount int `json:"network_count"`
	DeletedCount int `json:"deleted_count"`
	// set when the pass stopped short: the next starts after it
	AfterNetworkId *server.Id `json:"after_network_id,omitempty"`
}

// The networks with a log, in id order after afterNetworkId, at most limit:
// network_acl_head's rows (MG2).
func configLogRetentionNetworks(ctx context.Context, afterNetworkId *server.Id, limit int) (networkIds []server.Id) {
	if !server.SidecarMg2Linked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		after := server.Id{}
		if afterNetworkId != nil {
			after = *afterNetworkId
		}
		result, err := conn.Query(
			ctx,
			`SELECT network_id FROM network_acl_head WHERE $1 < network_id ORDER BY network_id LIMIT $2`,
			after,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	return
}

// One retention pass at now through this process's worker sequencer, after
// afterNetworkId: each network's entries and rows past its retention point. A
// process with no sequencer deletes nothing and answers its error. With settings
// not enabled no network is looked at.
func RetainConfigLogs(ctx context.Context, now time.Time, afterNetworkId *server.Id, settings *ConfigLogRetentionSettings) (*ConfigLogRetentionResult, error) {
	if !settings.Enabled {
		return &ConfigLogRetentionResult{}, nil
	}
	sequencer, err := CurrentWorkerConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	result := &ConfigLogRetentionResult{}
	networkIds := configLogRetentionNetworks(ctx, afterNetworkId, settings.NetworkMaxCount)
	var retainErr error
	for _, networkId := range networkIds {
		networkResult, err := sequencer.RetainNetwork(ctx, networkId, now, settings)
		if err != nil {
			retainErr = errors.Join(retainErr, fmt.Errorf("%s: %w", networkId, err))
			continue
		}
		result.NetworkCount += 1
		result.DeletedCount += networkResult.DeletedCount
	}
	if len(networkIds) == settings.NetworkMaxCount {
		last := networkIds[len(networkIds)-1]
		result.AfterNetworkId = &last
	}
	return result, retainErr
}
