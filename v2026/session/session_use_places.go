// A session's last use loses the place a release before kept with it (owner,
// 2026-12-10: a client that does not provide keeps no location; owner
// decision 27, 2026-12-11). Until 2026-12-11 each use kept the city, region,
// country and country code of its address in Redis
// ({ns_<network_id>}u:<session_id>, SessionLastUsed) until the session's next
// use, a minute or more later, or its accept time, up to about 90 days on
// (the token's 30 days and SessionGrace). The uses are rewritten with the four
// empty, their time, device and expiry as they were:
//
//   - `bringyourctl db replace-kept-places` scans every master to the end,
//     after the deploy (ReplaceKeptSessionUsePlaces);
//   - the hourly extender sweep does the same once, from 48 hours after the
//     migrations, when no service of the release before, which keeps the
//     place, may run: a bounded slice a run, which the next run resumes
//     (ReplaceKeptSessionUsePlacesAfterTheMigration).
//
// The scan reads one master at a time, a page of SCAN at a time, with a pause
// after each page, so a master serves it beside its traffic as a few small
// commands a second.
package session

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The keys every network keeps its uses in: SessionKey(networkId,
// "u:"+sessionId).
const sessionUsePlacesMatch = "{ns_*}u:*"

// Rewrites one use with its place empty and its expiry kept: 1 when it
// rewrote it, 0 for a key that is gone, holds no use, or keeps no place.
const sessionUseWithoutPlaceLua = `
local value=redis.call('GET',KEYS[1])
if not value then return 0 end
local ok,use=pcall(cjson.decode,value)
if not ok or type(use)~='table' or use.unix_time==nil then return 0 end
local kept=false
for _,name in ipairs({'city','region','country','country_code'}) do
	local place=use[name]
	if place~=nil and place~='' then kept=true end
	use[name]=''
end
if not kept then return 0 end
redis.call('SET',KEYS[1],cjson.encode(use),'KEEPTTL')
return 1
`

// The job's progress, one hash: a field per master's address, "<run id>
// <cursor>" while its scan goes on and "<run id> done" once it is done, and
// sessionUsePlacesDoneField once every master is.
const sessionUsePlacesStateKey = "{kept_places}session_uses"

const sessionUsePlacesDoneField = "done"

const sessionUsePlacesNodeDone = "done"

// SessionUsePlacesSettings pace the scan.
type SessionUsePlacesSettings struct {
	// how many keys one SCAN of a master reads (its COUNT)
	ScanCount int64
	// the pause after each page
	PagePause time.Duration
	// how long one run of the job scans before it saves where it stopped;
	// the command scans to the end
	RunBudget time.Duration
}

// A page of 1,000 keys, then 20 ms: a master serves a SCAN of about a
// millisecond and the pipelined rewrites of the uses in its page, at most
// about 50 pages a second, one master at a time. A run of the job scans for
// 30 seconds, about 1.5M keys, a quarter of the sweep's task time
// (task.DefaultMaxTime).
func DefaultSessionUsePlacesSettings() *SessionUsePlacesSettings {
	return &SessionUsePlacesSettings{
		ScanCount: 1000,
		PagePause: 20 * time.Millisecond,
		RunBudget: 30 * time.Second,
	}
}

// One master the scan reads.
type sessionUsePlacesNode struct {
	addr   string
	client *redis.Client
}

// The masters of the cluster in address order, or the one server of a single
// node.
func sessionUsePlacesNodes(ctx context.Context, r server.RedisClient) ([]*sessionUsePlacesNode, error) {
	switch client := r.(type) {
	case *redis.ClusterClient:
		// ForEachMaster runs its callback concurrently, one goroutine per
		// master
		var stateLock sync.Mutex
		nodes := []*sessionUsePlacesNode{}
		err := client.ForEachMaster(ctx, func(ctx context.Context, node *redis.Client) error {
			stateLock.Lock()
			defer stateLock.Unlock()
			nodes = append(nodes, &sessionUsePlacesNode{addr: node.Options().Addr, client: node})
			return nil
		})
		if err != nil {
			return nil, err
		}
		slices.SortFunc(nodes, func(a *sessionUsePlacesNode, b *sessionUsePlacesNode) int {
			return strings.Compare(a.addr, b.addr)
		})
		return nodes, nil
	case *redis.Client:
		return []*sessionUsePlacesNode{{addr: client.Options().Addr, client: client}}, nil
	default:
		return nil, fmt.Errorf("no masters to scan in a %T", r)
	}
}

// The run id of a master's process. A SCAN cursor holds a place in the hash
// table of the process that returned it, whose hash seed is the process's
// own, so a cursor saved before a restart or a failover reads nothing in
// order: the master is scanned again from its start.
func sessionUsePlacesRunId(ctx context.Context, node *sessionUsePlacesNode) (string, error) {
	info, err := node.client.Info(ctx, "server").Result()
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(info, "\n") {
		if runId, ok := strings.CutPrefix(strings.TrimSpace(line), "run_id:"); ok && runId != "" {
			return runId, nil
		}
	}
	return "", fmt.Errorf("no run id in the server info of %s", node.addr)
}

// Scans one master from cursor until its end or, for a non-zero deadline,
// until the deadline passes after a page. Each page's uses are rewritten
// without their place in one pipeline, through r, which routes each to its
// slot's master; then the scan pauses. Returns the cursor to resume at, 0 at
// the master's end, and how many uses it rewrote. After an error the cursor
// is the page's own, so a resumed scan reads the page again.
func replaceSessionUsePlacesOnNode(
	ctx context.Context,
	r server.RedisClient,
	node *sessionUsePlacesNode,
	cursor uint64,
	deadline time.Time,
	settings *SessionUsePlacesSettings,
) (nextCursor uint64, replacedCount int64, returnErr error) {
	for {
		keys, next, err := node.client.ScanType(ctx, cursor, sessionUsePlacesMatch, settings.ScanCount, "string").Result()
		if err != nil {
			return cursor, replacedCount, err
		}
		if 0 < len(keys) {
			rewrites := make([]*redis.Cmd, len(keys))
			_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for i, key := range keys {
					rewrites[i] = pipe.Eval(ctx, sessionUseWithoutPlaceLua, []string{key})
				}
				return nil
			})
			if err != nil {
				return cursor, replacedCount, err
			}
			for _, rewrite := range rewrites {
				if rewritten, err := rewrite.Int64(); err == nil && rewritten == 1 {
					replacedCount += 1
				}
			}
		}
		cursor = next
		if cursor == 0 {
			return 0, replacedCount, nil
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return cursor, replacedCount, nil
		}
		select {
		case <-ctx.Done():
			return cursor, replacedCount, ctx.Err()
		case <-time.After(settings.PagePause):
		}
	}
}

// ReplaceKeptSessionUsePlaces rewrites every session use a release before
// kept with its place: its city, region, country and country code become
// empty, and its time, its device and its expiry stay. Every master is
// scanned to its end, paced by the settings. Idempotent: a use that keeps no
// place is left as it is, as is one this release writes during the scan.
// Returns how many uses it rewrote.
func ReplaceKeptSessionUsePlaces(ctx context.Context, settings *SessionUsePlacesSettings) (replacedCount int64, returnErr error) {
	server.Redis(ctx, func(r server.RedisClient) {
		nodes, err := sessionUsePlacesNodes(ctx, r)
		if err != nil {
			returnErr = err
			return
		}
		for _, node := range nodes {
			_, nodeCount, err := replaceSessionUsePlacesOnNode(ctx, r, node, 0, time.Time{}, settings)
			replacedCount += nodeCount
			if err != nil {
				returnErr = err
				return
			}
		}
	})
	if 0 < replacedCount {
		glog.Infof("[session]removed the places of %d session uses\n", replacedCount)
	}
	return
}

// ReplaceKeptSessionUsePlacesAfterTheMigration is the job's run of the scan:
// nothing while the release before, which keeps a use's place, may still run
// (server.ReleaseBeforeMayRun of this release's first migration, the mail
// policy's outcomes), and nothing once a run finished every master. Otherwise
// it scans the masters in address order, each from where the run before
// stopped, until settings.RunBudget is spent after a page, and saves where it
// stopped. A master whose process changed since (a restart, a failover) is
// scanned again from its start, as is a master the runs before never saw.
// Returns how many uses it rewrote.
func ReplaceKeptSessionUsePlacesAfterTheMigration(ctx context.Context, settings *SessionUsePlacesSettings) (replacedCount int64, returnErr error) {
	if server.ReleaseBeforeMayRun(ctx, server.MailPolicyOutcomesSchemaVersion()) {
		return 0, nil
	}
	deadline := time.Now().Add(settings.RunBudget)
	finished := false
	server.Redis(ctx, func(r server.RedisClient) {
		state, err := r.HGetAll(ctx, sessionUsePlacesStateKey).Result()
		if err != nil {
			returnErr = err
			return
		}
		if state[sessionUsePlacesDoneField] != "" {
			return
		}
		nodes, err := sessionUsePlacesNodes(ctx, r)
		if err != nil {
			returnErr = err
			return
		}
		// a run scans at least one page, however small its budget
		scanned := false
		for _, node := range nodes {
			runId, err := sessionUsePlacesRunId(ctx, node)
			if err != nil {
				returnErr = err
				return
			}
			cursor := uint64(0)
			if savedRunId, saved, ok := strings.Cut(state[node.addr], " "); ok && savedRunId == runId {
				if saved == sessionUsePlacesNodeDone {
					continue
				}
				if savedCursor, err := strconv.ParseUint(saved, 10, 64); err == nil {
					cursor = savedCursor
				}
			}
			if scanned && !time.Now().Before(deadline) {
				// the next run goes on from here
				return
			}
			scanned = true
			next, nodeCount, scanErr := replaceSessionUsePlacesOnNode(ctx, r, node, cursor, deadline, settings)
			replacedCount += nodeCount
			progress := sessionUsePlacesNodeDone
			if next != 0 {
				progress = strconv.FormatUint(next, 10)
			}
			// saved after an error too: the cursor is the failed page's
			if err := r.HSet(ctx, sessionUsePlacesStateKey, node.addr, runId+" "+progress).Err(); err != nil && scanErr == nil {
				scanErr = err
			}
			if scanErr != nil {
				returnErr = scanErr
				return
			}
			if next != 0 {
				return
			}
		}
		if err := r.HSet(ctx, sessionUsePlacesStateKey, sessionUsePlacesDoneField, server.NowUtc().Format(time.RFC3339)).Err(); err != nil {
			returnErr = err
			return
		}
		finished = true
	})
	if 0 < replacedCount || finished {
		glog.Infof("[session]removed the places of %d session uses; every master done: %t\n", replacedCount, finished)
	}
	return
}
