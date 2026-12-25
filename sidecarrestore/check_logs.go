package sidecarrestore

// Every hosted log replayed once, changing nothing: which of them a reader with this build's rules would refuse.
//
// A base claims what the log before it gives: the members and their roles, the devices, how many signatures a change of
// the admins takes. A reader holds each base to the log and stops for good at one that claims something else, and so
// does api, which then takes no more entries for that network (§7.9). A base from before api checked this may still be in
// a log. Nobody sees it until an app that checks meets it, and its network's apps then stop. So the logs are replayed
// once before the first Team goes live.
//
// The replay is api's own: it opens no config head, so what the head alone shows (the policy, the settings) is not
// judged here. A log whose first entries are gone starts at a base that is taken as found, so nothing shows whether that
// base is true: it is named and does not pass. The network's own devices may still hold the entries.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

var (
	// The check was built without its cluster.
	ErrCheckLogsDeps = errors.New("the check of the logs has no cluster")
	// The check asked the store to change something, which it never does.
	ErrCheckLogsWrite = errors.New("the check of the logs writes nothing")
)

// What the check runs on.
type CheckLogsDeps struct {
	// Where the logs are (§7.9). Only its reads are used.
	FirstCluster sidecar.BlobCluster
	// The replay's rules and limits, nil for api's.
	Settings *model.ConfigLogSettings
	// The most keys one LIST answers; not positive for the deletion survey's.
	ListPageCount int
}

// One log's replay.
type LogCheck struct {
	NetworkId server.Id
	// The first entry the store holds, 0 for a log of its genesis alone.
	From uint64
	// The last entry the replay reached; 0 where it did not reach the end.
	Tip uint64
	// Where the rules stop the log, nil for nowhere.
	Refused *sidecar.ConfigForkError
	// Why the log did not read, nil when it did.
	Err error
}

// Whether the log stops at a feature this build lacks, which a newer build judges, rather than at a refusal.
func (self *LogCheck) Held() bool {
	return self.Refused.Held()
}

// Whether the log replayed to its end.
func (self *LogCheck) Passed() bool {
	return self.Refused == nil && self.Err == nil
}

// What the replays came to.
type LogsCheck struct {
	// The logs on the first cluster.
	LogCount int
	// Those whose account is gone, which are not replayed.
	GoneCount int
	// Those replayed to their end from their first entry.
	WholeCount int
	// Those replayed to their end from a later base, and the rest, in key order.
	Cut     []*LogCheck
	Refused []*LogCheck
	Held    []*LogCheck
	Unread  []*LogCheck
}

// The logs of accounts that exist which this check doesn't vouch for.
func (self *LogsCheck) OpenCount() int {
	return len(self.Cut) + len(self.Refused) + len(self.Held) + len(self.Unread)
}

// How many logs were looked at.
func (self *LogsCheck) checkedCount() int {
	return self.GoneCount + self.WholeCount + self.OpenCount()
}

// Replays every hosted log of an account that exists, one after another. An error means that not every log was looked
// at, and comes with what was.
func CheckLogs(ctx context.Context, deps *CheckLogsDeps) (*LogsCheck, error) {
	if deps == nil || deps.FirstCluster == nil {
		return nil, ErrCheckLogsDeps
	}
	cluster := &readOnlyCluster{cluster: deps.FirstCluster}
	pageCount := deps.ListPageCount
	if pageCount <= 0 {
		pageCount = DefaultDeletedNetworkStorageJobSettings().ListPageCount
	}
	networkIds, err := listLogNetworks(ctx, cluster, pageCount)
	if err != nil {
		return nil, fmt.Errorf("the logs on the first cluster: %w", err)
	}
	records, err := model.GetDeletedNetworkRecords(ctx, networkIds)
	if err != nil {
		return nil, err
	}
	sequencer := model.NewConfigLogSequencer(cluster, deps.Settings, nil)
	checked := &LogsCheck{LogCount: len(networkIds)}
	for _, record := range records {
		if !record.Exists {
			checked.GoneCount += 1
			continue
		}
		check := checkLog(ctx, cluster, sequencer, record.NetworkId)
		if err := ctx.Err(); err != nil {
			// what this log came to is the end of the run's, not the log's
			return checked, fmt.Errorf("%d of %d logs were looked at: %w", checked.checkedCount(), checked.LogCount, err)
		}
		switch {
		case check.Held():
			checked.Held = append(checked.Held, check)
		case check.Refused != nil:
			checked.Refused = append(checked.Refused, check)
		case check.Err != nil:
			checked.Unread = append(checked.Unread, check)
		case 1 < check.From:
			checked.Cut = append(checked.Cut, check)
		default:
			checked.WholeCount += 1
		}
	}
	return checked, nil
}

// Replays one network's log.
func checkLog(ctx context.Context, cluster sidecar.BlobCluster, sequencer *model.ConfigLogSequencer, networkId server.Id) *LogCheck {
	check := &LogCheck{NetworkId: networkId}
	// the first entry after the genesis, which entry 0 holds
	first, _, err := cluster.List(ctx, sidecar.ConfigEntryKeyPrefix(sidecar.Id(networkId)), sidecar.ConfigEntryKey(sidecar.Id(networkId), 0), 1)
	if err != nil {
		check.Err = err
		return check
	}
	if 0 < len(first) {
		from, ok := sidecar.ParseConfigEntryKey(sidecar.Id(networkId), first[0].Key)
		if !ok {
			check.Err = errors.New("the log holds an object that is no entry's")
			return check
		}
		check.From = from
	}
	err = sequencer.ReplayStored(ctx, networkId, func(log *sidecar.ConfigLog) error {
		if log == nil {
			return errors.New("the log is gone since it was listed")
		}
		// a log that waits for its next base to confirm it answers so here, and applies on
		check.Tip, check.Refused = log.Pin().GetVersion(), log.Fork()
		return nil
	})
	if err != nil && !errors.As(err, &check.Refused) {
		check.Err = err
	}
	return check
}

// A cluster that is only read: each write is refused before it reaches the store. It names every method, so one that is
// added to the interface is decided here too.
type readOnlyCluster struct {
	cluster sidecar.BlobCluster
}

func (self *readOnlyCluster) ClusterId() string {
	return self.cluster.ClusterId()
}

func (self *readOnlyCluster) RequestTimeout() time.Duration {
	return self.cluster.RequestTimeout()
}

func (self *readOnlyCluster) SettlePassed() bool {
	return self.cluster.SettlePassed()
}

func (self *readOnlyCluster) Get(ctx context.Context, key string) (*sidecar.BlobObject, error) {
	return self.cluster.Get(ctx, key)
}

func (self *readOnlyCluster) GetRange(ctx context.Context, key string, offset int64, byteCount int64) (*sidecar.BlobObject, error) {
	return self.cluster.GetRange(ctx, key, offset, byteCount)
}

func (self *readOnlyCluster) Head(ctx context.Context, key string) (*sidecar.BlobInfo, error) {
	return self.cluster.Head(ctx, key)
}

func (self *readOnlyCluster) List(ctx context.Context, keyPrefix string, startAfter string, limit int) ([]*sidecar.BlobInfo, bool, error) {
	return self.cluster.List(ctx, keyPrefix, startAfter, limit)
}

func (self *readOnlyCluster) PutIfNoneMatch(ctx context.Context, key string, body []byte, options *sidecar.BlobPutOptions) (string, error) {
	return "", ErrCheckLogsWrite
}

func (self *readOnlyCluster) PutIfMatch(ctx context.Context, key string, etag string, body []byte, options *sidecar.BlobPutOptions) (string, error) {
	return "", ErrCheckLogsWrite
}

func (self *readOnlyCluster) PutStream(ctx context.Context, key string, body io.Reader, byteCount int64, checksumSha256 []byte) (string, error) {
	return "", ErrCheckLogsWrite
}

func (self *readOnlyCluster) Delete(ctx context.Context, key string) error {
	return ErrCheckLogsWrite
}
