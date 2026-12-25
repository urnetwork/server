// The payout diversity of a FindProviders2 answer.
//
// A multi client spreads a device's flows across the exits of its window, each
// slot under its own short-lived client identity, so that no one party sees
// them all and colluding exits need as many parties as slots. Exits that pay
// out to one party are that party. FindProviders2 therefore answers at most
// MaxProvidersPerPayoutGroup discovered exits of one payout group, counted
// across the request's window and the answer itself.
//
// The window is the last hop of each window destination the request sends
// (FindProviders2Args.WindowDestinations): the exits the asking window holds,
// then, within one discovery round, the exits the round's earlier requests
// were answered and those it asks for again by client id. Excluded
// destinations are not window members: connect also excludes the exits it
// cools off, avoids or has tried, and counting those would withhold their
// parties for nothing. A request without window destinations, from a client
// before them, is limited within its own answer.
//
// A payout group is whatever pays one party: the operator network that owns
// the exit, the subnet claim wallet the network set (st_wallet), the payout
// address the network selected while USDC payouts ran (payout_wallet), and
// each coldkey the exit earned to in the newest settled epochs
// (st_payout_wallet_resolution, whatever chain resolved it: the provider's own
// consent, its network's, or its network's hotkey delegation). The two kinds
// of coldkey are one key space, so networks that consent to a coldkey are one
// party with the network whose claim wallet it is. An exit belongs to all of
// its groups and is left out when any of them is full.
//
// An egress address is a group too, of MaxProvidersPerEgressAddress exits
// (owner decision 2026-12-18): the exits whose fresh egress probes saw one
// address, one IPv4 address or one IPv6 /64 by the keyed egress hash the
// unique-exit allocation compares (UniqueExitEgressKeys), are one vantage
// point on the traffic, whoever operates them, and a destination sees them as
// one exit. Counted once, a fleet of a thousand providers on a dozen addresses
// fills at most a dozen slots of an answer. Which exit of an address answers
// is the draw's pick, in proportion to the exits' weights, so the exits of an
// address take turns across answers. A probe key is read with the exit's
// other groups and trusted as long as the probe row keeps it
// (ProviderEgressKeyRetention); an exit without a fresh key is its own
// address. The window's shortfall never gives an address a second exit.
//
// The rule keeps each draw of a pool, not the finished answer: a draw leaves
// out the candidates of full groups and draws again from the rest of its pool,
// so a party that holds most of a pool keeps its one slot while the pool's
// other parties fill the rest. A level the rule still leaves short climbs to
// the next location fallback level for the exits the rule kept out, and a
// best-available request's US fill draws for what the caller's country
// answered after the rule, so the answer and its metrics count only what the
// rule kept.
//
// A window that distinct parties cannot fill is the one exception
// (drawShortfall, owner decision 2026-12-14). When a selector-mode request
// that sends its target and names its window has drawn every party it can
// and its answer still leaves the window's open slots (target_count less
// held_count) uncovered, a party the window and the answer hold one exit of
// may give one more, up to PayoutGroupShortfallMaxCount of the window, one
// for each slot left, the largest party first. Wherever parties suffice,
// every party keeps MaxProvidersPerPayoutGroup exactly. The window list is
// what bounds a party's slots of the window, so a request that names no
// window, and every legacy request, gets no second exit.
//
// The client cannot enforce this itself: an answer names each exit by client
// id, location and capability, never by network or wallet, so the platform is
// the only party that can tell two exits apart by payer. A provider the request
// names by client id counts toward its groups. A request that sends no window,
// a sticky window's, is always answered the providers it names, the caller's
// own choice. A request that sends its window gets the rule for them as for any
// exit: a window asks so for the exits it remembers (connect
// ip_remote_multi_client_recent_exits.go), which would otherwise bring back a
// second exit of a party the window holds. An exit of the caller's own network
// is the caller's own device, no other party, and neither counts nor is left
// out. The caller is known where its credential verifies: hosted devices
// (localclient), an exit_class request over http, and any other find over
// http that carries a credential, which the route reads for the Quality pool
// and hands the rule the network of (handlers.serveFindProviders2,
// WithFindProviders2PayoutCaller) while the find itself still names no
// caller. A find without a credential, or with one that does not verify,
// counts the caller's own exits as any party's: stricter, never looser.
//
// The groups are read from the database as the draws need them, bounded by
// PayoutGroupWindowMaxCount and by PayoutGroupReadTimeout of read time, and an
// exit this process read within PayoutGroupFreshMaxAge is grouped by that read
// without another: groups change when an owner sets a wallet or an epoch
// settles, and reading every draw's exits cost Main 1,000 to 1,500 reads a
// second (2026-12-13). A change to a network's wallets applies within that
// age. A read that fails or runs out ends the request's reads, and the rule
// then groups each exit by the groups this process last read for it, up to
// PayoutGroupStaleMaxAge old; so does a read that holds no row for an exit, as
// a replica that lags behind a new client reads it. An exit it has not read is
// grouped by its operator network, in the unverified group: an answer adds at
// most PayoutGroupUnverifiedMaxCount such exits, and a window holds at most
// PayoutGroupUnverifiedWindowMaxCount, its own included. Through a database or
// replica outage a window keeps refilling and few exits of unverified parties
// join it, however many answers the outage spans.
// urnetwork_findproviders2_payout_group_reads counts the reads by outcome,
// urnetwork_findproviders2_payout_group_degraded the exits grouped without a
// read, and a process whose reads fail says so in its log.
package model

import (
	"cmp"
	"context"
	"encoding/hex"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

var findProviders2PayoutGroupReads = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_payout_group_reads",
	Help: "Payout group reads of provider discovery draws by outcome: ok, unavailable, canceled, or budget for a read not made because the request's reads had run out of time, and fresh for a read not needed because this process read every exit's groups within PayoutGroupFreshMaxAge; after unavailable, canceled or budget the request groups exits without reading",
}, []string{"outcome"})

var findProviders2PayoutGroupDegraded = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_payout_group_degraded",
	Help: "Exits a provider discovery request grouped without a read, its reads having failed or held no row for them, by source: stale for the groups this process last read, network for the exit's operator network, alone for neither",
}, []string{"source"})

var findProviders2PayoutGroupDropped = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_payout_group_dropped",
	Help: "Drawn exits left out of provider discovery answers because one of their payout groups already held its share of the caller's window",
})

var findProviders2PayoutGroupShortfall = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_payout_group_shortfall",
	Help: "Second exits of a payout party answered to selector-mode windows whose open slots distinct parties left uncovered",
})

var findProviders2SharedEgressDropped = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_shared_egress_dropped",
	Help: "Drawn exits left out of provider discovery answers because the caller's window and the answer already held an exit of their egress address (MaxProvidersPerEgressAddress); also counted in urnetwork_findproviders2_payout_group_dropped",
})

func init() {
	prometheus.MustRegister(findProviders2PayoutGroupReads, findProviders2PayoutGroupDegraded, findProviders2PayoutGroupDropped, findProviders2PayoutGroupShortfall, findProviders2SharedEgressDropped)
	server.OnReset(func() {
		payoutGroupCache.clear()
	})
}

// The group of the exits an answer adds whose payout groups this process has
// not read lately, its reads having failed or held no row for them: each is
// grouped by its network alone, and PayoutGroupUnverifiedMaxCount bounds how
// many one answer adds.
const providerPayoutGroupUnverifiedKey = "unverified"

// The group of every exit of a window and its answer whose payout groups this
// process has not read lately, the window's own included:
// PayoutGroupUnverifiedWindowMaxCount bounds how many a window holds, so a
// party that spans networks cannot add one in each answer of an outage.
const providerPayoutGroupUnverifiedWindowKey = "unverified-window"

// The prefix of an egress address's group key, before the hex of its keyed
// egress hash.
const providerPayoutGroupEgressKeyPrefix = "egress:"

// The group key of a keyed egress hash (UniqueExitEgressKeys).
func providerPayoutGroupEgressKey(egressKey []byte) string {
	return providerPayoutGroupEgressKeyPrefix + hex.EncodeToString(egressKey)
}

// Whether the group is an egress address's.
func isProviderPayoutGroupEgressKey(key string) bool {
	return strings.HasPrefix(key, providerPayoutGroupEgressKeyPrefix)
}

// How many exits of a window and its answer the group may hold.
func (self *EgressIndexSettings) payoutGroupMaxCount(key string) int {
	switch {
	case key == providerPayoutGroupUnverifiedKey:
		return self.PayoutGroupUnverifiedMaxCount
	case key == providerPayoutGroupUnverifiedWindowKey:
		return self.PayoutGroupUnverifiedWindowMaxCount
	case isProviderPayoutGroupEgressKey(key):
		if self.MaxProvidersPerEgressAddress <= 0 {
			return math.MaxInt
		}
		return self.MaxProvidersPerEgressAddress
	default:
		return self.MaxProvidersPerPayoutGroup
	}
}

// How many exits of a window and its answer the group may hold for the
// window's shortfall (drawShortfall): a party's groups
// PayoutGroupShortfallMaxCount, never fewer than MaxProvidersPerPayoutGroup,
// and the unverified and egress address groups their own counts.
func (self *EgressIndexSettings) payoutGroupShortfallMaxCount(key string) int {
	switch {
	case key == providerPayoutGroupUnverifiedKey, key == providerPayoutGroupUnverifiedWindowKey, isProviderPayoutGroupEgressKey(key):
		return self.payoutGroupMaxCount(key)
	default:
		return max(self.MaxProvidersPerPayoutGroup, self.PayoutGroupShortfallMaxCount)
	}
}

// Whether one of the keys is an egress address group heldCounts fills.
func (self *EgressIndexSettings) egressAddressFull(keys []string, heldCounts map[string]int) bool {
	return slices.ContainsFunc(keys, func(key string) bool {
		return isProviderPayoutGroupEgressKey(key) && self.payoutGroupMaxCount(key) <= heldCounts[key]
	})
}

// One exit's operator network and the payout groups it belongs to.
type providerPayoutGroup struct {
	networkId server.Id
	keys      []string
}

// Each client's network, the network's subnet claim wallet and its selected
// payout address, a wallet that is no longer active read as none, and the
// keyed egress hashes of its probe observed since $2 (both secrets' while
// the key secret rotates, so two exits keyed under different secrets still
// meet in one group). Only top-level clients are grouped, as every exit is
// one: a child client (an app's window client, a hosted proxy's client) holds
// no row, so it stands alone. A request names its window members and the
// route takes no sign-in, so grouping any client by its network would let
// anyone holding a window client id find the exits of that client's network,
// and so the network, by which of the exits it names the rule leaves out.
const providerPayoutGroupsSql = `
	SELECT
		network_client.client_id,
		network_client.network_id,
		st_wallet.coldkey_pubkey,
		account_wallet.wallet_address,
		provider_egress_location.egress_key,
		provider_egress_location.egress_key_alt
	FROM network_client
	LEFT JOIN st_wallet ON
		st_wallet.network_id = network_client.network_id
	LEFT JOIN payout_wallet ON
		payout_wallet.network_id = network_client.network_id
	LEFT JOIN account_wallet ON
		account_wallet.wallet_id = payout_wallet.wallet_id AND
		account_wallet.network_id = payout_wallet.network_id AND
		account_wallet.active = true
	LEFT JOIN provider_egress_location ON
		provider_egress_location.client_id = network_client.client_id AND
		provider_egress_location.egress_key IS NOT NULL AND
		$2 <= provider_egress_location.egress_key_observed_at
	WHERE
		network_client.client_id = ANY($1::uuid[]) AND
		network_client.source_client_id IS NULL
`

// The coldkeys each client earned to in the newest $2 settled epochs of every
// deployment and node operator, with the network each resolution named. A
// loose scan of st_payout_wallet_resolution_coldkey finds the deployments and
// operators, one probe of it finds each one's newest epoch, and each client
// then costs one primary key probe per epoch, however many epochs the table
// holds.
const providerEarningColdkeysSql = `
	WITH RECURSIVE resolution_scope AS (
		(
			SELECT deployment_key, no_id
			FROM st_payout_wallet_resolution
			ORDER BY deployment_key, no_id
			LIMIT 1
		)
		UNION ALL
		SELECT next_scope.deployment_key, next_scope.no_id
		FROM resolution_scope
		CROSS JOIN LATERAL (
			SELECT deployment_key, no_id
			FROM st_payout_wallet_resolution
			WHERE (deployment_key, no_id) > (resolution_scope.deployment_key, resolution_scope.no_id)
			ORDER BY deployment_key, no_id
			LIMIT 1
		) next_scope
	),
	resolution_epoch AS (
		SELECT
			resolution_scope.deployment_key,
			resolution_scope.no_id,
			settled_epoch.epoch
		FROM resolution_scope
		CROSS JOIN LATERAL (
			SELECT max(epoch) AS newest_epoch
			FROM st_payout_wallet_resolution
			WHERE
				deployment_key = resolution_scope.deployment_key AND
				no_id = resolution_scope.no_id
		) newest
		CROSS JOIN LATERAL generate_series(newest.newest_epoch - $2::bigint + 1, newest.newest_epoch) AS settled_epoch(epoch)
	)
	SELECT
		st_payout_wallet_resolution.client_id,
		st_payout_wallet_resolution.network_id,
		st_payout_wallet_resolution.coldkey
	FROM resolution_epoch
	INNER JOIN st_payout_wallet_resolution ON
		st_payout_wallet_resolution.deployment_key = resolution_epoch.deployment_key AND
		st_payout_wallet_resolution.epoch = resolution_epoch.epoch AND
		st_payout_wallet_resolution.no_id = resolution_epoch.no_id AND
		st_payout_wallet_resolution.client_id = ANY($1::uuid[])
`

// A payout address as a group key. An EVM address is one wallet in any letter
// case (EIP-55 case is only a checksum); other chains' addresses are case
// sensitive and are taken as they are.
func payoutAddressGroupKey(address string) string {
	address = strings.TrimSpace(address)
	if len(address) == 42 && (strings.HasPrefix(address, "0x") || strings.HasPrefix(address, "0X")) {
		return "address:" + strings.ToLower(address)
	}
	return "address:" + address
}

// The payout groups of each client that has a row: its network, wallets and
// egress address, then the coldkeys its settled epochs paid, up to the
// request settings' PayoutGroupEarningEpochCount epochs. The read is two
// statements on one connection, on a replica when one is attached: a wallet
// set or a probe stored a moment ago may be missed, which only lets one
// answer through without it. ctx carries the time the request gives the read:
// its end is counted and returned like any error, and not reported as an
// unexpected one.
func readProviderPayoutGroups(ctx context.Context, clientIds []server.Id) (map[server.Id]providerPayoutGroup, error) {
	clientPayoutGroups := map[server.Id]providerPayoutGroup{}
	if len(clientIds) == 0 {
		return clientPayoutGroups, nil
	}
	settings := requestEgressIndexSettings()
	earningEpochCount := settings.PayoutGroupEarningEpochCount
	egressAddressGroups := 0 < settings.MaxProvidersPerEgressAddress
	minEgressKeyObservedAt := server.NowUtc().Add(-ProviderEgressKeyRetention)
	return server.HandleRequestError2(ctx, func() (map[server.Id]providerPayoutGroup, error) {
		var readErr error
		server.ReplicaDb(ctx, func(conn server.PgConn) {
			// a client's first row names its network
			add := func(clientId server.Id, networkId server.Id, key string) {
				group, ok := clientPayoutGroups[clientId]
				if !ok {
					group = providerPayoutGroup{
						networkId: networkId,
						keys:      []string{"network:" + networkId.String()},
					}
				}
				if !slices.Contains(group.keys, key) {
					group.keys = append(group.keys, key)
				}
				clientPayoutGroups[clientId] = group
			}
			query := func(sql string, scan func(rows server.PgResult) error, args ...any) error {
				rows, err := conn.Query(ctx, sql, args...)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					if err := scan(rows); err != nil {
						return err
					}
				}
				return rows.Err()
			}
			readErr = query(providerPayoutGroupsSql, func(rows server.PgResult) error {
				var clientId server.Id
				var networkId server.Id
				var coldkey []byte
				var address *string
				var egressKey []byte
				var egressKeyAlt []byte
				if err := rows.Scan(&clientId, &networkId, &coldkey, &address, &egressKey, &egressKeyAlt); err != nil {
					return err
				}
				add(clientId, networkId, "network:"+networkId.String())
				if 0 < len(coldkey) {
					add(clientId, networkId, "coldkey:"+hex.EncodeToString(coldkey))
				}
				if address != nil && strings.TrimSpace(*address) != "" {
					add(clientId, networkId, payoutAddressGroupKey(*address))
				}
				if egressAddressGroups {
					for _, key := range [][]byte{egressKey, egressKeyAlt} {
						if 0 < len(key) {
							add(clientId, networkId, providerPayoutGroupEgressKey(key))
						}
					}
				}
				return nil
			}, clientIds, minEgressKeyObservedAt)
			if readErr != nil || earningEpochCount <= 0 {
				return
			}
			readErr = query(providerEarningColdkeysSql, func(rows server.PgResult) error {
				var clientId server.Id
				var networkId server.Id
				var coldkey []byte
				if err := rows.Scan(&clientId, &networkId, &coldkey); err != nil {
					return err
				}
				add(clientId, networkId, "coldkey:"+hex.EncodeToString(coldkey))
				return nil
			}, clientIds, int64(earningEpochCount))
		}, server.OptReadOnly(), server.OptNoRetry())
		return clientPayoutGroups, readErr
	}, func(err error) (map[server.Id]providerPayoutGroup, error) {
		return nil, err
	})
}

// The read the rule makes. Tests replace it to fail the read.
var readFindProviders2PayoutGroups = readProviderPayoutGroups

// What this process last knew of a client's payout groups.
type providerPayoutGroupCacheEntry struct {
	group providerPayoutGroup
	// whether a read gave the group; otherwise only its network is known,
	// from the client's score
	read    bool
	putTime time.Time
}

// The payout groups this process last read for each client, which a request
// whose reads fail groups the client by in their place, and the network of
// each client such a request could group only by its score, which a later
// request that holds the client in its window, with no score for it, groups
// it by. Safe for concurrent use.
type providerPayoutGroupCache struct {
	stateLock sync.Mutex
	entries   map[server.Id]providerPayoutGroupCacheEntry
}

var payoutGroupCache = &providerPayoutGroupCache{
	entries: map[server.Id]providerPayoutGroupCacheEntry{},
}

// Keeps each entry, except one known only from a score over a read one. When
// the cache holds maxCount clients a new client replaces an arbitrary one.
// Non-positive maxCount keeps none.
func (self *providerPayoutGroupCache) put(entries map[server.Id]providerPayoutGroupCacheEntry, maxCount int) {
	if len(entries) == 0 || maxCount <= 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for clientId, entry := range entries {
		previous, ok := self.entries[clientId]
		if ok && previous.read && !entry.read {
			continue
		}
		if !ok {
			for evictClientId := range self.entries {
				if len(self.entries) < maxCount {
					break
				}
				delete(self.entries, evictClientId)
			}
		}
		self.entries[clientId] = entry
	}
}

// The entry of each client the cache holds, of any age.
func (self *providerPayoutGroupCache) get(clientIds []server.Id) map[server.Id]providerPayoutGroupCacheEntry {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entries := map[server.Id]providerPayoutGroupCacheEntry{}
	for _, clientId := range clientIds {
		if entry, ok := self.entries[clientId]; ok {
			entries[clientId] = entry
		}
	}
	return entries
}

func (self *providerPayoutGroupCache) clear() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	clear(self.entries)
}

// When this process last logged that payout group reads fail, and how many
// failed since. Safe for concurrent use.
type payoutGroupReadFailureLog struct {
	stateLock    sync.Mutex
	logTime      time.Time
	failureCount int
}

var payoutGroupReadFailures = &payoutGroupReadFailureLog{}

// Counts a failed read and logs it, with the failures since the last line, at
// most once an interval. Returns how many failures the line it logged
// counted, or zero when it logged none. Non-positive interval logs none.
func (self *payoutGroupReadFailureLog) failed(now time.Time, interval time.Duration, outcome string, err error) int {
	if interval <= 0 {
		return 0
	}
	self.stateLock.Lock()
	self.failureCount += 1
	if !self.logTime.IsZero() && now.Sub(self.logTime) < interval {
		self.stateLock.Unlock()
		return 0
	}
	failureCount := self.failureCount
	self.failureCount = 0
	self.logTime = now
	self.stateLock.Unlock()
	glog.Warningf("[nclm]findproviders2 payout group reads fail: %d since the last notice, the last %s (%v); exits are grouped by the groups last read or by their network\n", failureCount, outcome, err)
	return failureCount
}

// The network whose credential the caller of a find verified, beside a session
// that names no caller (handlers.serveFindProviders2): the payout diversity
// rule exempts its exits as it exempts an authenticated caller's (see the
// file comment), in legacy and in selector mode
// (findProviders2PayoutCallerNetworkId). Nothing else of the find reads it.
type findProviders2PayoutCallerContextKey struct{}

// WithFindProviders2PayoutCaller returns ctx carrying the network the find's
// caller verified, for the payout diversity rule alone.
func WithFindProviders2PayoutCaller(ctx context.Context, networkId server.Id) context.Context {
	return context.WithValue(ctx, findProviders2PayoutCallerContextKey{}, networkId)
}

// The network the context says the find's caller verified, if any.
func findProviders2PayoutCaller(ctx context.Context) (server.Id, bool) {
	networkId, ok := ctx.Value(findProviders2PayoutCallerContextKey{}).(server.Id)
	return networkId, ok && networkId != (server.Id{})
}

// Keeps, in answer order, every exempt provider (a named provider of a request
// without a window), every exit of the caller's own network, and any other
// exit only while each of its payout groups holds fewer of the window's exits
// and of the exits kept before it than the settings allow the group
// (payoutGroupMaxCount). A window exit the answer
// holds again counts once, as answered. An exit without a known group stands
// alone. Returns the kept providers and how many were left out.
func limitProvidersPerPayoutGroup(
	providers []*FindProvidersProvider,
	exemptClientIds map[server.Id]bool,
	windowClientIds []server.Id,
	callerNetworkId server.Id,
	clientPayoutGroups map[server.Id]providerPayoutGroup,
	settings *EgressIndexSettings,
) ([]*FindProvidersProvider, int) {
	keysOf := func(clientId server.Id) (keys []string, own bool) {
		group, ok := clientPayoutGroups[clientId]
		if !ok {
			return []string{"client:" + clientId.String()}, false
		}
		return group.keys, callerNetworkId != (server.Id{}) && group.networkId == callerNetworkId
	}
	heldCounts := map[string]int{}
	hold := func(keys []string) {
		for _, key := range keys {
			heldCounts[key] += 1
		}
	}
	answeredClientIds := map[server.Id]bool{}
	for _, provider := range providers {
		answeredClientIds[provider.ClientId] = true
	}
	for _, clientId := range windowClientIds {
		if answeredClientIds[clientId] {
			continue
		}
		if keys, own := keysOf(clientId); !own {
			hold(keys)
		}
	}
	kept := make([]*FindProvidersProvider, 0, len(providers))
	dropped := 0
	for _, provider := range providers {
		keys, own := keysOf(provider.ClientId)
		if own {
			kept = append(kept, provider)
			continue
		}
		full := slices.ContainsFunc(keys, func(key string) bool {
			return settings.payoutGroupMaxCount(key) <= heldCounts[key]
		})
		if full && !exemptClientIds[provider.ClientId] {
			dropped += 1
			continue
		}
		kept = append(kept, provider)
		hold(keys)
	}
	return kept, dropped
}

// The payout diversity rule of one request (see the file comment): the window
// it counts, the groups it has read, and the candidates it kept out of the
// current level. A nil rule is off: it draws as the pool draws and keeps every
// answer. Owned by one request, so not safe for concurrent use.
type findProviders2PayoutRule struct {
	ctx             context.Context
	settings        *EgressIndexSettings
	callerNetworkId server.Id
	namedClientIds  map[server.Id]bool
	// the named providers the rule answers whatever their groups hold: all of
	// them for a request that sends no window, a sticky window's, and none
	// for one that sends its window
	exemptClientIds map[server.Id]bool
	// the last hop of each window destination, once each, in request order
	windowClientIds []server.Id
	// whether the window was read, with the first draw
	windowRead bool
	// the time the request's reads took, which PayoutGroupReadTimeout bounds
	readDuration time.Duration
	// whether the request's reads ended, when one failed or ran out of time
	unavailable bool
	// every client the rule grouped, by a read or without one
	clientPayoutGroups map[server.Id]providerPayoutGroup
	// the candidates the rule kept out of the current level's draws
	levelWithheldClientIds map[server.Id]bool
	// the second exits the rule answered for the window's shortfall
	// (drawShortfall), which limit keeps
	shortfallClientIds map[server.Id]bool
	// the clock the reads are timed by
	now func() time.Time
}

// The rule of a request, or nil while it is off. namedClientIds are the
// providers the request names by client id.
func newFindProviders2PayoutRule(
	ctx context.Context,
	settings *EgressIndexSettings,
	findProviders2 *FindProviders2Args,
	callerNetworkId server.Id,
	namedClientIds map[server.Id]bool,
) *findProviders2PayoutRule {
	if settings.MaxProvidersPerPayoutGroup <= 0 {
		return nil
	}
	windowClientIds := []server.Id{}
	// Old clients, which send no window_destinations, are capped per answer:
	// their window holds none the rule counts, and their exclusions are not
	// counted in its place.
	for _, destination := range findProviders2.WindowDestinations {
		if settings.PayoutGroupWindowMaxCount <= len(windowClientIds) {
			break
		}
		if len(destination) == 0 {
			continue
		}
		if clientId := destination[len(destination)-1]; !slices.Contains(windowClientIds, clientId) {
			windowClientIds = append(windowClientIds, clientId)
		}
	}
	exemptClientIds := namedClientIds
	if slices.ContainsFunc(findProviders2.WindowDestinations, func(destination []server.Id) bool {
		return 0 < len(destination)
	}) {
		exemptClientIds = map[server.Id]bool{}
	}
	return &findProviders2PayoutRule{
		ctx:                    ctx,
		settings:               settings,
		callerNetworkId:        callerNetworkId,
		namedClientIds:         namedClientIds,
		exemptClientIds:        exemptClientIds,
		windowClientIds:        windowClientIds,
		clientPayoutGroups:     map[server.Id]providerPayoutGroup{},
		levelWithheldClientIds: map[server.Id]bool{},
		shortfallClientIds:     map[server.Id]bool{},
		now:                    time.Now,
	}
}

// Whether the group is the caller's own network, which the rule neither counts
// nor limits.
func (self *findProviders2PayoutRule) own(group providerPayoutGroup) bool {
	return self.callerNetworkId != (server.Id{}) && group.networkId == self.callerNetworkId
}

// A client's groups as read, or the client alone when it was never read.
func (self *findProviders2PayoutRule) group(clientId server.Id) providerPayoutGroup {
	if group, ok := self.clientPayoutGroups[clientId]; ok {
		return group
	}
	return providerPayoutGroup{keys: []string{"client:" + clientId.String()}}
}

// Reads the groups of the clients not grouped yet, with the window on the
// first read and every named provider not grouped yet. A client this process
// read within PayoutGroupFreshMaxAge is grouped by that read, and only the
// others are read: a read none of them needs is counted fresh. The request's
// reads take at most PayoutGroupReadTimeout together, timed by their own
// duration, and end when one fails or runs out. A client the reads do not
// group, its read having failed or held no row for it, goes in the groups
// this process last read for it, if it read them in PayoutGroupStaleMaxAge,
// else in the group of its network, from clientScores or an earlier request,
// and in the unverified groups. A client with no network known stands alone.
func (self *findProviders2PayoutRule) read(clientIds []server.Id, clientScores map[server.Id]*ClientScore) {
	readClientIds := []server.Id{}
	pendingClientIds := map[server.Id]bool{}
	add := func(clientId server.Id) {
		if _, ok := self.clientPayoutGroups[clientId]; !ok && !pendingClientIds[clientId] {
			pendingClientIds[clientId] = true
			readClientIds = append(readClientIds, clientId)
		}
	}
	if !self.windowRead {
		self.windowRead = true
		for _, clientId := range self.windowClientIds {
			add(clientId)
		}
	}
	// selector mode names its providers as it answers them
	for clientId := range self.namedClientIds {
		add(clientId)
	}
	for _, clientId := range clientIds {
		add(clientId)
	}
	if len(readClientIds) == 0 {
		return
	}
	if 0 < self.settings.PayoutGroupFreshMaxAge {
		now := self.now()
		cachedEntries := payoutGroupCache.get(readClientIds)
		notFreshClientIds := []server.Id{}
		for _, clientId := range readClientIds {
			entry, cached := cachedEntries[clientId]
			if cached && entry.read && now.Sub(entry.putTime) < self.settings.PayoutGroupFreshMaxAge {
				self.clientPayoutGroups[clientId] = entry.group
				continue
			}
			notFreshClientIds = append(notFreshClientIds, clientId)
		}
		if len(notFreshClientIds) == 0 {
			findProviders2PayoutGroupReads.WithLabelValues("fresh").Inc()
			return
		}
		readClientIds = notFreshClientIds
	}

	groupUnread := func(unreadClientIds []server.Id) {
		if len(unreadClientIds) == 0 {
			return
		}
		now := self.now()
		cachedEntries := payoutGroupCache.get(unreadClientIds)
		scoredEntries := map[server.Id]providerPayoutGroupCacheEntry{}
		for _, clientId := range unreadClientIds {
			entry, cached := cachedEntries[clientId]
			if cached && entry.read && now.Sub(entry.putTime) < self.settings.PayoutGroupStaleMaxAge {
				self.clientPayoutGroups[clientId] = entry.group
				findProviders2PayoutGroupDegraded.WithLabelValues("stale").Inc()
				continue
			}
			// a client's network never changes, however old the entry
			networkId := entry.group.networkId
			if clientScore := clientScores[clientId]; clientScore != nil && clientScore.NetworkId != (server.Id{}) {
				networkId = clientScore.NetworkId
				if !cached {
					scoredEntries[clientId] = providerPayoutGroupCacheEntry{group: providerPayoutGroup{networkId: networkId}, putTime: now}
				}
			}
			group := providerPayoutGroup{keys: []string{"client:" + clientId.String()}}
			source := "alone"
			if networkId != (server.Id{}) {
				group = providerPayoutGroup{networkId: networkId, keys: []string{"network:" + networkId.String()}}
				source = "network"
			}
			// the window's own count toward what the window holds, and only
			// the answer's toward what one answer adds
			group.keys = append(group.keys, providerPayoutGroupUnverifiedWindowKey)
			if !slices.Contains(self.windowClientIds, clientId) {
				group.keys = append(group.keys, providerPayoutGroupUnverifiedKey)
			}
			self.clientPayoutGroups[clientId] = group
			findProviders2PayoutGroupDegraded.WithLabelValues(source).Inc()
		}
		payoutGroupCache.put(scoredEntries, self.settings.PayoutGroupStaleMaxCount)
	}

	if self.unavailable {
		groupUnread(readClientIds)
		return
	}
	readTimeout := self.settings.PayoutGroupReadTimeout
	outcome := "budget"
	var readErr error
	if readTimeout <= 0 || self.readDuration < readTimeout {
		readCtx := self.ctx
		if 0 < readTimeout {
			var cancel context.CancelFunc
			readCtx, cancel = context.WithTimeout(self.ctx, readTimeout-self.readDuration)
			defer cancel()
		}
		readStartTime := self.now()
		clientPayoutGroups, err := readFindProviders2PayoutGroups(readCtx, readClientIds)
		readEndTime := self.now()
		self.readDuration += readEndTime.Sub(readStartTime)
		if err == nil {
			findProviders2PayoutGroupReads.WithLabelValues("ok").Inc()
			readEntries := map[server.Id]providerPayoutGroupCacheEntry{}
			rowlessClientIds := []server.Id{}
			for _, clientId := range readClientIds {
				group, ok := clientPayoutGroups[clientId]
				if !ok {
					rowlessClientIds = append(rowlessClientIds, clientId)
					continue
				}
				readEntries[clientId] = providerPayoutGroupCacheEntry{group: group, read: true, putTime: readEndTime}
				self.clientPayoutGroups[clientId] = group
			}
			payoutGroupCache.put(readEntries, self.settings.PayoutGroupStaleMaxCount)
			// a replica that lags behind a new client holds no row for it yet
			groupUnread(rowlessClientIds)
			return
		}
		readErr = err
		outcome = "unavailable"
		if self.ctx.Err() != nil {
			outcome = "canceled"
		}
	}
	self.unavailable = true
	findProviders2PayoutGroupReads.WithLabelValues(outcome).Inc()
	payoutGroupReadFailures.failed(self.now(), self.settings.PayoutGroupReadFailureLogInterval, outcome, readErr)
	groupUnread(readClientIds)
}

// What each group holds: the window's exits and the providers answered so far,
// each once, the caller's own aside.
func (self *findProviders2PayoutRule) held(providers []*FindProvidersProvider) map[string]int {
	heldCounts := map[string]int{}
	heldClientIds := map[server.Id]bool{}
	hold := func(clientId server.Id) {
		if heldClientIds[clientId] {
			return
		}
		heldClientIds[clientId] = true
		group := self.group(clientId)
		if self.own(group) {
			return
		}
		for _, key := range group.keys {
			heldCounts[key] += 1
		}
	}
	for _, clientId := range self.windowClientIds {
		hold(clientId)
	}
	for _, provider := range providers {
		hold(provider.ClientId)
	}
	return heldCounts
}

// Draws up to n of the candidates with draw, in its order, leaving out each
// candidate of a group that the window, the providers answered so far and the
// draw's own picks already fill. Leaving a candidate out does not shrink the
// draw: it draws again from the rest of the pool, at most
// PayoutGroupDrawMaxCount draws, each reading the groups of what it drew.
// Before a draw, the candidates of full groups leave the pool, by the groups
// the rule has read, else by their score's network. The candidates map is
// left as it is.
func (self *findProviders2PayoutRule) draw(
	providers []*FindProvidersProvider,
	candidates map[server.Id]*ClientScore,
	n int,
	draw func(map[server.Id]*ClientScore, int) []server.Id,
) []server.Id {
	if self == nil {
		return draw(candidates, n)
	}
	pool := maps.Clone(candidates)
	var heldCounts map[string]int
	full := func(keys []string) bool {
		return slices.ContainsFunc(keys, func(key string) bool {
			return self.settings.payoutGroupMaxCount(key) <= heldCounts[key]
		})
	}
	// A candidate the rule has not read is grouped by its score's network
	// alone, and so is full when that network's key is. A prune finds those
	// networks once, from the few keys held, rather than building the key of
	// every such candidate, which allocated for most of the pool every prune.
	prune := func() {
		fullNetworkIds := self.fullNetworkIds(heldCounts)
		for clientId, clientScore := range pool {
			if group, ok := self.clientPayoutGroups[clientId]; ok {
				if self.own(group) || !full(group.keys) {
					continue
				}
			} else if clientScore.NetworkId == (server.Id{}) || clientScore.NetworkId == self.callerNetworkId ||
				!fullNetworkIds[clientScore.NetworkId] {
				continue
			}
			delete(pool, clientId)
			self.levelWithheldClientIds[clientId] = true
		}
	}
	kept := []server.Id{}
	for range max(1, self.settings.PayoutGroupDrawMaxCount) {
		if n <= len(kept) {
			break
		}
		// the first draw of a request reads the window with what it drew
		if self.windowRead {
			if heldCounts == nil {
				heldCounts = self.held(providers)
			}
			prune()
		}
		if len(pool) == 0 {
			break
		}
		drawnClientIds := draw(pool, n-len(kept))
		if len(drawnClientIds) == 0 {
			break
		}
		self.read(drawnClientIds, pool)
		if heldCounts == nil {
			heldCounts = self.held(providers)
		}
		for _, clientId := range drawnClientIds {
			delete(pool, clientId)
			group := self.group(clientId)
			if !self.own(group) {
				if full(group.keys) {
					self.levelWithheldClientIds[clientId] = true
					findProviders2PayoutGroupDropped.Inc()
					if self.settings.egressAddressFull(group.keys, heldCounts) {
						findProviders2SharedEgressDropped.Inc()
					}
					continue
				}
				for _, key := range group.keys {
					heldCounts[key] += 1
				}
			}
			kept = append(kept, clientId)
		}
	}
	return kept
}

// The networks whose group key ("network:" and the id) heldCounts fills.
func (self *findProviders2PayoutRule) fullNetworkIds(heldCounts map[string]int) map[server.Id]bool {
	fullNetworkIds := map[server.Id]bool{}
	for key, count := range heldCounts {
		encodedNetworkId, ok := strings.CutPrefix(key, "network:")
		if !ok || count < self.settings.payoutGroupMaxCount(key) {
			continue
		}
		// only the key a network's group is built with
		if networkId, err := server.ParseId(encodedNetworkId); err == nil && networkId.String() == encodedNetworkId {
			fullNetworkIds[networkId] = true
		}
	}
	return fullNetworkIds
}

// Starts a level of the request: the rule has kept none of its candidates out.
func (self *findProviders2PayoutRule) enterLevel() {
	if self != nil {
		clear(self.levelWithheldClientIds)
	}
}

// How many of the exits a level answered short of its count the rule kept
// out: at most short, and at most the candidates it kept out of the level's
// draws. A level this short climbs for that many more, while reads fail too:
// the next level's exits are grouped the same way.
func (self *findProviders2PayoutRule) levelShortfall(short int) int {
	if self == nil || short <= 0 {
		return 0
	}
	return min(short, len(self.levelWithheldClientIds))
}

// Whether drawShortfall may draw at all: the rule is on, the request names its
// window, and PayoutGroupShortfallMaxCount is above
// MaxProvidersPerPayoutGroup.
func (self *findProviders2PayoutRule) shortfallAllowed() bool {
	return self != nil && 0 < len(self.windowClientIds) &&
		self.settings.MaxProvidersPerPayoutGroup < self.settings.PayoutGroupShortfallMaxCount
}

// Draws up to n more of the candidates for a window whose open slots the
// request's draws left uncovered, every party they could draw already holding
// an exit of the window or the answer (see the file comment). Each group may
// then hold payoutGroupShortfallMaxCount of the window's exits and the
// answer, so such a party may give one more. The largest party goes first,
// the group the most candidates share, by draw's pick of its exits; each draw
// reads the groups of what it drew and keeps an exit only while every one of
// its groups has room, at most PayoutGroupDrawMaxCount draws. Only a request
// that names its window is answered so: the window list is what bounds a
// party's slots of the window. The candidates map is left as it is, and limit
// keeps the exits drawn. A nil rule, a request that names no window, or a
// shortfall count no more than MaxProvidersPerPayoutGroup draws none.
func (self *findProviders2PayoutRule) drawShortfall(
	providers []*FindProvidersProvider,
	candidates map[server.Id]*ClientScore,
	n int,
	draw func(map[server.Id]*ClientScore, int) []server.Id,
) []server.Id {
	if n <= 0 || !self.shortfallAllowed() {
		return nil
	}
	heldCounts := self.held(providers)
	full := func(keys []string) bool {
		return slices.ContainsFunc(keys, func(key string) bool {
			return self.settings.payoutGroupShortfallMaxCount(key) <= heldCounts[key]
		})
	}
	// the window's exits and the answer's are not drawn again
	answeredClientIds := map[server.Id]bool{}
	for _, clientId := range self.windowClientIds {
		answeredClientIds[clientId] = true
	}
	for _, provider := range providers {
		answeredClientIds[provider.ClientId] = true
	}
	pool := map[server.Id]*ClientScore{}
	for clientId, clientScore := range candidates {
		if !answeredClientIds[clientId] {
			pool[clientId] = clientScore
		}
	}
	kept := []server.Id{}
	for range max(1, self.settings.PayoutGroupDrawMaxCount) {
		if n <= len(kept) {
			break
		}
		// each candidate's groups as read, else its network's, as a draw
		// prunes; the caller's own exits are no party's, and the draws took
		// them without limit
		poolKeys := map[server.Id][]string{}
		groupCounts := map[string]int{}
		for clientId, clientScore := range pool {
			var keys []string
			if group, ok := self.clientPayoutGroups[clientId]; ok {
				if self.own(group) {
					delete(pool, clientId)
					continue
				}
				keys = group.keys
			} else if clientScore.NetworkId != (server.Id{}) {
				if clientScore.NetworkId == self.callerNetworkId {
					delete(pool, clientId)
					continue
				}
				keys = []string{"network:" + clientScore.NetworkId.String()}
			} else {
				keys = []string{"client:" + clientId.String()}
			}
			if full(keys) {
				delete(pool, clientId)
				continue
			}
			poolKeys[clientId] = keys
			for _, key := range keys {
				groupCounts[key] += 1
			}
		}
		if len(pool) == 0 {
			break
		}
		// one exit of each party, the largest first: the groups by how many
		// candidates share them, a party drawn once, through the first of its
		// groups the order reaches
		groupKeys := slices.Collect(maps.Keys(groupCounts))
		slices.SortFunc(groupKeys, func(a string, b string) int {
			if c := cmp.Compare(groupCounts[b], groupCounts[a]); c != 0 {
				return c
			}
			return strings.Compare(a, b)
		})
		drawnClientIds := []server.Id{}
		reachedClientIds := map[server.Id]bool{}
		for _, key := range groupKeys {
			if n-len(kept) <= len(drawnClientIds) {
				break
			}
			party := map[server.Id]*ClientScore{}
			for clientId, keys := range poolKeys {
				if !reachedClientIds[clientId] && slices.Contains(keys, key) {
					party[clientId] = pool[clientId]
				}
			}
			if len(party) == 0 {
				continue
			}
			for clientId := range party {
				reachedClientIds[clientId] = true
			}
			drawnClientIds = append(drawnClientIds, draw(party, 1)...)
		}
		if len(drawnClientIds) == 0 {
			break
		}
		self.read(drawnClientIds, pool)
		for _, clientId := range drawnClientIds {
			delete(pool, clientId)
			group := self.group(clientId)
			if self.own(group) {
				continue
			}
			// a group its read showed full, as a party that spans networks
			// or an egress address an exit of another party holds
			if full(group.keys) {
				findProviders2PayoutGroupDropped.Inc()
				if self.settings.egressAddressFull(group.keys, heldCounts) {
					findProviders2SharedEgressDropped.Inc()
				}
				continue
			}
			for _, key := range group.keys {
				heldCounts[key] += 1
			}
			kept = append(kept, clientId)
			self.shortfallClientIds[clientId] = true
			findProviders2PayoutGroupShortfall.Inc()
		}
	}
	return kept
}

// Applies the rule to the finished answer, for any provider no draw of the
// rule answered: an exit of a full group that is not exempt, a discovered one
// or one a request with a window names, is left out. The draws kept the rule
// as they drew, so this leaves out none of theirs, the window's shortfall
// exits included.
func (self *findProviders2PayoutRule) limit(providers []*FindProvidersProvider) []*FindProvidersProvider {
	if self == nil {
		return providers
	}
	// the shortfall exits were kept at the raised count, and still count
	exemptClientIds := self.exemptClientIds
	if 0 < len(self.shortfallClientIds) {
		exemptClientIds = map[server.Id]bool{}
		maps.Copy(exemptClientIds, self.exemptClientIds)
		maps.Copy(exemptClientIds, self.shortfallClientIds)
	}
	limitedClientIds := []server.Id{}
	for _, provider := range providers {
		if !exemptClientIds[provider.ClientId] {
			limitedClientIds = append(limitedClientIds, provider.ClientId)
		}
	}
	if len(limitedClientIds) == 0 {
		return providers
	}
	self.read(limitedClientIds, nil)
	kept, dropped := limitProvidersPerPayoutGroup(
		providers,
		exemptClientIds,
		self.windowClientIds,
		self.callerNetworkId,
		self.clientPayoutGroups,
		self.settings,
	)
	findProviders2PayoutGroupDropped.Add(float64(dropped))
	return kept
}
