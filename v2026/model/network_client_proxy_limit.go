package model

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The hosted proxy limits (owner, 2026-11-05; on 2026-11-24 the free cap
// lowered to 1, and Pro to 20 with Pro (Founder)). Every network has two:
//   - a cap on its active hosted proxies: free 1, Pro 20, Pro (Founder) the
//     cap it kept at the cutoff, 1000 (network_founder_model.go), or its Embed
//     plan row's limit when it has one (bringyourctl network client-limit);
//   - a rate on its hosted proxy creates: free 5, Pro 20 a minute, counted in
//     one redis key per network and minute.
//
// Both apply to every hosted proxy create, top-level or derived, and always:
// they do not wait for enforce_concurrent_clients, which turns the rest of the
// client limits on with the app release. Only a new proxy is refused. A
// network's existing proxies keep working, those over a lowered cap too, and
// the network creates again once it holds fewer than its cap. A create counts
// the network's proxies before it writes anything, and once its own proxy is
// written counts the others again under the network's cap lock
// (lockNetworkProxyClientLimitInTx), so creates at the same time cannot each
// find the same room.
//
// Why: on 2026-11-04/05 the two proxy hosts ran at 99.6% CPU with 91,000
// installed hosted devices. Every live hosted proxy is a device on a proxy
// host that keeps finding providers and reserving contracts. One network held
// 123,295 active hosted proxies; another created about 17,000 an hour and
// removed them within minutes, so a cap on active proxies alone never refused
// it.
//
// Free is 1 since 2026-11-24 (owner: free plan, 1 hosted proxy per network;
// block new creates only). It was 5 while the browser extensions created 5
// hosted proxies per connect as an ordered failover list (MULTI_IP_POOL_SIZE
// in src/utils/connection-manager.ts); the extension now keeps one hosted
// proxy per install, and an older one connects with the proxies it gets.
// Lowering the cap removes nothing: a free network that holds more than 1
// keeps every one of them working, and is refused a new one until it holds
// none. The free tier's pro.yml concurrent_clients (2) is the dark device
// limit and is not used here.
//
// Pro is 20 for networks that became Pro after the Founder cutoff (owner,
// 2026-11-24). The networks that paid for Pro in the 30 days before the
// cutoff, and those in a trial then once it converts, keep the 1000 of that
// day as Pro (Founder); their row holds the cap (server
// network_founder_schema.go). Lowering the cap removes nothing: a network
// over it keeps every proxy working and is refused a new one until it holds
// fewer.
//
// Team (sidecar DESIGN.md §20) is not built: 20 per active seat, pooled per
// network, decided here beside Pro once the tier lookup and the seat count
// exist (network_founder_model.go).
//
// Variables only so tests can change them; 0 or less means no limit.
var (
	freeProxyClientLimit = 1
	proProxyClientLimit  = 20

	freeProxyClientCreatesPerMinute = 5
	proProxyClientCreatesPerMinute  = 20
)

// proxyClientLimitFor is the most active hosted proxies a network may hold: its
// Embed plan row's limit when it has one (networkClientLimitOverride),
// otherwise its plan's cap. A Pro network that holds Pro (Founder) passes the
// cap it kept as founderLimit (0 when it holds none), and gets it, or the Pro
// cap when that is higher. With no Pro cap (0 or less, a test's lift) a Founder
// has none either.
func proxyClientLimitFor(isPro bool, founderLimit int, overrideLimit int, override bool) int {
	if override {
		return overrideLimit
	}
	if isPro {
		if 0 < founderLimit && 0 < proProxyClientLimit {
			return max(founderLimit, proProxyClientLimit)
		}
		return proProxyClientLimit
	}
	return freeProxyClientLimit
}

// proxyClientLimitReached reports whether a network with `activeCount` active
// hosted proxies has no room for one more under `limit`. A limit of 0 or less
// never refuses.
func proxyClientLimitReached(limit int, activeCount int) bool {
	if limit <= 0 {
		return false
	}
	return limit <= activeCount
}

// proxyClientCountBound is how many active proxies the count needs to find to
// decide `limit`: the limit itself, since proxyClientLimitReached only asks
// whether the count reaches it. Counting one more (the first release counted to
// limit+1) only makes a network that holds exactly its limit walk further.
func proxyClientCountBound(limit int) int {
	return limit
}

// proxyClientLimitScanBudget is the most clients each of the count's two walks
// visits on a proxy create (countNetworkActiveProxyClientsInTx).
//
// The count runs inside the auth-client transaction. Walking every active client
// cost one network with 324,000 active clients, few of them proxies, about 0.4 s
// warm and 3.6 s cold on Main (2026-11-05), on every proxy it tried to create.
// With the budget a create costs at most twice this many index entries and as
// many proxy_client probes.
//
// Beyond the budget the count can undercount, so the limit fails open. That
// happens only to a network with more top-level active clients than the budget,
// or one whose derived proxies are all older than its newest budget's worth of
// active clients. The trade is taken because the networks the limit is for hold
// recent proxies. One that churns them (creates and removes thousands an hour)
// holds only proxies younger than its other clients. One that is made mostly of
// proxies fills either window with them. Either way a window sees the limit
// long before the budget runs out.
var proxyClientLimitScanBudget = 50_000

// Testing_SetProxyClientLimitScanBudget sets the scan budget and returns a
// function that restores it. Tests that use it must not run in parallel.
func Testing_SetProxyClientLimitScanBudget(budget int) func() {
	prev := proxyClientLimitScanBudget
	proxyClientLimitScanBudget = budget
	return func() {
		proxyClientLimitScanBudget = prev
	}
}

// countNetworkActiveProxyClientsInTx counts the network's active hosted
// proxies, stopping at `bound`, since only the threshold matters. It takes the
// larger of two bounded walks. Each is a lower bound of the true count, so the
// larger never refuses a network that is under its limit.
//
//  1. Top-level proxies, created with the network token and no source client.
//     The walk reads network_client_network_id_top_level, a partial index of
//     active clients with no source_client_id. It skips the derived clients
//     that make up most of a proxy network's active clients: the window
//     identities its hosted devices mint. The index is keyed on network_id
//     alone, so it cannot order by client_id, and each entry costs one heap
//     fetch for its client_id. The count is exact while the network has at most
//     proxyClientLimitScanBudget top-level active clients.
//  2. Derived proxies, with a source client. A client token can create only
//     children of its own client (AUTHZ1.md), so every proxy an app creates is
//     derived, and a network token may pass a source_client_id too. The partial
//     index cannot see them, so this walk reads the network's newest
//     proxyClientLimitScanBudget active clients of either kind. It walks
//     network_client_network_id_active_client_id backward, index-only: client
//     ids are time ordered, so this is newest first.
//
// Each client a walk visits is looked up in proxy_client by its unique
// client_id. The lookup is a LATERAL ... LIMIT 1 subquery, which the planner
// cannot turn into a join, so it stays one index probe per client. A hash join
// would read all of proxy_client before returning a row.
//
// Both walks leave out excludeClientId. The recount under the cap lock passes
// the create's own client, whose rows its own transaction already sees; the
// first count passes the zero id, which no client has.
func countNetworkActiveProxyClientsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, bound int, excludeClientId server.Id) (count int) {
	count = countNetworkTopLevelProxyClientsInTx(ctx, tx, networkId, bound, excludeClientId)
	if bound <= count {
		return
	}
	return max(count, countNetworkRecentProxyClientsInTx(ctx, tx, networkId, bound, excludeClientId))
}

func countNetworkTopLevelProxyClientsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, bound int, excludeClientId server.Id) (count int) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT count(*) FROM (
				SELECT 1
				FROM (
					SELECT client_id
					FROM network_client
					WHERE network_id = $1 AND active = true AND source_client_id IS NULL AND client_id <> $4
					LIMIT $3
				) top_level
				CROSS JOIN LATERAL (
					SELECT 1
					FROM proxy_client
					WHERE proxy_client.client_id = top_level.client_id
					LIMIT 1
				) proxy
				LIMIT $2
			) top_level_proxies
		`,
		networkId,
		bound,
		proxyClientLimitScanBudget,
		excludeClientId,
	).Scan(&count))
	return
}

func countNetworkRecentProxyClientsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, bound int, excludeClientId server.Id) (count int) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT count(*) FROM (
				SELECT 1
				FROM (
					SELECT client_id
					FROM network_client
					WHERE network_id = $1 AND active = true AND client_id <> $4
					ORDER BY client_id DESC
					LIMIT $3
				) recent
				CROSS JOIN LATERAL (
					SELECT 1
					FROM proxy_client
					WHERE proxy_client.client_id = recent.client_id
					LIMIT 1
				) proxy
				LIMIT $2
			) recent_proxies
		`,
		networkId,
		bound,
		proxyClientLimitScanBudget,
		excludeClientId,
	).Scan(&count))
	return
}

// Holds the network's cap lock to the end of a hosted proxy create's
// transaction. A create counts the network's active proxies before it writes
// anything, and is refused there at the cap with nothing written. Creates at
// the same time could each find the same room in that count, and each insert
// (2026-12-11: free networks, cap 1, held 2 hosted proxies created in the same
// second). So once a create has written its proxy, it takes this lock and
// counts the network's other active proxies again, and is refused, rolling
// back what it wrote, when they already reach the cap. The creates of one
// network pass the recount one at a time, each once the one before it has
// committed or rolled back, so each sees every proxy created before it.
//
// A transaction advisory lock on the network's own key, taken only here. It is
// held only for the recount, the session's association, the mint and the
// commit; the rest of a create, and the refusals before it, run at the same
// time as the network's other creates.
//
// Lock order: a create takes it after all its other locks but two: its own new
// client row (the association) and, when the mint's Redis publication fails,
// its network's session outbox row. A create that waits here holds the shared
// session lifecycle lock, its prober shard row (FOR SHARE), unique-exit try
// locks, its own new rows, its source client (FOR KEY SHARE) and, when it
// rewrote the spec, its device row. A holder asks for none of those, and none
// of the writers that hold them in a conflicting mode (session revocation,
// prober drain, client removal, provide writes) takes this lock, so it adds no
// cycle. A wait is bounded by the transaction's lock timeout
// (server.PgLockTimeout), and the create rate keeps the queue short.
//
// The recount reads the network after the lock is granted only because the
// transaction is read committed: each statement reads what committed before
// it began. Under repeatable read it would read the snapshot taken before the
// wait.
func lockNetworkProxyClientLimitInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		proxyClientLimitLockKey(networkId),
	))
}

// The text of the network's cap lock key, which hashtextextended hashes into
// the advisory lock's bigint.
func proxyClientLimitLockKey(networkId server.Id) string {
	return "network-client-proxy-limit/v1:" + networkId.String()
}

// The cap's refusal, the same from the first count and from the recount.
func proxyClientLimitRefusal(limit int, isPro bool) *AuthNetworkClientError {
	refusal := &AuthNetworkClientError{
		ClientLimitExceeded: true,
		UpgradeRequired:     !isPro,
		Message:             proxyClientLimitMessage(limit, isPro),
	}
	if !isPro {
		refusal.agentMessage = proxyClientLimitMessage(limit, true) + proxyClientLimitAgentPlan
	}
	return refusal
}

// The recount's refusal, raised in the create's transaction so that it rolls
// back the rows the create wrote (recoverProxyClientLimitRefusal). The refusal
// of a client whose agent key ended is raised so too (recordApiKeyClientInTx).
type proxyClientLimitRefusalError struct {
	refusal *AuthNetworkClientError
}

func (self *proxyClientLimitRefusalError) Error() string {
	return self.refusal.Message
}

// Deferred by the create: once its transaction has rolled back for the
// recount's refusal, answers the refusal. Raises anything else again.
func recoverProxyClientLimitRefusal(result **AuthNetworkClientResult, err *error) {
	recovered := recover()
	if recovered == nil {
		return
	}
	if recoveredErr, ok := recovered.(error); ok {
		var refusalErr *proxyClientLimitRefusalError
		if errors.As(recoveredErr, &refusalErr) {
			*result = &AuthNetworkClientResult{
				Error: refusalErr.refusal,
			}
			*err = nil
			return
		}
	}
	panic(recovered)
}

// Set only by tests (Testing_SetProxyClientLimitHooks). A hosted proxy create
// runs the first in its transaction once it has counted the network's active
// proxies, before the cap can refuse it and before it writes any row, and the
// second once it has written its proxy and counted the network's other active
// proxies again under the cap lock, before the recount can refuse it.
var (
	proxyClientLimitCountedHook   func(networkId server.Id, activeProxyCount int)
	proxyClientLimitRecountedHook func(networkId server.Id, otherProxyCount int)
)

// Sets the hooks a hosted proxy create runs after its count and after its
// recount (nil for none), and returns a function that restores them. Tests
// that use it must not run in parallel.
func Testing_SetProxyClientLimitHooks(
	counted func(networkId server.Id, activeProxyCount int),
	recounted func(networkId server.Id, otherProxyCount int),
) func() {
	prevCounted, prevRecounted := proxyClientLimitCountedHook, proxyClientLimitRecountedHook
	proxyClientLimitCountedHook, proxyClientLimitRecountedHook = counted, recounted
	return func() {
		proxyClientLimitCountedHook, proxyClientLimitRecountedHook = prevCounted, prevRecounted
	}
}

// The ur.io page that lists a network's hosted proxies and removes them. The
// cap refusal names it because no client can list or remove the network's
// other proxies itself: the browser extensions show the refusal word for word,
// and proxies an older extension left behind stay active until the 30-day idle
// reap (support inbox 8244; the owner, 2026-11-17: the cap message points to
// ur.io).
const proxyClientLimitProxiesPageUrl = "https://ur.io/app/proxies"

// Ends the cap's and the rate's refusals for an agent, after the text that
// offers no upgrade.
const proxyClientLimitAgentPlan = " For more, a person can add a plan at " + agentPlanUrl + "."

// proxyClientLimitMessage is the cap refusal's message: the limit, where to
// remove proxies, and the upgrade when one lifts the limit. It asks to remove
// proxies, not one proxy: a network keeps the proxies it held over a lowered
// cap (free 5 to 1, 2026-11-24), and creates again only once it holds fewer
// than the cap.
func proxyClientLimitMessage(limit int, isPro bool) string {
	proxies := "proxies"
	if limit == 1 {
		proxies = "proxy"
	}
	if isPro {
		return fmt.Sprintf("Your plan's limit of %d active %s is reached. Remove proxies you no longer use at %s to create another.", limit, proxies, proxyClientLimitProxiesPageUrl)
	}
	return fmt.Sprintf("Your plan's limit of %d active %s is reached. Remove proxies you no longer use at %s to create another, or upgrade to UR Pro for more.", limit, proxies, proxyClientLimitProxiesPageUrl)
}

// The create rate counts every hosted proxy create attempt in a redis counter
// per network and unix minute, `cl-<network_id>-<block>`. It is a single key,
// so a single cluster slot. Each create refreshes the key's ttl, which outlives
// its minute.
//
// A create that needs a search of the provider pool is counted before the
// search (unique_exit and exit_class, proxy_unique_exit_model.go and
// proxy_exit_class_model.go), so one refused because its location has no exit
// left spends the rate like one that is created, and one over the rate is
// refused with no search. Until 2026-12-22 the search came first: a network
// asking again and again for locations without supply was held to nothing, at
// up to three searches a request. A refusal counts as one create, no less: a
// customer who tries four locations in a row has used 4 of Pro's 20 (unique
// exits and exit classes are Pro only, so the free rate of 5 is never spent
// on one).
const proxyClientCreateKeyTtl = 120 * time.Second

// proxyClientCreateNow is the clock the rate's minutes are read from.
var proxyClientCreateNow = time.Now

// proxyClientCreateBlock is the unix minute a create at `now` counts in.
func proxyClientCreateBlock(now time.Time) int64 {
	return now.Unix() / 60
}

func proxyClientCreateKey(networkId server.Id, block int64) string {
	return fmt.Sprintf("cl-%s-%d", networkId, block)
}

func proxyClientCreatesPerMinute(isPro bool) int {
	if isPro {
		return proProxyClientCreatesPerMinute
	}
	return freeProxyClientCreatesPerMinute
}

// proxyClientCreateRateExceeded reports whether the create that brought its
// minute's count to `count` is over `perMinute`. 0 or less never refuses.
func proxyClientCreateRateExceeded(perMinute int, count int64) bool {
	return 0 < perMinute && int64(perMinute) < count
}

// countProxyClientCreate counts one hosted proxy create in the network's minute
// and returns the minute's count. A redis failure is logged and returns counted
// false. The create then goes ahead (the rate fails open), and the active cap
// still applies.
func countProxyClientCreate(ctx context.Context, networkId server.Id, now time.Time) (count int64, counted bool) {
	key := proxyClientCreateKey(networkId, proxyClientCreateBlock(now))
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			var incr *redis.IntCmd
			_, err := r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				incr = pipe.Incr(ctx, key)
				pipe.Expire(ctx, key, proxyClientCreateKeyTtl)
				return nil
			})
			server.Raise(err)
			count, counted = incr.Val(), true
		})
	}, func(err error) {
		count, counted = 0, false
		glog.Warningf("[nc]proxy create rate not counted for network %s; the create goes ahead: %s\n", networkId, err)
	})
	return
}

func proxyClientCreateRateMessage(perMinute int, isPro bool) string {
	proxies := "proxies"
	if perMinute == 1 {
		proxies = "proxy"
	}
	if isPro {
		return fmt.Sprintf("Your plan allows %d new %s a minute. Try again in a minute.", perMinute, proxies)
	}
	return fmt.Sprintf("Your plan allows %d new %s a minute. Try again in a minute, or upgrade to UR Pro for more.", perMinute, proxies)
}

// The seconds from `now` to the start of the next minute, 1 to 60: when a
// network over its rate at `now` may create again.
func proxyClientCreateRetryAfterSeconds(now time.Time) int {
	return int((proxyClientCreateBlock(now)+1)*60 - now.Unix())
}

// The rate's refusal of a create counted at `countedAt`.
func proxyClientCreateRateRefusal(isPro bool, countedAt time.Time) *AuthNetworkClientError {
	perMinute := proxyClientCreatesPerMinute(isPro)
	refusal := &AuthNetworkClientError{
		ClientLimitExceeded: true,
		UpgradeRequired:     !isPro,
		RetryAfterSeconds:   proxyClientCreateRetryAfterSeconds(countedAt),
		Message:             proxyClientCreateRateMessage(perMinute, isPro),
	}
	if !isPro {
		refusal.agentMessage = proxyClientCreateRateMessage(perMinute, true) + proxyClientLimitAgentPlan
	}
	return refusal
}

// Testing_SetProxyClientLimits sets the active hosted proxy caps (0 or less: no
// cap) and returns a function that restores them. Tests that use it must not
// run in parallel.
func Testing_SetProxyClientLimits(free int, pro int) func() {
	prevFree, prevPro := freeProxyClientLimit, proProxyClientLimit
	freeProxyClientLimit, proProxyClientLimit = free, pro
	return func() {
		freeProxyClientLimit, proProxyClientLimit = prevFree, prevPro
	}
}

// Testing_SetProxyClientCreatesPerMinute sets the hosted proxy create rates (0
// or less: no rate) and returns a function that restores them.
func Testing_SetProxyClientCreatesPerMinute(free int, pro int) func() {
	prevFree, prevPro := freeProxyClientCreatesPerMinute, proProxyClientCreatesPerMinute
	freeProxyClientCreatesPerMinute, proProxyClientCreatesPerMinute = free, pro
	return func() {
		freeProxyClientCreatesPerMinute, proProxyClientCreatesPerMinute = prevFree, prevPro
	}
}

// Testing_SetProxyClientCreateNow replaces the rate's clock and returns a
// function that restores it.
func Testing_SetProxyClientCreateNow(now func() time.Time) func() {
	prev := proxyClientCreateNow
	proxyClientCreateNow = now
	return func() {
		proxyClientCreateNow = prev
	}
}

// Testing_LiftProxyClientLimits lifts the hosted proxy cap and rate, for a test
// about something else that creates many proxies in one network.
func Testing_LiftProxyClientLimits() func() {
	restoreLimits := Testing_SetProxyClientLimits(0, 0)
	restoreRates := Testing_SetProxyClientCreatesPerMinute(0, 0)
	return func() {
		restoreRates()
		restoreLimits()
	}
}
