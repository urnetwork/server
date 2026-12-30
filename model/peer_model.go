package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/internal/timersweep"
	"github.com/urnetwork/server/session"
)

// the network peer registry stores the set of connected top-level clients per
// network (clients with no `source_client_id`) and identity metadata for each:
// enabled provide modes, principal, and roles. The connection announce
// registers the client once it survives the announce window, the resident
// heartbeats it on the resident poll, and the resident removes it on close
// (residentId-guarded, like the resident registry). From its nomination's gate
// until that registration, a client admitted under the concurrent client limit
// is counted by a hold in the hosted proxy zset, which the registration takes
// over (peer_admission_model.go).
//
// Change notification is dirty-counter + poll (PEERS2.md): every visible
// mutation bumps the per-network version counter, and each listener polls the
// counter at its own rate, full-reading only on a mismatch. v1's per-event
// sharded-pubsub delivery (one subscription per connected client, fanout to
// every device of the network per change) melted the redis cluster on
// 2026-07-15 — see FOLLOWUP.md "Network peers pubsub" for the record.

// how long a disconnected peer is reported after disconnect
const NetworkPeerDisconnectedWindow = 5 * time.Minute

// safety ttl for the per-network keys, refreshed on peer activity,
// so networks with no connected peers eventually clear
const networkPeerKeyTtl = 24 * time.Hour

// a peer of a network: a connected top-level client and its identity metadata.
// when `DisconnectTime` is set, the entry is a disconnect marker for a
// recently disconnected peer.
type NetworkPeer struct {
	ClientId     server.Id     `json:"client_id"`
	ProvideModes []ProvideMode `json:"provide_modes,omitempty"`
	Principal    string        `json:"principal,omitempty"`
	Roles        []string      `json:"roles,omitempty"`
	DeviceName   string        `json:"device_name,omitempty"`
	DeviceSpec   string        `json:"device_spec,omitempty"`

	DisconnectTime *time.Time `json:"disconnect_time,omitempty"`
}

// NetworkPeerCategory distinguishes ordinary clients from hosted proxy clients,
// provider installs and isolated clients in the peer registry. All count toward
// a network's connected client total by their rules, but only clients appear in
// the peer list and receive peer subscriptions: a hosted proxy device is
// controlled remotely, a provider install (a top-level client created with
// provide intent, provider_intent_model.go) only provides, and an embedded
// fleet of them must not scale the peer fan-out. An isolated client (ACL group
// "isolated", network_client_acl_group_model.go) is registered like a hosted
// proxy client: counted toward the client limits, never listed, and given no
// peer subscription. A sidecar client that declares no egress (DESIGN.md 20.8,
// network_client_owner.declares_no_egress) is registered like a hosted proxy
// client too: it is a device of its own and counts toward the concurrent client
// limit (owner decision 1515), unlisted and with no peer subscription. Being
// unlisted, it stays out of an Embed plan's create cap and the peer valve. An
// ordinary client of a network whose peers are off (NetworkPeersEnabled) is
// registered in the provider registry instead: counted, unlisted, no peer
// subscription (NetworkPeerRegistryCategory, which says where that is not so).
type NetworkPeerCategory int

const (
	NetworkPeerCategoryClient   NetworkPeerCategory = 0
	NetworkPeerCategoryProxy    NetworkPeerCategory = 1
	NetworkPeerCategoryProvider NetworkPeerCategory = 2
	NetworkPeerCategoryIsolated NetworkPeerCategory = 3
	NetworkPeerCategorySidecar  NetworkPeerCategory = 4
	// how a client of NetworkPeerCategoryClient is registered while its
	// network's peers are off, never what a profile says of it
	NetworkPeerCategoryUnlisted NetworkPeerCategory = 5
)

// NetworkPeerRegistryCategory is the category a connected top-level client is
// registered by, and whether it is registered, and so counted toward the
// network's concurrent_clients, at all: its profile's own while the network's
// peers are on. With peers off an ordinary client is counted and never listed,
// and on an Embed plan only a provider install is counted
// (networkClientsUncounted).
func NetworkPeerRegistryCategory(ctx context.Context, networkId server.Id, category NetworkPeerCategory, peersEnabled bool) (registryCategory NetworkPeerCategory, registered bool) {
	if peersEnabled || category == NetworkPeerCategoryProvider {
		return category, true
	}
	if networkClientsUncounted(ctx, networkId, peersEnabled) {
		return category, false
	}
	if category == NetworkPeerCategoryClient {
		return NetworkPeerCategoryUnlisted, true
	}
	return category, true
}

// networkClientsUncounted reports whether nothing counts the network's connected
// clients but its provider installs and intent connections, and so nothing
// refuses one: a network on an Embed plan whose peers are off. Its clients are
// the users of a business's own app, and its plan's create cap bounds them
// (owner decision 1539). Every other network is held to its plan's
// concurrent_clients, whatever its size. The Embed row is read through the
// process cache, and only for a network whose peers are off.
func networkClientsUncounted(ctx context.Context, networkId server.Id, peersEnabled bool) bool {
	if peersEnabled {
		return false
	}
	_, embed := networkClientLimitOverride(ctx, networkId)
	return embed
}

// use gob encoding for `networkPeerMeta` which is more compact than json
type networkPeerMeta struct {
	Peer *NetworkPeer
	// the resident that registered the peer, used to guard remove and refresh
	ResidentId server.Id
}

// note all keys for a network share the {np_<networkId>} hash tag
// so they can be used in the same pipeline and eval (clustered redis)

// hash: client id bytes -> gob `networkPeerMeta`
func networkPeerMetaKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}meta", networkId)
}

// zset: client id bytes scored by expiry unix milli
func networkPeerConnectedKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}connected", networkId)
}

// zset: client id bytes scored by disconnect unix milli
func networkPeerDisconnectedKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}disconnected", networkId)
}

// zset: proxy client id bytes scored by expiry unix milli. Proxy clients count
// toward a network's connected total but never appear in the peer list and get
// no events/markers/subscription, so they live in a separate zset that the
// client peer flow never reads. It also holds, scored by its expiry, the hold
// the concurrent client gate adds for each client it admits until the client
// registers (AdmitNetworkPeer): counted, never listed, and taken over by the
// registration, a listed client's or a provider install's removing it.
func networkPeerConnectedProxyKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}connected_proxy", networkId)
}

// zset: provider install client id bytes scored by expiry unix milli. Like
// proxy clients, provider installs are counted by the client limit rules but
// never appear in the peer list, so they live in their own zset.
func networkPeerConnectedProviderKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}connected_provider", networkId)
}

// the per-network version counter (PEERS2.md): INCR'd on every visible
// registry change, polled by readers. There is no events channel in v2.
func networkPeerEventIdKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}eid", networkId)
}

// PEERSSTREAMS2.md: per-member peer key. Each registered peer gets its own
// string key carrying the gob meta, TTL'd to the registration ttl, so redis
// keyspace notifications announce add / metadata change (`set`), clean remove
// (`del`), and silent death (`expired`) per peer. Heartbeat refresh extends
// the TTL with EXPIRE, whose `expire` notification readers ignore — a
// refresh is not a visible change. The meta hash and zsets remain the
// read/index model; these keys exist for the notification stream.
func networkPeerMemberKey(networkId server.Id, clientId server.Id) string {
	return fmt.Sprintf("{np_%s}p:%s", networkId, clientId)
}

// Per-client mutation fence for the denormalized peer registration. Add reads
// canonical provide modes only after planting this key; every registry
// mutation compares or advances it in the same Redis-slot transition. Keeping
// it as a TTL'd string, rather than a field in the per-network meta hash,
// bounds state for clients that leave an otherwise-active network.
func networkPeerMutationVersionKey(networkId server.Id, clientId server.Id) string {
	return fmt.Sprintf("{np_%s}mv:%s", networkId, clientId)
}

// A short-lived receipt makes one logical mutation replay-safe across both
// go-redis command retries and the server Redis wrapper's callback retries.
// The operation id is stable across optimistic-state retries.
func networkPeerMutationReceiptKey(networkId server.Id, operationId server.Id) string {
	return fmt.Sprintf("{np_%s}mr:%s", networkId, operationId)
}

// Set for networkPeerReleasedHold once a removed client's slot is released
// (releaseRemovedClientSlot). Each registration of a client in the network's
// registries checks it in the same script and adds nothing while it is set, so
// a registration already on its way at the release cannot take the slot back.
func networkPeerReleasedKey(networkId server.Id, clientId server.Id) string {
	return fmt.Sprintf("{np_%s}released:%s", networkId, clientId)
}

// How long a removed client's released slot refuses registrations. A
// registration comes only from a live connection of the client: its announce,
// or its resident's heartbeat while it holds a transport. The removal closes
// the client's transports at once, a transport that missed the close ends at
// its authorization lease's next renewal (session.AuthorizationLeaseDuration),
// and a heartbeat's call ends within the heartbeat interval (a quarter of
// connect's ExchangeResidentTtl). The hold covers all of them with room. A
// removed client never connects again, so it refuses no registration that
// counts.
const networkPeerReleasedHold = 10 * time.Minute

// Set for networkPeerLeftAclGroupHold once an ACL group change takes a client
// out of its old group's registry: "default" is the listed peer registry
// (isolateNetworkPeer), "isolated" the isolated registry
// (returnNetworkPeerToDefault). That registry's add checks it in the same
// script and adds nothing while it is set, so a registration of the old group
// already on its way at the change cannot put the client back beside its
// registration in the new group. The change deletes the mark of its new group
// in the same script, so the new group's registration lands at once, and a
// change back lands at once too.
func networkPeerLeftAclGroupKey(networkId server.Id, aclGroup string, clientId server.Id) string {
	return fmt.Sprintf("{np_%s}left_%s:%s", networkId, aclGroup, clientId)
}

// How long a registry refuses a client that left it by an ACL group change. A
// registration of the old group comes from the client's connection: its
// announce or registerWhenResident, which read the old group just before, or
// its resident's heartbeat, which polled the resident record just before the
// change retired it and whose call ends within the heartbeat interval (a
// quarter of connect's ExchangeResidentTtl). The resident's next poll finds
// its record gone and closes it. The hold covers all of them with room, and
// refuses nothing the client is still in.
const networkPeerLeftAclGroupHold = 10 * time.Minute

// NetworkPeerKeyEventPattern is the psubscribe pattern for the keyspace
// channels of ALL per-member peer keys on a db. One broad pattern per
// subscriber connection keeps the redis-side pattern-match cost O(1) per
// event; routing by network happens in-process (PEERSSTREAMS2.md §5.1).
func NetworkPeerKeyEventPattern(db int) string {
	return fmt.Sprintf("__keyspace@%d__:{np_*}p:*", db)
}

// ParseNetworkPeerKeyEvent extracts the network and client ids from a
// keyspace channel name matching `NetworkPeerKeyEventPattern`.
func ParseNetworkPeerKeyEvent(channel string) (networkId server.Id, clientId server.Id, ok bool) {
	i := strings.Index(channel, ":{np_")
	if i < 0 {
		return
	}
	rest := channel[i+len(":{np_"):]
	j := strings.Index(rest, "}p:")
	if j < 0 {
		return
	}
	networkId, err := server.ParseId(rest[:j])
	if err != nil {
		return
	}
	clientId, err = server.ParseId(rest[j+len("}p:"):])
	if err != nil {
		return
	}
	ok = true
	return
}

// GetNetworkPeerMember reads one peer's registration (the key-event delta
// read): the peer when registered, else nil.
func GetNetworkPeerMember(ctx context.Context, networkId server.Id, clientId server.Id) (peer *NetworkPeer) {
	member := string(clientId.Bytes())
	server.Redis(ctx, func(r server.RedisClient) {
		metaBytes, err := r.HGet(ctx, networkPeerMetaKey(networkId), member).Bytes()
		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}
		meta, _ := loadNetworkPeerMeta(metaBytes)
		if meta != nil {
			peer = meta.Peer
		}
	})
	return
}

func loadNetworkPeerMeta(metaBytes []byte) (*networkPeerMeta, error) {
	if len(metaBytes) == 0 {
		return nil, nil
	}
	var meta networkPeerMeta
	err := gob.NewDecoder(bytes.NewBuffer(metaBytes)).Decode(&meta)
	if err != nil {
		return nil, err
	}
	return &meta, nil
}

func (self *networkPeerMeta) Bytes() []byte {
	buf := bytes.NewBuffer(nil)
	err := gob.NewEncoder(buf).Encode(self)
	if err != nil {
		panic(err)
	}
	return buf.Bytes()
}

type NetworkPeerEventType int

const (
	NetworkPeerEventTypeUpdated NetworkPeerEventType = 1
	NetworkPeerEventTypeRemoved NetworkPeerEventType = 2
	NetworkPeerEventTypeReset   NetworkPeerEventType = 3
)

type NetworkPeerEvent struct {
	EventId int64
	// updated, removed, reset
	NetworkPeerEventType NetworkPeerEventType
	// for removed, the entries are disconnect markers
	Peers []*NetworkPeer
}

// how long a `NetworkPeersEnabled` decision is cached per network. The
// decision is derived from the active top-level client count, which changes
// only on client create and remove. While the creation cap is dark
// (enforce_concurrent_clients = false) a network can cross the limit in either
// direction, so a stale entry can delay a transition by up to the ttl: an
// under-limit network keeps peers for up to ttl after growing past the limit
// (bounded extra fan-out on the network's shard), and an over-limit network
// gains peers up to ttl after shrinking below it. Both are benign.
const networkPeersEnabledTtl = 5 * time.Minute

type networkPeersEnabledEntry struct {
	enabled    bool
	expireTime time.Time
}

// Concurrent callers share one source read per network until invalidation.
// Source reads hold no cache lock; unrelated networks and cached decisions
// remain independent of a slow read. Only successful reads populate the ttl.
type peersEnabledCache struct {
	stateLock          sync.Mutex
	entries            map[server.Id]networkPeersEnabledEntry
	networkIdLoadDones map[server.Id]chan struct{}
	nextSweepTime      time.Time
}

// Reads an already completed decision without starting source work.
func (self *peersEnabledCache) Get(networkId server.Id) (enabled bool, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.getWithLock(networkId)
}

// Expiration is checked on every lookup, including followers of a source read.
func (self *peersEnabledCache) getWithLock(networkId server.Id) (enabled bool, ok bool) {
	entry, ok := self.entries[networkId]
	if !ok {
		return false, false
	}
	if !time.Now().Before(entry.expireTime) {
		delete(self.entries, networkId)
		return false, false
	}
	return entry.enabled, true
}

// Coalesces cold or expired reads without sharing a caller's cancellation.
// A failed owner wakes followers to retry under their own contexts. Explicit
// invalidation wakes them immediately and fences the old owner's publication.
// The invalidated creator may return its snapshot only to its original caller.
func (self *peersEnabledCache) GetOrLoad(ctx context.Context, networkId server.Id, read func() bool) bool {
	for {
		server.Raise(ctx.Err())
		var enabled, cached, owner bool
		var done chan struct{}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			enabled, cached = self.getWithLock(networkId)
			if cached {
				return
			}
			done = self.networkIdLoadDones[networkId]
			if done == nil {
				done = make(chan struct{})
				if self.networkIdLoadDones == nil {
					self.networkIdLoadDones = map[server.Id]chan struct{}{}
				}
				self.networkIdLoadDones[networkId] = done
				owner = true
			}
		}()
		if cached {
			return enabled
		}
		if !owner {
			select {
			case <-ctx.Done():
				server.Raise(ctx.Err())
			case <-done:
			}
			continue
		}
		return func() (enabled bool) {
			completed := false
			defer func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				if self.networkIdLoadDones[networkId] == done {
					delete(self.networkIdLoadDones, networkId)
					if completed {
						self.putWithLock(networkId, enabled)
					}
					close(done)
				}
			}()
			enabled = read()
			completed = true
			return
		}()
	}
}

// Publishes a completed decision, retaining the original five-minute ttl.
func (self *peersEnabledCache) Put(networkId server.Id, enabled bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.putWithLock(networkId, enabled)
}

// Sweeps only completed entries; admitted source reads retain their own owners.
func (self *peersEnabledCache) putWithLock(networkId server.Id, enabled bool) {
	now := time.Now()
	// sweep expired entries at most once per ttl so the map stays bounded by
	// the networks seen in the last ttl
	if self.nextSweepTime.Before(now) {
		self.nextSweepTime = now.Add(networkPeersEnabledTtl)
		for networkId, entry := range self.entries {
			if entry.expireTime.Before(now) {
				delete(self.entries, networkId)
			}
		}
	}
	self.entries[networkId] = networkPeersEnabledEntry{
		enabled:    enabled,
		expireTime: now.Add(networkPeersEnabledTtl),
	}
}

// Fences an earlier source snapshot after a committed eligibility change.
func (self *peersEnabledCache) Remove(networkId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.entries, networkId)
	if done := self.networkIdLoadDones[networkId]; done != nil {
		delete(self.networkIdLoadDones, networkId)
		close(done)
	}
}

// Drops completed decisions and invalidates every in-progress generation.
func (self *peersEnabledCache) Clear() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	clear(self.entries)
	for networkId, done := range self.networkIdLoadDones {
		delete(self.networkIdLoadDones, networkId)
		close(done)
	}
}

var networkPeersEnabledCache = &peersEnabledCache{
	entries: map[server.Id]networkPeersEnabledEntry{},
}

// Testing_ClearNetworkPeersEnabledCache resets the process-local
// `NetworkPeersEnabled` cache, so a test can observe a count transition
// within the cache ttl
func Testing_ClearNetworkPeersEnabledCache() {
	networkPeersEnabledCache.Clear()
}

// networkPeersRecentAuthWindow bounds the NetworkPeersEnabled count to the
// network's recently-active top-level clients. auth_time refreshes on both auth
// AND connect (see ConnectNetworkClient), so "authed within the window" is the
// set of clients that have recently connected and could be polling the peer
// zsets — the set that actually drives the shard fan-out. It deliberately
// EXCLUDES dormant-but-active clients: a top-level client is retained up to
// TopLevelClientIdleExpiration (30 days) after its last auth/connect before the
// reaper marks it inactive, so a network can carry thousands of active rows that
// have not connected in months (identity churn — a fresh device_id per login —
// or leaked proxy-watchdog clients) while only a handful are live. Those dormant
// rows register no peers and drive no cost, so they must not trip the valve.
const networkPeersRecentAuthWindow = 14 * 24 * time.Hour

// The most recently active top-level clients of a network whose devices see each
// other in the peer list (NetworkPeersEnabled). It guards the list's fan-out and
// limits nobody: a network has as many devices as it likes (owner decision
// 1530), and those past it connect and count as any other.
const NetworkPeersMaxRecentClients = 100

// NetworkPeersEnabled returns whether the network is within the peer list's
// size (NetworkPeersMaxRecentClients), counting only RECENTLY-ACTIVE
// top-level clients (auth_time within networkPeersRecentAuthWindow). Networks
// above it (genuinely large concurrent fleets) get NO listed registrations
// or subscriptions: the v2 poll architecture has each connected top-level client
// full-read the network's connected/disconnected zsets + meta hash on every
// change, all on the single shard that owns the hash-tagged `{np_<networkId>}`
// keys, so the per-shard cost scales with the connected top-level client count —
// unbounded, it is O(size^2) fan-out on one shard (2026-07-17: an ~8,900-client
// network drove its shard to ~1,700 full-reads/sec and starved every other key
// on it).
//
// Counting ALL active top-level clients (the original valve) wrongly disabled
// the feature for any network that merely ACCUMULATED dormant top-level clients
// under the 30-day retention window, even when only two devices were ever
// connected. Bounding to the recent-auth working set fixes that without
// deactivating anything: dormant rows stay valid clients, they just no longer
// count against the peer valve. The window is a conservative over-count of the
// truly-connected set (it also includes clients that disconnected within the
// window), so it still errs toward disabling for genuinely busy networks.
//
// Provider installs (clients created with provide intent, a
// network_client_provider_intent row) are not counted: they never register as
// peers, so they add no fan-out, and a network with an embedded provider fleet
// keeps the peer list for its other clients. Isolated clients (a
// network_client_acl_group row) are excluded for the same reason.
//
// This valve is enforced INDEPENDENTLY of enforce_concurrent_clients: it only
// removes the peer list. The network's connected clients still count toward its
// plan's concurrent_clients: they register unlisted
// (NetworkPeerCategoryUnlisted), one sorted set entry each with no metadata,
// event or reader, so the limit holds for a network of any size (owner decisions
// 1515, 1530 and 1539). An Embed plan's do not (networkClientsUncounted).
// Concurrent cold callers share one source read per network, then cache its
// decision for `networkPeersEnabledTtl`. The limit bounds matching rows; the
// source can still scan rejected rows while evaluating the filters.
func NetworkPeersEnabled(ctx context.Context, networkId server.Id) bool {
	return networkPeersEnabledCache.GetOrLoad(ctx, networkId, func() bool {
		enabled := false
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
				SELECT COUNT(*) AS recent_top_level_client_count
				FROM (
					SELECT 1
					FROM network_client
					WHERE
						network_id = $1 AND
						active = true AND
						source_client_id IS NULL AND
						auth_time > $3 AND
						NOT EXISTS (
							SELECT 1 FROM network_client_provider_intent
							WHERE network_client_provider_intent.client_id = network_client.client_id
						) AND
						NOT EXISTS (
							SELECT 1 FROM network_client_acl_group
							WHERE
								network_client_acl_group.client_id = network_client.client_id AND
								network_client_acl_group.acl_group = 'isolated'
						)`+notDeclaredNoEgressSql()+`
					LIMIT $2
				) t
			`,
				networkId,
				NetworkPeersMaxRecentClients+1,
				server.NowUtc().Add(-networkPeersRecentAuthWindow),
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					recentTopLevelClientCount := 0
					server.Raise(result.Scan(&recentTopLevelClientCount))
					enabled = recentTopLevelClientCount <= NetworkPeersMaxRecentClients
				}
			})
		})
		return enabled
	})
}

// GetNetworkPeerProfile loads the network, top-level status, category, and
// identity metadata used to register a client in the peer registry, plus
// whether the network is enabled for peers (`NetworkPeersEnabled`, typically
// resolved from the process-local cache so no additional query is made).
// `peer` is nil when the client does not exist or is not active. `category` is
// proxy when the client has a hosted proxy device (a proxy_device_config row),
// provider for a provider install (a network_client_provider_intent row), and
// isolated for a client in the "isolated" ACL group (a network_client_acl_group
// row), in that order.
// `peersEnabled` is false whenever the client is not an active top-level client.
func GetNetworkPeerProfile(ctx context.Context, clientId server.Id) (networkId server.Id, topLevel bool, category NetworkPeerCategory, peer *NetworkPeer, peersEnabled bool) {
	networkId, topLevel, category, peer, peersEnabled, _ = getNetworkPeerProfile(ctx, clientId, false)
	return
}

// GetNetworkPeerProfile, with the client's §6.8 push marks from network_client_owner in the same
// query when readPushMarks, which only a binary linking MG0 may ask (sidecar_push_model.go). Without it
// the query is GetNetworkPeerProfile's as it always was.
func getNetworkPeerProfile(ctx context.Context, clientId server.Id, readPushMarks bool) (networkId server.Id, topLevel bool, category NetworkPeerCategory, peer *NetworkPeer, peersEnabled bool, pushMarks SidecarPushMarks) {
	// the owner row decides a declared sidecar's category wherever MG0 is linked
	// (DESIGN.md 20.8), in this query's one LEFT JOIN, so no query is added
	readDeclaration := server.SidecarMg0Linked()
	pushMarkColumns := ""
	pushMarkJoin := ""
	if readPushMarks || readDeclaration {
		pushMarkJoin = `
				LEFT JOIN network_client_owner ON
					network_client_owner.client_id = network_client.client_id`
	}
	if readPushMarks {
		pushMarkColumns = `,
					COALESCE(network_client_owner.strict_exp, false) AS strict_exp,
					COALESCE(network_client_owner.acl_enforcing, false) AS acl_enforcing`
	}
	if readDeclaration {
		pushMarkColumns += `,
					COALESCE(network_client_owner.declares_no_egress, false) AS declares_no_egress`
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					network_client.network_id,
					network_client.source_client_id,
					network_client.principal,
					device.device_name,
					device.device_spec,
					EXISTS (
						SELECT 1 FROM proxy_device_config
						WHERE proxy_device_config.client_id = network_client.client_id
					) AS is_proxy,
					EXISTS (
						SELECT 1 FROM network_client_provider_intent
						WHERE network_client_provider_intent.client_id = network_client.client_id
					) AS is_provider,
					EXISTS (
						SELECT 1 FROM network_client_acl_group
						WHERE
							network_client_acl_group.client_id = network_client.client_id AND
							network_client_acl_group.acl_group = 'isolated'
					) AS is_isolated`+pushMarkColumns+`
				FROM network_client
				LEFT JOIN device ON
					device.device_id = network_client.device_id`+pushMarkJoin+`
				WHERE
					network_client.client_id = $1 AND
					network_client.active = true
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var sourceClientId *server.Id
				var principal *string
				var deviceName *string
				var deviceSpec *string
				var isProxy bool
				var isProvider bool
				var isIsolated bool
				var declaresNoEgress bool
				destinations := []any{
					&networkId,
					&sourceClientId,
					&principal,
					&deviceName,
					&deviceSpec,
					&isProxy,
					&isProvider,
					&isIsolated,
				}
				if readPushMarks {
					destinations = append(destinations, &pushMarks.StrictExp, &pushMarks.AclEnforcing)
				}
				if readDeclaration {
					destinations = append(destinations, &declaresNoEgress)
				}
				server.Raise(result.Scan(destinations...))
				topLevel = sourceClientId == nil
				// only a top-level client takes a category of the registry's
				category = networkPeerCategory(isProxy, isProvider, topLevel && declaresNoEgress, isIsolated)
				peer = &NetworkPeer{
					ClientId: clientId,
				}
				if principal != nil {
					peer.Principal = *principal
				}
				if deviceName != nil {
					peer.DeviceName = *deviceName
				}
				if deviceSpec != nil {
					peer.DeviceSpec = *deviceSpec
				}
			}
		})

		if peer == nil {
			return
		}

		result, err = conn.Query(
			ctx,
			`
				SELECT role FROM network_client_role
				WHERE client_id = $1
				ORDER BY role
			`,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var role string
				server.Raise(result.Scan(&role))
				peer.Roles = append(peer.Roles, role)
			}
		})
	})

	if peer != nil {
		provideModes, err := GetProvideModes(ctx, clientId)
		if err == nil {
			peer.ProvideModes = sortedProvideModesList(provideModes)
		}
	}

	if topLevel && peer != nil {
		peersEnabled = NetworkPeersEnabled(ctx, networkId)
	}

	return
}

// networkPeerCategory resolves a client's registry category. A hosted proxy
// device and a provider install keep their own categories, which are already
// never listed. A declared no-egress sidecar's category wins over the ACL
// group, which only changes an ordinary client.
func networkPeerCategory(isProxy bool, isProvider bool, declaresNoEgress bool, isIsolated bool) NetworkPeerCategory {
	switch {
	case isProxy:
		return NetworkPeerCategoryProxy
	case isProvider:
		return NetworkPeerCategoryProvider
	case declaresNoEgress:
		return NetworkPeerCategorySidecar
	case isIsolated:
		return NetworkPeerCategoryIsolated
	default:
		return NetworkPeerCategoryClient
	}
}

// The clause a top-level client count adds where MG0 is linked, so a declared
// no-egress sidecar never counts toward the create cap or the peer valve
// (DESIGN.md 20.8). Empty on a release leg, which has no owner table.
func notDeclaredNoEgressSql() string {
	return notDeclaredNoEgressClientSql("network_client.client_id")
}

// notDeclaredNoEgressSql for a query whose client id is clientIdColumn, a
// column name of the caller's own query, never input.
func notDeclaredNoEgressClientSql(clientIdColumn string) string {
	if !server.SidecarMg0Linked() {
		return ""
	}
	return ` AND
						NOT EXISTS (
							SELECT 1 FROM network_client_owner
							WHERE
								network_client_owner.client_id = ` + clientIdColumn + ` AND
								network_client_owner.declares_no_egress
						)`
}

func sortedProvideModesList(provideModes map[ProvideMode]bool) []ProvideMode {
	provideModesList := []ProvideMode{}
	for provideMode, allow := range provideModes {
		if allow {
			provideModesList = append(provideModesList, provideMode)
		}
	}
	slices.Sort(provideModesList)
	return provideModesList
}

const (
	networkPeerMutationRetryDelay  = 5 * time.Millisecond
	networkPeerMutationMaxAttempts = 16
	networkPeerMutationReceiptTtl  = 5 * time.Minute
)

// One optimistic read used by the exact-value Lua comparisons. A pipeline read
// may race another writer, but no torn pair can pass the later comparison.
type networkPeerMutationState struct {
	metaBytes          []byte
	hasMeta            bool
	mutationVersion    int64
	hasMutationVersion bool
}

// Returns an independent profile for registry storage. In particular, an Add
// retry must not rewrite the caller's stale ProvideModes slice while replacing
// it with the canonical sorted value.
func cloneNetworkPeer(peer *NetworkPeer) *NetworkPeer {
	clonedPeer := *peer
	clonedPeer.ProvideModes = slices.Clone(peer.ProvideModes)
	clonedPeer.Roles = slices.Clone(peer.Roles)
	if peer.DisconnectTime != nil {
		disconnectTime := *peer.DisconnectTime
		clonedPeer.DisconnectTime = &disconnectTime
	}
	return &clonedPeer
}

// Captures the two values every ownership-sensitive mutation compares in its
// Lua transition. Missing version is valid for registrations written by a
// pre-fence binary and is distinct from version zero.
func getNetworkPeerMutationState(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
) (state networkPeerMutationState) {
	member := string(clientId.Bytes())
	server.Redis(ctx, func(r server.RedisClient) {
		pipe := r.Pipeline()
		metaCmd := pipe.HGet(ctx, networkPeerMetaKey(networkId), member)
		mutationVersionCmd := pipe.Get(ctx, networkPeerMutationVersionKey(networkId, clientId))
		_, err := pipe.Exec(ctx)
		if err != nil && err != server.RedisNil {
			panic(err)
		}

		metaBytes, err := metaCmd.Bytes()
		if err != nil && err != server.RedisNil {
			panic(err)
		}
		if err == nil {
			state.metaBytes = metaBytes
			state.hasMeta = true
		}

		mutationVersion, err := mutationVersionCmd.Int64()
		if err != nil && err != server.RedisNil {
			panic(err)
		}
		if err == nil {
			state.mutationVersion = mutationVersion
			state.hasMutationVersion = true
		}
	})
	return
}

// Rate-limits a conflicting mutation retry and makes cancellation one bound
// when a peer is changing continuously.
func waitNetworkPeerMutationRetry(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(networkPeerMutationRetryDelay):
		return true
	}
}

// Runs a conflicting optimistic mutation only a finite number of times. The
// attempt callback returns true for every terminal outcome, including a
// guarded no-op; false means its exact-value comparison lost a race.
func retryNetworkPeerMutation(ctx context.Context, attempt func() bool) bool {
	for attemptIndex := 0; attemptIndex < networkPeerMutationMaxAttempts; attemptIndex++ {
		if attempt() {
			return true
		}
		if attemptIndex+1 == networkPeerMutationMaxAttempts || !waitNetworkPeerMutationRetry(ctx) {
			return false
		}
	}
	return false
}

// Plants the intent observed by provide-mode updates before Add reads the
// canonical modes. Its TTL is refreshed so a slow but live registration does
// not lose the fence between the read and commit.
func prepareNetworkPeerMutation(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
) (mutationVersion int64) {
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		mutationVersion, err = r.Eval(
			ctx,
			`
			local mutation_version_key = KEYS[1]
			local key_ttl_seconds = ARGV[1]

			local mutation_version = redis.call('GET', mutation_version_key)
			if mutation_version == false then
				redis.call('SET', mutation_version_key, 0, 'EX', key_ttl_seconds)
				return 0
			end
			redis.call('EXPIRE', mutation_version_key, key_ttl_seconds)
			return tonumber(mutation_version)
			`,
			[]string{networkPeerMutationVersionKey(networkId, clientId)},
			int64(networkPeerKeyTtl/time.Second),
		).Int64()
		if err != nil {
			panic(err)
		}
	})
	return
}

// Registers one member at the expected mutation version, unless the client's
// slot was released (networkPeerReleasedKey) or the client left the default
// ACL group (networkPeerLeftAclGroupKey): 1 registered, 0 the version moved, 2
// refused. The member's provider intent exempt index entry follows its
// connected entry (provider_intent_exempt_index.go), and the registration takes
// over the hold its nomination's gate left in the hosted proxy zset
// (AdmitNetworkPeer) and the entry it had while the network's peers were off
// (AddNetworkUnlistedPeer), so the member counts once.
var networkPeerAddLua = fmt.Sprintf(`%s
local meta_key = KEYS[1]
local member_key = KEYS[2]
local connected_key = KEYS[3]
local disconnected_key = KEYS[4]
local event_id_key = KEYS[5]
local mutation_version_key = KEYS[6]
local mutation_receipt_key = KEYS[7]
local exempt_key = KEYS[8]
local pi_key = KEYS[9]
local present_key = KEYS[10]
local expire_key = KEYS[11]
local released_key = KEYS[12]
local left_key = KEYS[13]
local proxy_key = KEYS[14]
local provider_key = KEYS[15]

local member = ARGV[1]
local expected_mutation_version = ARGV[2]
local meta = ARGV[3]
local expiry_ms = ARGV[4]
local member_ttl_ms = ARGV[5]
local key_ttl_seconds = ARGV[6]
local receipt_ttl_seconds = ARGV[7]

local previous_result = redis.call('GET', mutation_receipt_key)
if previous_result ~= false then
	return tonumber(previous_result)
end

if redis.call('EXISTS', released_key) == 1 or redis.call('EXISTS', left_key) == 1 then
	return 2
end

if redis.call('GET', mutation_version_key) ~= expected_mutation_version then
	return 0
end

redis.call('HSET', meta_key, member, meta)
redis.call('SET', member_key, meta, 'PX', member_ttl_ms)
redis.call('ZADD', connected_key, expiry_ms, member)
redis.call('ZREM', proxy_key, member)
redis.call('ZREM', provider_key, member)
redis.call('ZREM', exempt_key, 'p' .. member)
redis.call('ZREM', disconnected_key, member)
redis.call('INCR', mutation_version_key)
redis.call('INCR', event_id_key)
sync_exempt_index(exempt_key, 'c', connected_key, pi_key, present_key, expire_key, member, key_ttl_seconds)

redis.call('EXPIRE', meta_key, key_ttl_seconds)
redis.call('EXPIRE', connected_key, key_ttl_seconds)
redis.call('EXPIRE', disconnected_key, key_ttl_seconds)
redis.call('EXPIRE', mutation_version_key, key_ttl_seconds)
redis.call('EXPIRE', event_id_key, key_ttl_seconds)
redis.call('SET', mutation_receipt_key, 1, 'EX', receipt_ttl_seconds)
return 1
`, providerIntentExemptSyncLua)

// Run by sha, since the body carries the exempt index sync.
var networkPeerAddScript = redis.NewScript(networkPeerAddLua)

// Commits one registration only if no provide update or lifecycle mutation
// occurred since canonical modes were loaded. A client whose slot was released,
// or that left the default ACL group, is not registered (refused), whatever
// its version.
func addNetworkPeerAtMutationVersion(
	ctx context.Context,
	networkId server.Id,
	peer *NetworkPeer,
	residentId server.Id,
	ttl time.Duration,
	expectedMutationVersion int64,
	operationId server.Id,
	pruneOperationId server.Id,
) (added bool, refused bool) {
	meta := &networkPeerMeta{
		Peer:       peer,
		ResidentId: residentId,
	}
	metaBytes := meta.Bytes()
	member := string(peer.ClientId.Bytes())
	expiryMs := server.NowUtc().Add(ttl).UnixMilli()

	server.Redis(ctx, func(r server.RedisClient) {
		addedInt, err := networkPeerAddScript.Run(
			ctx,
			r,
			[]string{
				networkPeerMetaKey(networkId),
				networkPeerMemberKey(networkId, peer.ClientId),
				networkPeerConnectedKey(networkId),
				networkPeerDisconnectedKey(networkId),
				networkPeerEventIdKey(networkId),
				networkPeerMutationVersionKey(networkId, peer.ClientId),
				networkPeerMutationReceiptKey(networkId, operationId),
				providerIntentExemptKey(networkId),
				providerIntentKey(networkId),
				providerIntentPresentKey(networkId),
				providerIntentExpireKey(networkId),
				networkPeerReleasedKey(networkId, peer.ClientId),
				networkPeerLeftAclGroupKey(networkId, NetworkClientAclGroupDefault, peer.ClientId),
				networkPeerConnectedProxyKey(networkId),
				networkPeerConnectedProviderKey(networkId),
			},
			member,
			expectedMutationVersion,
			metaBytes,
			expiryMs,
			ttl.Milliseconds(),
			int64(networkPeerKeyTtl/time.Second),
			int64(networkPeerMutationReceiptTtl/time.Second),
		).Int()
		if err != nil {
			panic(err)
		}
		added = addedInt == 1
		refused = addedInt == 2
		if added {
			pruneNetworkPeers(ctx, r, networkId, pruneOperationId)
		}
	})
	return
}

// The loader boundary keeps the ordering test deterministic without a
// package-global hook. Production supplies GetProvideModes; a test can stop
// the first load after the intent fence has been planted.
func addNetworkPeerWithProvideModesLoader(
	ctx context.Context,
	networkId server.Id,
	peer *NetworkPeer,
	residentId server.Id,
	ttl time.Duration,
	loadProvideModes func() (map[ProvideMode]bool, error),
) (added bool) {
	operationId := server.NewId()
	pruneOperationId := server.NewId()
	retryNetworkPeerMutation(ctx, func() bool {
		mutationVersion := prepareNetworkPeerMutation(ctx, networkId, peer.ClientId)
		provideModes, err := loadProvideModes()
		server.Raise(err)

		registeredPeer := cloneNetworkPeer(peer)
		registeredPeer.ProvideModes = sortedProvideModesList(provideModes)
		var refused bool
		added, refused = addNetworkPeerAtMutationVersion(
			ctx,
			networkId,
			registeredPeer,
			residentId,
			ttl,
			mutationVersion,
			operationId,
			pruneOperationId,
		)
		// a refusal is terminal: no later attempt registers the client
		return added || refused
	})
	return
}

// Registers a connected top-level client and publishes an updated event. The
// provide modes in `peer` are only a profile snapshot: registration reloads
// their canonical value behind the mutation fence so a concurrent SetProvide
// cannot be overwritten by a stale announce.
func AddNetworkPeer(
	ctx context.Context,
	networkId server.Id,
	peer *NetworkPeer,
	residentId server.Id,
	ttl time.Duration,
) {
	addNetworkPeerWithProvideModesLoader(ctx, networkId, peer, residentId, ttl, func() (map[ProvideMode]bool, error) {
		return GetProvideModes(ctx, peer.ClientId)
	})
}

// Extends one exact registration. The member's provider intent exempt index
// entry follows its connected entry (provider_intent_exempt_index.go).
var networkPeerRefreshLua = fmt.Sprintf(`%s
local meta_key = KEYS[1]
local member_key = KEYS[2]
local connected_key = KEYS[3]
local disconnected_key = KEYS[4]
local mutation_version_key = KEYS[5]
local exempt_key = KEYS[6]
local pi_key = KEYS[7]
local present_key = KEYS[8]
local expire_key = KEYS[9]

local member = ARGV[1]
local expected_meta = ARGV[2]
local expected_version_exists = ARGV[3] == '1'
local expected_version = ARGV[4]
local expiry_ms = ARGV[5]
local member_ttl_ms = ARGV[6]
local key_ttl_seconds = ARGV[7]

if redis.call('HGET', meta_key, member) ~= expected_meta then
	return 0
end
local mutation_version = redis.call('GET', mutation_version_key)
if expected_version_exists then
	if mutation_version == false or mutation_version ~= expected_version then
		return 0
	end
elseif mutation_version ~= false then
	return 0
end

local member_meta = redis.call('GET', member_key)
local member_ttl = redis.call('PTTL', member_key)
if member_meta == false or member_meta ~= expected_meta or member_ttl <= 0 then
	return 2
end

if mutation_version == false then
	redis.call('SET', mutation_version_key, 0, 'EX', key_ttl_seconds)
end
redis.call('ZADD', connected_key, expiry_ms, member)
sync_exempt_index(exempt_key, 'c', connected_key, pi_key, present_key, expire_key, member, key_ttl_seconds)
redis.call('PEXPIRE', member_key, member_ttl_ms)
redis.call('EXPIRE', meta_key, key_ttl_seconds)
redis.call('EXPIRE', connected_key, key_ttl_seconds)
redis.call('EXPIRE', disconnected_key, key_ttl_seconds)
redis.call('EXPIRE', mutation_version_key, key_ttl_seconds)
return 1
`, providerIntentExemptSyncLua)

// Run by sha, since the body carries the exempt index sync.
var networkPeerRefreshScript = redis.NewScript(networkPeerRefreshLua)

// Extends one exact registration without producing a visible event. A missing
// member key is a lost registration, not permission to recreate metadata read
// before a concurrent replacement.
func refreshNetworkPeerAtMutationState(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	ttl time.Duration,
	state networkPeerMutationState,
	pruneOperationId server.Id,
) (refreshed bool, conflict bool) {
	member := string(clientId.Bytes())
	expiryMs := server.NowUtc().Add(ttl).UnixMilli()
	hasMutationVersionInt := 0
	if state.hasMutationVersion {
		hasMutationVersionInt = 1
	}

	server.Redis(ctx, func(r server.RedisClient) {
		refreshedInt, err := networkPeerRefreshScript.Run(
			ctx,
			r,
			[]string{
				networkPeerMetaKey(networkId),
				networkPeerMemberKey(networkId, clientId),
				networkPeerConnectedKey(networkId),
				networkPeerDisconnectedKey(networkId),
				networkPeerMutationVersionKey(networkId, clientId),
				providerIntentExemptKey(networkId),
				providerIntentKey(networkId),
				providerIntentPresentKey(networkId),
				providerIntentExpireKey(networkId),
			},
			member,
			state.metaBytes,
			hasMutationVersionInt,
			state.mutationVersion,
			expiryMs,
			ttl.Milliseconds(),
			int64(networkPeerKeyTtl/time.Second),
		).Int()
		if err != nil {
			panic(err)
		}
		refreshed = refreshedInt == 1
		conflict = refreshedInt == 0
		if refreshed {
			pruneNetworkPeers(ctx, r, networkId, pruneOperationId)
		}
	})
	return
}

// Extends the connected expiry only while the exact resident registration is
// still current. False tells the caller to load a fresh profile and re-add.
func RefreshNetworkPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	residentId server.Id,
	ttl time.Duration,
) (ok bool) {
	pruneOperationId := server.NewId()
	retryNetworkPeerMutation(ctx, func() bool {
		state := getNetworkPeerMutationState(ctx, networkId, clientId)
		meta, err := loadNetworkPeerMeta(state.metaBytes)
		server.Raise(err)
		if meta == nil || meta.ResidentId != residentId {
			return true
		}
		refreshed, conflict := refreshNetworkPeerAtMutationState(
			ctx,
			networkId,
			clientId,
			ttl,
			state,
			pruneOperationId,
		)
		if refreshed {
			ok = true
			return true
		}
		if !conflict {
			return true
		}
		return false
	})
	return
}

// Removes one exact registration, advances its mutation fence, and publishes
// a disconnect marker in one transition.
func removeNetworkPeerAtMutationState(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	state networkPeerMutationState,
	operationId server.Id,
) (removed bool) {
	member := string(clientId.Bytes())
	disconnectTimeMs := server.NowUtc().UnixMilli()
	hasMutationVersionInt := 0
	if state.hasMutationVersion {
		hasMutationVersionInt = 1
	}

	server.Redis(ctx, func(r server.RedisClient) {
		removedInt, err := r.Eval(
			ctx,
			`
			local meta_key = KEYS[1]
			local member_key = KEYS[2]
			local connected_key = KEYS[3]
			local disconnected_key = KEYS[4]
			local event_id_key = KEYS[5]
			local mutation_version_key = KEYS[6]
			local mutation_receipt_key = KEYS[7]
			local exempt_key = KEYS[8]

			local member = ARGV[1]
			local expected_meta = ARGV[2]
			local expected_version_exists = ARGV[3] == '1'
			local expected_version = ARGV[4]
			local disconnect_time_ms = ARGV[5]
			local key_ttl_seconds = ARGV[6]
			local receipt_ttl_seconds = ARGV[7]

			local previous_result = redis.call('GET', mutation_receipt_key)
			if previous_result ~= false then
				return tonumber(previous_result)
			end

			if redis.call('HGET', meta_key, member) ~= expected_meta then
				return 0
			end
			local mutation_version = redis.call('GET', mutation_version_key)
			if expected_version_exists then
				if mutation_version == false or mutation_version ~= expected_version then
					return 0
				end
			elseif mutation_version ~= false then
				return 0
			end

			if mutation_version == false then
				redis.call('SET', mutation_version_key, 0, 'EX', key_ttl_seconds)
			end
			redis.call('INCR', mutation_version_key)
			redis.call('HDEL', meta_key, member)
			redis.call('DEL', member_key)
			redis.call('ZREM', connected_key, member)
			-- the provider intent exempt index entry leaves with the connected entry
			redis.call('ZREM', exempt_key, 'c' .. member)
			redis.call('ZADD', disconnected_key, disconnect_time_ms, member)
			redis.call('INCR', event_id_key)

			redis.call('EXPIRE', meta_key, key_ttl_seconds)
			redis.call('EXPIRE', connected_key, key_ttl_seconds)
			redis.call('EXPIRE', disconnected_key, key_ttl_seconds)
			redis.call('EXPIRE', mutation_version_key, key_ttl_seconds)
			redis.call('EXPIRE', event_id_key, key_ttl_seconds)
			redis.call('SET', mutation_receipt_key, 1, 'EX', receipt_ttl_seconds)
			return 1
			`,
			[]string{
				networkPeerMetaKey(networkId),
				networkPeerMemberKey(networkId, clientId),
				networkPeerConnectedKey(networkId),
				networkPeerDisconnectedKey(networkId),
				networkPeerEventIdKey(networkId),
				networkPeerMutationVersionKey(networkId, clientId),
				networkPeerMutationReceiptKey(networkId, operationId),
				providerIntentExemptKey(networkId),
			},
			member,
			state.metaBytes,
			hasMutationVersionInt,
			state.mutationVersion,
			disconnectTimeMs,
			int64(networkPeerKeyTtl/time.Second),
			int64(networkPeerMutationReceiptTtl/time.Second),
		).Int()
		if err != nil {
			panic(err)
		}
		removed = removedInt == 1
	})
	return
}

// Removes a peer only while the exact resident registration read here is
// current, so a delayed teardown cannot delete a replacement.
func RemoveNetworkPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	residentId server.Id,
) {
	operationId := server.NewId()
	retryNetworkPeerMutation(ctx, func() bool {
		state := getNetworkPeerMutationState(ctx, networkId, clientId)
		meta, err := loadNetworkPeerMeta(state.metaBytes)
		server.Raise(err)
		if meta == nil || meta.ResidentId != residentId {
			return true
		}
		if removeNetworkPeerAtMutationState(ctx, networkId, clientId, state, operationId) {
			return true
		}
		return false
	})
}

// releaseRemovedClientSlot drops a removed client from the network's connected
// registries at once, so the slot it held of the concurrent client limit is free
// for the next connection: the device a user adds by removing this one (the
// apps' device list), or the one a sign-out makes room for. The removal closes
// the client's transports (CLIENTCLOSE.md), but its resident ends only at its
// idle ttl, and its registration expired up to ExchangeResidentTtl after its
// last refresh. Until then the slot stayed taken, and the added device's dial
// was refused again into a new hold of 15 minutes or more.
//
// A removed client is inactive and can no longer connect, so no registration of
// it is a live one to keep: its peer registration goes whatever resident made
// it, under the client's mutation fence and with the disconnect marker the peer
// list reads, and its hosted proxy, isolated and provider registrations go from
// their zsets.
//
// The removal has committed, so the slot is freed whatever becomes of the
// caller: a request that ended as its answer was on its way would otherwise
// leave it taken until the registration expires.
//
// The slot is released first (networkPeerReleasedKey). Until the removal's
// close reaches the client's connection, its announce or its resident's
// heartbeat (hosted proxy, isolated, provider install, intent count) can still
// be on its way, and one that landed after the removals took the slot back until
// its ttl. Each registration checks the release in its script, so one that
// lands after it adds nothing, and one that landed before goes with the
// removals below. So does a slot kept for the client past its connection
// (provider_intent_slot_keep.go).
func releaseRemovedClientSlot(ctx context.Context, networkId server.Id, clientId server.Id) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), server.TxPostCommitTimeout)
	defer cancel()
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.Set(ctx, networkPeerReleasedKey(networkId, clientId), 1, networkPeerReleasedHold).Err())
	})
	operationId := server.NewId()
	retryNetworkPeerMutation(ctx, func() bool {
		state := getNetworkPeerMutationState(ctx, networkId, clientId)
		meta, err := loadNetworkPeerMeta(state.metaBytes)
		server.Raise(err)
		if meta == nil {
			return true
		}
		return removeNetworkPeerAtMutationState(ctx, networkId, clientId, state, operationId)
	})
	RemoveNetworkProxyPeer(ctx, networkId, clientId)
	RemoveNetworkProviderPeer(ctx, networkId, clientId)
	removeNetworkPeerStorePlace(ctx, networkId, clientId)
	releaseProviderIntentKeptSlot(ctx, networkId, clientId)
}

// Deletes what the peer registry keeps of clientIds, clients of a deleted network, each under a key of its own.
func removeDeletedNetworkClientPeerState(ctx context.Context, networkId server.Id, clientIds []server.Id) {
	forEachReapedClientRedisChunk(clientIds, func(chunk []server.Id) {
		keys := []string{}
		for _, clientId := range chunk {
			keys = append(keys,
				networkPeerMemberKey(networkId, clientId),
				networkPeerMutationVersionKey(networkId, clientId),
				networkPeerReleasedKey(networkId, clientId),
				networkPeerLeftAclGroupKey(networkId, "default", clientId),
				networkPeerLeftAclGroupKey(networkId, "isolated", clientId),
			)
		}
		// one network's keys share a slot
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, keys...).Err())
		})
	})
}

// Deletes the peer registry of a deleted network that has no client left: who was connected, who left and who may
// connect.
func removeDeletedNetworkPeerState(ctx context.Context, networkId server.Id) {
	keys := append(networkPeerAdmitKeys(networkId),
		providerIntentKeptSlotKey(networkId),
		networkPeerMetaKey(networkId),
		networkPeerDisconnectedKey(networkId),
		networkPeerEventIdKey(networkId),
	)
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.Del(ctx, keys...).Err())
	})
}

// Registers or refreshes one hosted proxy or isolated client unless its slot
// was released (networkPeerReleasedKey) or, for an isolated client only, it
// left the isolated ACL group (networkPeerLeftAclGroupKey, the optional third
// key), then ages out the expired entries, piggybacked on proxy peer activity
// as pruneNetworkPeers is for clients. Returns 1 when registered.
const networkPeerAddProxyLua = `
local proxy_key = KEYS[1]
local released_key = KEYS[2]
local left_key = KEYS[3]

local member = ARGV[1]
local expiry_ms = ARGV[2]
local now = ARGV[3]
local key_ttl_seconds = ARGV[4]

if redis.call('EXISTS', released_key) == 1 then
	return 0
end
if left_key ~= nil and redis.call('EXISTS', left_key) == 1 then
	return 0
end
redis.call('ZADD', proxy_key, expiry_ms, member)
redis.call('EXPIRE', proxy_key, key_ttl_seconds)
redis.call('ZREMRANGEBYSCORE', proxy_key, '-inf', now)
return 1
`

var networkPeerAddProxyScript = redis.NewScript(networkPeerAddProxyLua)

// AddNetworkProxyPeer registers a connected hosted proxy client. Proxy clients
// count toward the network's connected total but never appear in the peer list
// and emit no events; they live in a separate zset (see
// networkPeerConnectedProxyKey). Refresh by calling again with a fresh ttl.
// The hold the client's nomination's gate left is the same entry, which this
// write refreshes as the registration (AdmitNetworkPeer).
func AddNetworkProxyPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	ttl time.Duration,
) {
	addNetworkProxyZsetPeer(ctx, networkId, clientId, ttl, []string{
		networkPeerConnectedProxyKey(networkId),
		networkPeerReleasedKey(networkId, clientId),
	})
}

// Runs networkPeerAddProxyLua with its keys.
func addNetworkProxyZsetPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	ttl time.Duration,
	keys []string,
) {
	member := string(clientId.Bytes())
	now := server.NowUtc()

	server.Redis(ctx, func(r server.RedisClient) {
		err := networkPeerAddProxyScript.Run(
			ctx,
			r,
			keys,
			member,
			now.Add(ttl).UnixMilli(),
			now.UnixMilli(),
			int64(networkPeerKeyTtl/time.Second),
		).Err()
		if err != nil {
			panic(err)
		}
	})
}

// RemoveNetworkProxyPeer removes a connected hosted proxy client.
func RemoveNetworkProxyPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
) {
	member := string(clientId.Bytes())
	server.Redis(ctx, func(r server.RedisClient) {
		err := r.ZRem(ctx, networkPeerConnectedProxyKey(networkId), member).Err()
		if err != nil {
			panic(err)
		}
	})
}

// AddNetworkIsolatedPeer registers a connected isolated client (ACL group
// "isolated"). It shares the hosted proxy zset: counted toward the network's
// connected total and the concurrent connection limit, never listed, and no
// events. Refresh by calling again with a fresh ttl. A client that has just
// returned to the default group (returnNetworkPeerToDefault) is not
// registered.
func AddNetworkIsolatedPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	ttl time.Duration,
) {
	addNetworkProxyZsetPeer(ctx, networkId, clientId, ttl, []string{
		networkPeerConnectedProxyKey(networkId),
		networkPeerReleasedKey(networkId, clientId),
		networkPeerLeftAclGroupKey(networkId, NetworkClientAclGroupIsolated, clientId),
	})
}

// RemoveNetworkIsolatedPeer removes a connected isolated client.
func RemoveNetworkIsolatedPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
) {
	RemoveNetworkProxyPeer(ctx, networkId, clientId)
}

// AddNetworkSidecarPeer registers a connected device whose client is a
// sidecar's own and declares no egress. It shares the hosted proxy zset too, for
// the same reason, whatever the client's ACL group. Refresh by calling again
// with a fresh ttl.
func AddNetworkSidecarPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	ttl time.Duration,
) {
	AddNetworkProxyPeer(ctx, networkId, clientId, ttl)
}

// RemoveNetworkSidecarPeer removes a connected device of AddNetworkSidecarPeer.
func RemoveNetworkSidecarPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
) {
	RemoveNetworkProxyPeer(ctx, networkId, clientId)
}

// returnNetworkPeerToDefault removes a client from the isolated registry when
// it returns to the "default" ACL group. In the same script the isolated
// registry starts refusing the client (networkPeerLeftAclGroupKey), so an
// isolated registration on its way at the change adds nothing, and the listed
// registry stops refusing it, so its next connection registers it as a listed
// peer at once.
func returnNetworkPeerToDefault(ctx context.Context, networkId server.Id, clientId server.Id) {
	member := string(clientId.Bytes())
	server.Redis(ctx, func(r server.RedisClient) {
		err := r.Eval(
			ctx,
			`
			local isolated_key = KEYS[1]
			local left_isolated_key = KEYS[2]
			local left_default_key = KEYS[3]

			local member = ARGV[1]
			local left_hold_seconds = ARGV[2]

			redis.call('SET', left_isolated_key, 1, 'EX', left_hold_seconds)
			redis.call('DEL', left_default_key)
			redis.call('ZREM', isolated_key, member)
			return 1
			`,
			[]string{
				networkPeerConnectedProxyKey(networkId),
				networkPeerLeftAclGroupKey(networkId, NetworkClientAclGroupIsolated, clientId),
				networkPeerLeftAclGroupKey(networkId, NetworkClientAclGroupDefault, clientId),
			},
			member,
			int64(networkPeerLeftAclGroupHold/time.Second),
		).Err()
		if err != nil && err != server.RedisNil {
			panic(err)
		}
	})
}

// isolateNetworkPeer removes a client from the listed peer registry when it
// joins the "isolated" ACL group: its meta, member key, connected entry and any
// disconnect marker go, so it is reported neither connected nor recently
// disconnected. It advances the client's mutation fence, so an in-flight add or
// refresh read from before cannot commit afterward, and bumps the version so
// polling listeners full-read without it; the member key's `del` announces it
// to key-event listeners. A connected client is moved to the isolated zset with
// its remaining ttl, so it stays counted until its resident retires.
//
// The listed registry starts refusing the client in the same script
// (networkPeerLeftAclGroupKey): a listed registration whose profile was read
// before the change reads the advanced fence after it, so the fence alone would
// let it list the isolated client again. The isolated registry stops refusing
// it, so its next connection registers it as isolated at once.
func isolateNetworkPeer(ctx context.Context, networkId server.Id, clientId server.Id) {
	member := string(clientId.Bytes())
	server.Redis(ctx, func(r server.RedisClient) {
		err := r.Eval(
			ctx,
			`
			local meta_key = KEYS[1]
			local member_key = KEYS[2]
			local connected_key = KEYS[3]
			local disconnected_key = KEYS[4]
			local event_id_key = KEYS[5]
			local mutation_version_key = KEYS[6]
			local isolated_key = KEYS[7]
			local exempt_key = KEYS[8]
			local left_default_key = KEYS[9]
			local left_isolated_key = KEYS[10]

			local member = ARGV[1]
			local key_ttl_seconds = ARGV[2]
			local left_hold_seconds = ARGV[3]

			redis.call('SET', left_default_key, 1, 'EX', left_hold_seconds)
			redis.call('DEL', left_isolated_key)

			local expiry = redis.call('ZSCORE', connected_key, member)
			local listed = redis.call('HEXISTS', meta_key, member) == 1 or expiry ~= false or
				redis.call('ZSCORE', disconnected_key, member) ~= false

			if redis.call('GET', mutation_version_key) == false then
				redis.call('SET', mutation_version_key, 0, 'EX', key_ttl_seconds)
			end
			redis.call('INCR', mutation_version_key)
			redis.call('EXPIRE', mutation_version_key, key_ttl_seconds)

			if not listed then
				return 0
			end

			redis.call('HDEL', meta_key, member)
			redis.call('DEL', member_key)
			redis.call('ZREM', connected_key, member)
			-- the provider intent exempt index entry leaves with the connected
			-- entry; the isolated zset is always counted as normal
			redis.call('ZREM', exempt_key, 'c' .. member)
			redis.call('ZREM', disconnected_key, member)
			if expiry ~= false then
				redis.call('ZADD', isolated_key, expiry, member)
				redis.call('EXPIRE', isolated_key, key_ttl_seconds)
			end
			redis.call('INCR', event_id_key)
			redis.call('EXPIRE', event_id_key, key_ttl_seconds)
			return 1
			`,
			[]string{
				networkPeerMetaKey(networkId),
				networkPeerMemberKey(networkId, clientId),
				networkPeerConnectedKey(networkId),
				networkPeerDisconnectedKey(networkId),
				networkPeerEventIdKey(networkId),
				networkPeerMutationVersionKey(networkId, clientId),
				networkPeerConnectedProxyKey(networkId),
				providerIntentExemptKey(networkId),
				networkPeerLeftAclGroupKey(networkId, NetworkClientAclGroupDefault, clientId),
				networkPeerLeftAclGroupKey(networkId, NetworkClientAclGroupIsolated, clientId),
			},
			member,
			int64(networkPeerKeyTtl/time.Second),
			int64(networkPeerLeftAclGroupHold/time.Second),
		).Err()
		if err != nil && err != server.RedisNil {
			panic(err)
		}
	})
}

// GetNetworkConnectedCount returns the number of connected top-level clients of
// a network, counting ordinary clients, hosted proxy clients and provider
// installs, and the clients the concurrent client gate admitted that have not
// registered yet, by their holds (AdmitNetworkPeer). This is the combined
// connected total a client+proxy quota would enforce against; it is exposed for
// accounting and not enforced here.
func GetNetworkConnectedCount(ctx context.Context, networkId server.Id) (count int) {
	server.Redis(ctx, func(r server.RedisClient) {
		nowMs := server.NowUtc().UnixMilli()
		// count only entries whose expiry is still in the future
		liveMin := strconv.FormatInt(nowMs+1, 10)

		pipe := r.TxPipeline()
		clientCmd := pipe.ZCount(ctx, networkPeerConnectedKey(networkId), liveMin, "+inf")
		proxyCmd := pipe.ZCount(ctx, networkPeerConnectedProxyKey(networkId), liveMin, "+inf")
		providerCmd := pipe.ZCount(ctx, networkPeerConnectedProviderKey(networkId), liveMin, "+inf")
		_, err := pipe.Exec(ctx)
		if err != nil && err != server.RedisNil {
			panic(err)
		}
		count = int(clientCmd.Val()) + int(proxyCmd.Val()) + int(providerCmd.Val())
	})
	return
}

// Registers or refreshes one provider install unless its slot was released
// (networkPeerReleasedKey), then ages out expired installs, a bounded batch per
// call. The provider intent exempt index entries follow the provider entries
// (provider_intent_exempt_index.go), and the registration takes over the hold
// its nomination's gate left in the hosted proxy zset (AdmitNetworkPeer), so the
// install counts once. Returns 1 when registered.
var networkPeerAddProviderLua = fmt.Sprintf(`%s
local provider_key = KEYS[1]
local exempt_key = KEYS[2]
local pi_key = KEYS[3]
local present_key = KEYS[4]
local expire_key = KEYS[5]
local released_key = KEYS[6]
local proxy_key = KEYS[7]

local member = ARGV[1]
local expiry_ms = ARGV[2]
local now = ARGV[3]
local key_ttl_seconds = ARGV[4]
local prune_limit = tonumber(ARGV[5])

if redis.call('EXISTS', released_key) == 1 then
	return 0
end

redis.call('ZADD', provider_key, expiry_ms, member)
redis.call('EXPIRE', provider_key, key_ttl_seconds)
redis.call('ZREM', proxy_key, member)
sync_exempt_index(exempt_key, 'p', provider_key, pi_key, present_key, expire_key, member, key_ttl_seconds)

local expired = redis.call('ZRANGEBYSCORE', provider_key, '-inf', now, 'LIMIT', 0, prune_limit)
for _, expired_member in ipairs(expired) do
	redis.call('ZREM', provider_key, expired_member)
	redis.call('ZREM', exempt_key, 'p' .. expired_member)
end
return 1
`, providerIntentExemptSyncLua)

// Run by sha, since the body carries the exempt index sync.
var networkPeerAddProviderScript = redis.NewScript(networkPeerAddProviderLua)

// Registers a connected provider install. Like a proxy client it is counted
// (by the provider intent rules, see GetNetworkConnectedClientCounts) and never
// appears in the peer list or emits events. Refresh by calling again with a
// fresh ttl.
func AddNetworkProviderPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	ttl time.Duration,
) {
	member := string(clientId.Bytes())
	now := server.NowUtc()

	server.Redis(ctx, func(r server.RedisClient) {
		// expired installs age out piggybacked on install activity
		err := networkPeerAddProviderScript.Run(
			ctx,
			r,
			[]string{
				networkPeerConnectedProviderKey(networkId),
				providerIntentExemptKey(networkId),
				providerIntentKey(networkId),
				providerIntentPresentKey(networkId),
				providerIntentExpireKey(networkId),
				networkPeerReleasedKey(networkId, clientId),
				networkPeerConnectedProxyKey(networkId),
			},
			member,
			now.Add(ttl).UnixMilli(),
			now.UnixMilli(),
			int64(networkPeerKeyTtl/time.Second),
			providerIntentPruneLimit,
		).Err()
		if err != nil && err != server.RedisNil {
			panic(err)
		}
	})
}

// Records one client of a network whose peers are off in the provider registry,
// as networkPeerAddProviderLua does, taking over the hold its nomination's gate
// left, unless the client is live in the peer registry, where it is already
// counted, or its slot was released (networkPeerReleasedKey). Returns 1 when
// recorded.
var networkPeerAddUnlistedLua = fmt.Sprintf(`%s
local provider_key = KEYS[1]
local exempt_key = KEYS[2]
local pi_key = KEYS[3]
local present_key = KEYS[4]
local expire_key = KEYS[5]
local connected_key = KEYS[6]
local released_key = KEYS[7]
local proxy_key = KEYS[8]

local member = ARGV[1]
local expiry_ms = ARGV[2]
local now = ARGV[3]
local key_ttl_seconds = ARGV[4]
local prune_limit = tonumber(ARGV[5])

if redis.call('EXISTS', released_key) == 1 then
	return 0
end

local peer_expiry = redis.call('ZSCORE', connected_key, member)
if peer_expiry and tonumber(now) < tonumber(peer_expiry) then
	return 0
end

redis.call('ZADD', provider_key, expiry_ms, member)
redis.call('EXPIRE', provider_key, key_ttl_seconds)
redis.call('ZREM', proxy_key, member)
sync_exempt_index(exempt_key, 'p', provider_key, pi_key, present_key, expire_key, member, key_ttl_seconds)

local expired = redis.call('ZRANGEBYSCORE', provider_key, '-inf', now, 'LIMIT', 0, prune_limit)
for _, expired_member in ipairs(expired) do
	redis.call('ZREM', provider_key, expired_member)
	redis.call('ZREM', exempt_key, 'p' .. expired_member)
end
return 1
`, providerIntentExemptSyncLua)

// Run by sha, since the body carries the exempt index sync.
var networkPeerAddUnlistedScript = redis.NewScript(networkPeerAddUnlistedLua)

// Counts an admitted connection that declared provide intent toward the client
// limit of a network whose peers are off (NetworkPeersEnabled), from its check
// on, as AddNetworkUnlistedPeer counts every client there. A network with peers
// on counts its clients through the peer registry.
func CountProviderIntentConnection(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	ttl time.Duration,
) (counted bool) {
	if NetworkPeersEnabled(ctx, networkId) {
		return false
	}
	return AddNetworkUnlistedPeer(ctx, networkId, clientId, ttl)
}

// AddNetworkUnlistedPeer registers a connected client of a network whose peers
// are off (NetworkPeerCategoryUnlisted). It is recorded in the provider
// registry like a provider install: counted by the provider intent rules, so a
// client that declared no intent takes a slot of the network's
// concurrent_clients, and one that did stays exempt while pending, qualified or
// exempt in its address group with a live intent connection. Never a peer, and no events. A client still
// live in the peer registry (its network's peers were on when it connected) is
// not recorded twice. Refresh by calling again with a fresh ttl; a closed
// connection ages out, or goes with RemoveNetworkUnlistedPeer.
func AddNetworkUnlistedPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	ttl time.Duration,
) (counted bool) {
	member := string(clientId.Bytes())
	now := server.NowUtc()

	server.Redis(ctx, func(r server.RedisClient) {
		recorded, err := networkPeerAddUnlistedScript.Run(
			ctx,
			r,
			[]string{
				networkPeerConnectedProviderKey(networkId),
				providerIntentExemptKey(networkId),
				providerIntentKey(networkId),
				providerIntentPresentKey(networkId),
				providerIntentExpireKey(networkId),
				networkPeerConnectedKey(networkId),
				networkPeerReleasedKey(networkId, clientId),
				networkPeerConnectedProxyKey(networkId),
			},
			member,
			now.Add(ttl).UnixMilli(),
			now.UnixMilli(),
			int64(networkPeerKeyTtl/time.Second),
			providerIntentPruneLimit,
		).Int()
		if err != nil {
			panic(err)
		}
		counted = recorded == 1
	})
	return
}

// Removes a connected provider install, with its provider intent exempt index
// entry.
func RemoveNetworkProviderPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
) {
	member := string(clientId.Bytes())
	server.Redis(ctx, func(r server.RedisClient) {
		pipe := r.TxPipeline()
		pipe.ZRem(ctx, networkPeerConnectedProviderKey(networkId), member)
		pipe.ZRem(ctx, providerIntentExemptKey(networkId), "p"+member)
		_, err := pipe.Exec(ctx)
		if err != nil {
			panic(err)
		}
	})
}

// RemoveNetworkUnlistedPeer removes a connected client of
// AddNetworkUnlistedPeer.
func RemoveNetworkUnlistedPeer(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
) {
	RemoveNetworkProviderPeer(ctx, networkId, clientId)
}

// GetNetworkEnforceableConnectedCount returns the number of connected top-level
// clients that count toward a network's concurrent-client limit: ordinary
// clients, hosted proxy clients and intent clients that failed the provider
// qualification past their address group's exemptions. An intent client in its
// qualification grace, qualified as a provider, or failed and exempt in its
// address group is counted separately (GetNetworkConnectedClientCounts) and is
// exempt while it holds a live intent connection; without declared intent a
// public provider counts like any client. A client admitted by the
// connection gate and not yet registered counts by its hold in the hosted
// proxy zset (AdmitNetworkPeer).
//
// This is the count to compare against model.Pro().ConcurrentClientsExceeded.
func GetNetworkEnforceableConnectedCount(ctx context.Context, networkId server.Id) (count int) {
	count, _ = GetNetworkConnectedClientCounts(ctx, networkId)
	return
}

// isNetworkPeerConnected reports whether a client is currently registered as a
// connected top-level client (ordinary, hosted proxy or provider install) whose
// entry has not yet expired.
func isNetworkPeerConnected(ctx context.Context, networkId server.Id, clientId server.Id) (connected bool) {
	member := string(clientId.Bytes())

	server.Redis(ctx, func(r server.RedisClient) {
		nowMs := server.NowUtc().UnixMilli()

		pipe := r.TxPipeline()
		clientCmd := pipe.ZScore(ctx, networkPeerConnectedKey(networkId), member)
		proxyCmd := pipe.ZScore(ctx, networkPeerConnectedProxyKey(networkId), member)
		providerCmd := pipe.ZScore(ctx, networkPeerConnectedProviderKey(networkId), member)
		_, err := pipe.Exec(ctx)
		if err != nil && err != server.RedisNil {
			panic(err)
		}

		for _, cmd := range []*redis.FloatCmd{clientCmd, proxyCmd, providerCmd} {
			if expiryMs, err := cmd.Result(); err == nil && nowMs < int64(expiryMs) {
				connected = true
				return
			}
		}
	})
	return
}

// The most clients one networkPeersConnected round trip asks about.
const networkPeersConnectedBatch = 500

// networkPeersConnected reports which of `clientIds` are registered as
// connected top-level clients of the network, each read as
// isNetworkPeerConnected reads one, a batch of clients per round trip.
func networkPeersConnected(ctx context.Context, networkId server.Id, clientIds []server.Id) map[server.Id]bool {
	connected := map[server.Id]bool{}
	for start := 0; start < len(clientIds); start += networkPeersConnectedBatch {
		batch := clientIds[start:min(start+networkPeersConnectedBatch, len(clientIds))]
		server.Redis(ctx, func(r server.RedisClient) {
			nowMs := server.NowUtc().UnixMilli()

			pipe := r.TxPipeline()
			cmds := make([][]*redis.FloatCmd, len(batch))
			for i, clientId := range batch {
				member := string(clientId.Bytes())
				cmds[i] = []*redis.FloatCmd{
					pipe.ZScore(ctx, networkPeerConnectedKey(networkId), member),
					pipe.ZScore(ctx, networkPeerConnectedProxyKey(networkId), member),
					pipe.ZScore(ctx, networkPeerConnectedProviderKey(networkId), member),
				}
			}
			_, err := pipe.Exec(ctx)
			if err != nil && err != server.RedisNil {
				panic(err)
			}

			for i, clientCmds := range cmds {
				for _, cmd := range clientCmds {
					if expiryMs, err := cmd.Result(); err == nil && nowMs < int64(expiryMs) {
						connected[batch[i]] = true
						break
					}
				}
			}
		})
	}
	return connected
}

// NetworkConcurrentClientsExceeded reports whether a network already has its plan's
// full complement of connected top-level clients, i.e. there is no room for another.
// The limit is the network's Embed plan allowance when it has one
// (network_client_limit_model.go), otherwise its tier's concurrent_clients.
//
// While enforcement is dark this returns false IMMEDIATELY, with no redis and no db
// lookup, so shipping the gate costs nothing on the auth hot path -- the cost only
// arrives with the rollout. Exempt intent providers are not counted, and the
// tier is read live (never from the jwt's stale claim). This is the client-creation gate
// (AuthNetworkClient refuses with networkConcurrentClientLimitRefusal, which
// decides the same and says whether an upgrade lifts the limit);
// AdmitNetworkPeer is the connection-activation gate.
func NetworkConcurrentClientsExceeded(ctx context.Context, networkId server.Id) bool {
	return networkConcurrentClientLimitRefusal(ctx, networkId) != nil
}

// CanConnectNetworkPeer reports whether `clientId` may become a connected
// top-level client of its network without exceeding the network's limit on
// concurrent connected clients: its Embed plan allowance when it has one,
// otherwise its tier's pro.yml concurrent_clients. It decides as the
// connection gate, AdmitNetworkPeer, does, by the same script, and writes
// nothing: a resident's nomination calls AdmitNetworkPeer, which adds the
// client it admits in the same step.
//
// It is always true when:
//   - enforcement is dark (pro.yml enforce_concurrent_clients = false);
//   - the client is not a top-level client — only top-level clients count;
//   - the client is already counted as connected, registered or held by its
//     gate — a re-nomination (e.g. resident replacement) is not a new
//     connection.
//
// A connection that declared provide intent is judged by its provider intent
// check instead (ConnectProviderIntent): the client is exempt while pending or
// qualified, a client that failed is exempt as one of the first few failed
// clients of its network in its address group or else holds a normal slot,
// both decided atomically, and only a client over the limit is refused.
// Otherwise the network's enforceable connected count is compared against its
// tier limit. A public provider without declared intent counts like any client.
// AuthNetworkClient applies the same limit at client creation. It fails open
// (allows) for an unknown client.
//
// A network whose peers are off (NetworkPeersEnabled) is held to its plan's limit
// like any other: its clients register unlisted (AddNetworkUnlistedPeer). Only on
// an Embed plan is an ordinary connection there neither counted nor checked
// (networkClientsUncounted).
func CanConnectNetworkPeer(ctx context.Context, clientId server.Id, provideIntent bool) bool {
	return AdmitNetworkPeer(ctx, clientId, provideIntent, 0).Admitted
}

// Updates the provide modes of a registered peer and publishes an updated
// event. An Add intent with no metadata is still fenced so its stale canonical
// read cannot commit afterward.
func UpdateNetworkPeerProvideModes(
	ctx context.Context,
	clientId server.Id,
	provideModes map[ProvideMode]bool,
) {
	networkId := GetNetworkClientNetwork(ctx, clientId)
	if networkId == nil {
		return
	}
	updateNetworkPeerProvideModes(ctx, *networkId, clientId, provideModes)
}

// A delayed provide publishes the current committed keys. Read them after the
// peer's mutation fence, and repeat the read if a newer publication wins its
// compare-and-swap. This orders peer updates across the separate Redis slots.
func refreshNetworkPeerProvideModes(ctx context.Context, clientId server.Id) {
	networkId := GetNetworkClientNetwork(ctx, clientId)
	if networkId == nil {
		return
	}
	updateNetworkPeerProvideModesWithLoader(ctx, *networkId, clientId, func() map[ProvideMode]bool {
		provideModes := map[ProvideMode]bool{}
		for provideMode := range loadProvideSecretKeys(ctx, clientId) {
			provideModes[provideMode] = true
		}
		return provideModes
	})
}

// Compares both values from one optimistic snapshot, then advances the fence
// before conditionally rewriting a healthy member. False means a concurrent
// mutation won and the caller must reload both values.
func updateNetworkPeerProvideModesAtMutationState(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	provideModesList []ProvideMode,
	state networkPeerMutationState,
	operationId server.Id,
) (complete bool) {
	member := string(clientId.Bytes())
	updatedMetaBytes := []byte{}
	hasUpdatedMeta := false
	if state.hasMeta {
		meta, err := loadNetworkPeerMeta(state.metaBytes)
		server.Raise(err)
		if meta != nil && meta.Peer != nil && !slices.Equal(meta.Peer.ProvideModes, provideModesList) {
			meta.Peer = cloneNetworkPeer(meta.Peer)
			meta.Peer.ProvideModes = slices.Clone(provideModesList)
			updatedMetaBytes = meta.Bytes()
			hasUpdatedMeta = true
		}
	}
	hasMetaInt := 0
	if state.hasMeta {
		hasMetaInt = 1
	}
	hasMutationVersionInt := 0
	if state.hasMutationVersion {
		hasMutationVersionInt = 1
	}
	hasUpdatedMetaInt := 0
	if hasUpdatedMeta {
		hasUpdatedMetaInt = 1
	}

	server.Redis(ctx, func(r server.RedisClient) {
		completeInt, err := r.Eval(
			ctx,
			`
			local meta_key = KEYS[1]
			local member_key = KEYS[2]
			local connected_key = KEYS[3]
			local disconnected_key = KEYS[4]
			local event_id_key = KEYS[5]
			local mutation_version_key = KEYS[6]
			local mutation_receipt_key = KEYS[7]

			local member = ARGV[1]
			local expected_meta_exists = ARGV[2] == '1'
			local expected_meta = ARGV[3]
			local expected_version_exists = ARGV[4] == '1'
			local expected_version = ARGV[5]
			local updated_meta_exists = ARGV[6] == '1'
			local updated_meta = ARGV[7]
			local key_ttl_seconds = ARGV[8]
			local receipt_ttl_seconds = ARGV[9]

			local previous_result = redis.call('GET', mutation_receipt_key)
			if previous_result ~= false then
				return tonumber(previous_result)
			end

			local current_meta = redis.call('HGET', meta_key, member)
			if expected_meta_exists then
				if current_meta == false or current_meta ~= expected_meta then
					return 0
				end
			elseif current_meta ~= false then
				return 0
			end

			local mutation_version = redis.call('GET', mutation_version_key)
			if expected_version_exists then
				if mutation_version == false or mutation_version ~= expected_version then
					return 0
				end
			elseif mutation_version ~= false then
				return 0
			end

			-- No registration and no Add intent: a later Add necessarily plants
			-- its fence after this canonical update and therefore reads it.
			if current_meta == false and mutation_version == false then
				redis.call('SET', mutation_receipt_key, 1, 'EX', receipt_ttl_seconds)
				return 1
			end

			-- Legacy registrations have metadata but no mutation key. Initialize
			-- them in this same transition before advancing the fence.
			if mutation_version == false then
				redis.call('SET', mutation_version_key, 0, 'EX', key_ttl_seconds)
			end
			redis.call('INCR', mutation_version_key)
			redis.call('EXPIRE', mutation_version_key, key_ttl_seconds)

			-- An in-flight Add has an intent key but no metadata. Advancing the
			-- key above is the entire update; its stale Add CAS must now retry.
			if current_meta == false then
				redis.call('SET', mutation_receipt_key, 1, 'EX', receipt_ttl_seconds)
				return 1
			end
			if not updated_meta_exists then
				redis.call('SET', mutation_receipt_key, 1, 'EX', receipt_ttl_seconds)
				return 1
			end

			local member_meta = redis.call('GET', member_key)
			local member_ttl_ms = redis.call('PTTL', member_key)
			if member_meta == false or member_meta ~= expected_meta or member_ttl_ms <= 0 then
				redis.call('SET', mutation_receipt_key, 1, 'EX', receipt_ttl_seconds)
				return 1
			end

			redis.call('HSET', meta_key, member, updated_meta)
			-- The member exists with a ttl (refused above), so KEEPTTL keeps
			-- exactly the expiry PTTL read. SET PX of that same ttl also sent
			-- an expire event to every connect process, which discards it.
			redis.call('SET', member_key, updated_meta, 'KEEPTTL')
			redis.call('INCR', event_id_key)
			redis.call('EXPIRE', meta_key, key_ttl_seconds)
			redis.call('EXPIRE', connected_key, key_ttl_seconds)
			redis.call('EXPIRE', disconnected_key, key_ttl_seconds)
			redis.call('EXPIRE', event_id_key, key_ttl_seconds)
			redis.call('SET', mutation_receipt_key, 1, 'EX', receipt_ttl_seconds)
			return 1
			`,
			[]string{
				networkPeerMetaKey(networkId),
				networkPeerMemberKey(networkId, clientId),
				networkPeerConnectedKey(networkId),
				networkPeerDisconnectedKey(networkId),
				networkPeerEventIdKey(networkId),
				networkPeerMutationVersionKey(networkId, clientId),
				networkPeerMutationReceiptKey(networkId, operationId),
			},
			member,
			hasMetaInt,
			state.metaBytes,
			hasMutationVersionInt,
			state.mutationVersion,
			hasUpdatedMetaInt,
			updatedMetaBytes,
			int64(networkPeerKeyTtl/time.Second),
			int64(networkPeerMutationReceiptTtl/time.Second),
		).Int()
		if err != nil {
			panic(err)
		}
		complete = completeInt == 1
	})
	return
}

// Retries only when the exact registry snapshot changed between its read and
// Lua transition. The shared delay, context, and attempt cap bound sustained
// churn.
func updateNetworkPeerProvideModes(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	provideModes map[ProvideMode]bool,
) bool {
	return updateNetworkPeerProvideModesWithLoader(ctx, networkId, clientId, func() map[ProvideMode]bool { return provideModes })
}

// Capture the registry fence before loading canonical modes on every attempt.
func updateNetworkPeerProvideModesWithLoader(ctx context.Context, networkId server.Id, clientId server.Id, load func() map[ProvideMode]bool) bool {
	operationId := server.NewId()
	return retryNetworkPeerMutation(ctx, func() bool {
		state := getNetworkPeerMutationState(ctx, networkId, clientId)
		provideModesList := sortedProvideModesList(load())
		if updateNetworkPeerProvideModesAtMutationState(
			ctx,
			networkId,
			clientId,
			provideModesList,
			state,
			operationId,
		) {
			return true
		}
		return false
	})
}

func networkPeerDisconnectMarker(clientId server.Id, disconnectTime time.Time) *NetworkPeer {
	disconnectTime = disconnectTime.UTC()
	return &NetworkPeer{
		ClientId:       clientId,
		DisconnectTime: &disconnectTime,
	}
}

// Rechecks scanned candidates against the live connected score in the same
// transition that removes them. A refresh or re-add after the scan moves the
// score past `cutoffMs`, so the stale prune cannot delete that registration.
func pruneNetworkPeerCandidates(
	ctx context.Context,
	r server.RedisClient,
	networkId server.Id,
	candidates []redis.Z,
	cutoffMs int64,
	operationId server.Id,
) (prunedCount int) {
	if len(candidates) == 0 {
		return 0
	}

	keys := []string{
		networkPeerMetaKey(networkId),
		networkPeerConnectedKey(networkId),
		networkPeerDisconnectedKey(networkId),
		networkPeerEventIdKey(networkId),
		networkPeerMutationReceiptKey(networkId, operationId),
		providerIntentExemptKey(networkId),
	}
	args := []any{
		cutoffMs,
		int64(networkPeerKeyTtl / time.Second),
		int64(networkPeerMutationReceiptTtl / time.Second),
	}
	for _, candidate := range candidates {
		member := candidate.Member.(string)
		clientId := server.Id([]byte(member))
		keys = append(
			keys,
			networkPeerMemberKey(networkId, clientId),
			networkPeerMutationVersionKey(networkId, clientId),
		)
		args = append(args, member)
	}

	var err error
	prunedCount, err = r.Eval(
		ctx,
		`
		local meta_key = KEYS[1]
		local connected_key = KEYS[2]
		local disconnected_key = KEYS[3]
		local event_id_key = KEYS[4]
		local mutation_receipt_key = KEYS[5]
		local exempt_key = KEYS[6]

		local cutoff_ms = tonumber(ARGV[1])
		local key_ttl_seconds = ARGV[2]
		local receipt_ttl_seconds = ARGV[3]
		local pruned_count = 0

		local previous_result = redis.call('GET', mutation_receipt_key)
		if previous_result ~= false then
			return tonumber(previous_result)
		end

		for candidate_index = 1, #ARGV - 3 do
			local member = ARGV[candidate_index + 3]
			local member_key_index = 7 + (candidate_index - 1) * 2
			local member_key = KEYS[member_key_index]
			local mutation_version_key = KEYS[member_key_index + 1]
			local current_expiry_ms = redis.call('ZSCORE', connected_key, member)

			if current_expiry_ms ~= false and tonumber(current_expiry_ms) <= cutoff_ms then
				local mutation_version = redis.call('GET', mutation_version_key)
				if mutation_version == false then
					redis.call('SET', mutation_version_key, 0, 'EX', key_ttl_seconds)
				end
				redis.call('INCR', mutation_version_key)
				redis.call('EXPIRE', mutation_version_key, key_ttl_seconds)
				redis.call('HDEL', meta_key, member)
				redis.call('DEL', member_key)
				redis.call('ZREM', connected_key, member)
				-- the provider intent exempt index entry leaves with the connected entry
				redis.call('ZREM', exempt_key, 'c' .. member)
				redis.call('ZADD', disconnected_key, current_expiry_ms, member)
				pruned_count = pruned_count + 1
			end
		end

		if pruned_count > 0 then
			redis.call('INCR', event_id_key)
			redis.call('EXPIRE', meta_key, key_ttl_seconds)
			redis.call('EXPIRE', connected_key, key_ttl_seconds)
			redis.call('EXPIRE', disconnected_key, key_ttl_seconds)
			redis.call('EXPIRE', event_id_key, key_ttl_seconds)
		end
		redis.call('SET', mutation_receipt_key, pruned_count, 'EX', receipt_ttl_seconds)
		return pruned_count
		`,
		keys,
		args...,
	).Int()
	if err != nil {
		panic(err)
	}
	return
}

// Moves expired connected peers to disconnect markers and ages old markers
// out. It piggybacks on peer activity; the mutation helper makes the scan safe
// against a concurrent refresh or re-add.
func pruneNetworkPeers(
	ctx context.Context,
	r server.RedisClient,
	networkId server.Id,
	operationId server.Id,
) {
	nowMs := server.NowUtc().UnixMilli()

	expired, err := r.ZRangeByScoreWithScores(ctx, networkPeerConnectedKey(networkId), &redis.ZRangeBy{
		Min: "-inf",
		Max: strconv.FormatInt(nowMs, 10),
	}).Result()
	if err != nil {
		panic(err)
	}
	pruneNetworkPeerCandidates(ctx, r, networkId, expired, nowMs, operationId)

	// age out old disconnect markers
	err = r.ZRemRangeByScore(
		ctx,
		networkPeerDisconnectedKey(networkId),
		"-inf",
		strconv.FormatInt(nowMs-NetworkPeerDisconnectedWindow.Milliseconds(), 10),
	).Err()
	if err != nil {
		panic(err)
	}
}

// GetNetworkPeers returns the current peers of a network: connected peers
// with metadata plus disconnect markers within the disconnected window.
// Connected entries whose expiry passed but are not yet pruned are reported
// as disconnect markers at their expiry time.
func GetNetworkPeers(ctx context.Context, networkId server.Id) (eventId int64, peers []*NetworkPeer) {
	server.Redis(ctx, func(r server.RedisClient) {
		nowMs := server.NowUtc().UnixMilli()
		windowStartMs := nowMs - NetworkPeerDisconnectedWindow.Milliseconds()

		pipe := r.TxPipeline()
		metaCmd := pipe.HGetAll(ctx, networkPeerMetaKey(networkId))
		connectedCmd := pipe.ZRangeByScoreWithScores(ctx, networkPeerConnectedKey(networkId), &redis.ZRangeBy{
			Min: "-inf",
			Max: "+inf",
		})
		disconnectedCmd := pipe.ZRangeByScoreWithScores(ctx, networkPeerDisconnectedKey(networkId), &redis.ZRangeBy{
			Min: strconv.FormatInt(windowStartMs, 10),
			Max: "+inf",
		})
		eventIdCmd := pipe.Get(ctx, networkPeerEventIdKey(networkId))
		_, err := pipe.Exec(ctx)
		if err != nil && err != server.RedisNil {
			panic(err)
		}

		metas, err := metaCmd.Result()
		if err != nil && err != server.RedisNil {
			panic(err)
		}
		connected, err := connectedCmd.Result()
		if err != nil && err != server.RedisNil {
			panic(err)
		}
		disconnected, err := disconnectedCmd.Result()
		if err != nil && err != server.RedisNil {
			panic(err)
		}
		eventId, _ = eventIdCmd.Int64()

		for _, z := range connected {
			member := z.Member.(string)
			clientId := server.Id([]byte(member))
			expiryMs := int64(z.Score)
			if nowMs < expiryMs {
				meta, _ := loadNetworkPeerMeta([]byte(metas[member]))
				if meta != nil {
					peers = append(peers, meta.Peer)
				}
			} else if windowStartMs < expiryMs {
				// expired but not yet pruned
				peers = append(peers, networkPeerDisconnectMarker(clientId, time.UnixMilli(expiryMs)))
			}
		}
		for _, z := range disconnected {
			member := z.Member.(string)
			clientId := server.Id([]byte(member))
			peers = append(peers, networkPeerDisconnectMarker(clientId, time.UnixMilli(int64(z.Score))))
		}
	})
	return
}

func GetNetworkPeerEventId(ctx context.Context, networkId server.Id) (eventId int64) {
	server.Redis(ctx, func(r server.RedisClient) {
		eventId_, err := r.Get(ctx, networkPeerEventIdKey(networkId)).Int64()
		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}
		eventId = eventId_
	})
	return
}

var networkPeerListenerResets = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_network_peer_listener_resets_total",
	Help: "peer listener full-read deliveries (poll mode: normal change delivery; key-event mode: registrations + resyncs + corrective repairs)",
})

func init() {
	prometheus.MustRegister(networkPeerListenerResets)
}

type networkPeerDeltaValue struct {
	peer       *NetworkPeer
	eventId    int64
	hasEventId bool
}

// NetworkPeerDelta is one immutable key-event update whose registry read is
// shared lazily by every listener for the network in one process. A listener
// worker, rather than the subscriber demux, performs the read; concurrent
// listeners wait on the same result instead of multiplying one HGET by the
// network's resident count. Callers must treat the returned peer as immutable.
type NetworkPeerDelta struct {
	clientId server.Id
	// "set" | "del" | "expired" (see NetworkPeerListener.Delta)
	event string

	loadOnce  sync.Once
	load      func() networkPeerDeltaValue
	value     networkPeerDeltaValue
	loadError any
}

// Builds a lazy delta around the supplied registry loader. Tests use the
// loader boundary to force concurrent listeners onto one deterministic read.
func newNetworkPeerDelta(
	clientId server.Id,
	event string,
	load func() networkPeerDeltaValue,
) *NetworkPeerDelta {
	return &NetworkPeerDelta{
		clientId: clientId,
		event:    event,
		load:     load,
	}
}

// NewNetworkPeerDelta prepares a lazy peer metadata + registry-version read
// for process-wide listener fanout. Constructing it does no Redis work, so the
// key-event subscriber remains a nonblocking demultiplexer. The first listener
// to consume it executes one pipelined read; all other listeners share that
// exact result.
func NewNetworkPeerDelta(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	event string,
) *NetworkPeerDelta {
	return newNetworkPeerDelta(clientId, event, func() networkPeerDeltaValue {
		value := networkPeerDeltaValue{hasEventId: true}
		server.Redis(ctx, func(r server.RedisClient) {
			pipe := r.Pipeline()
			var peerCmd *redis.StringCmd
			if event == "set" {
				peerCmd = pipe.HGet(ctx, networkPeerMetaKey(networkId), string(clientId.Bytes()))
			}
			eventIdCmd := pipe.Get(ctx, networkPeerEventIdKey(networkId))
			_, err := pipe.Exec(ctx)
			if err != nil && err != server.RedisNil {
				panic(err)
			}

			if peerCmd != nil {
				metaBytes, err := peerCmd.Bytes()
				if err != nil && err != server.RedisNil {
					panic(err)
				}
				if err == nil {
					meta, _ := loadNetworkPeerMeta(metaBytes)
					if meta != nil {
						value.peer = meta.Peer
					}
				}
			}

			eventId, err := eventIdCmd.Int64()
			if err != nil && err != server.RedisNil {
				panic(err)
			}
			value.eventId = eventId
		})
		return value
	})
}

// Resolves the shared registry value once and contains a loader failure so
// every listener can independently request its corrective resync.
func (self *NetworkPeerDelta) loadValue() (value networkPeerDeltaValue, ok bool) {
	self.loadOnce.Do(func() {
		self.loadError = server.HandleError(func() {
			self.value = self.load()
		})
	})
	return self.value, self.loadError == nil
}

type networkPeerStateHash [sha256.Size]byte

// NetworkPeerSnapshot is an immutable, prepared full-state reconcile shared
// by every listener for one network in a process. The per-peer and aggregate
// hashes are computed once, rather than JSON-encoding every peer again in
// every resident listener.
//
// Its fields are deliberately private: callers may distribute a snapshot but
// cannot mutate the state used for convergence decisions.
type NetworkPeerSnapshot struct {
	eventId   int64
	peers     []*NetworkPeer
	peerState map[server.Id]networkPeerStateHash
	stateHash networkPeerStateHash
}

func networkPeerStateEntryHash(peer *NetworkPeer) networkPeerStateHash {
	kind := byte(1)
	var encoded []byte
	if peer.DisconnectTime != nil {
		// The exact disconnect time can differ between a key-event marker and
		// the authoritative zset score. Both represent the same state.
		kind = 0
	} else {
		var err error
		encoded, err = json.Marshal(peer)
		if err != nil {
			panic(err)
		}
	}

	input := make([]byte, 0, 1+len(peer.ClientId.Bytes())+len(encoded))
	input = append(input, kind)
	input = append(input, peer.ClientId.Bytes()...)
	input = append(input, encoded...)
	return sha256.Sum256(input)
}

func xorNetworkPeerStateHash(dst *networkPeerStateHash, value networkPeerStateHash) {
	for i := range dst {
		dst[i] ^= value[i]
	}
}

// PrepareNetworkPeerSnapshot prepares a GetNetworkPeers result once for
// process-wide fanout. The caller and listeners must treat peers as immutable.
func PrepareNetworkPeerSnapshot(eventId int64, peers []*NetworkPeer) *NetworkPeerSnapshot {
	snapshot := &NetworkPeerSnapshot{
		eventId:   eventId,
		peers:     peers,
		peerState: make(map[server.Id]networkPeerStateHash, len(peers)),
	}
	for _, peer := range peers {
		hash := networkPeerStateEntryHash(peer)
		if oldHash, ok := snapshot.peerState[peer.ClientId]; ok {
			xorNetworkPeerStateHash(&snapshot.stateHash, oldHash)
		}
		snapshot.peerState[peer.ClientId] = hash
		xorNetworkPeerStateHash(&snapshot.stateHash, hash)
	}
	return snapshot
}

type NetworkPeerListener struct {
	ctx           context.Context
	cancel        context.CancelFunc
	done          chan struct{}
	networkId     server.Id
	callback      func(*NetworkPeerEvent)
	pollInterval  time.Duration
	fullReadEvery int
	readPeers     func(context.Context, server.Id) (int64, []*NetworkPeer)
	// the corrective poll's timer waits here, off the runtime's timer heaps
	// (CPUOPT7 §11). Nil gives the timer a sweep of its own.
	timerSweep *timersweep.Sweep

	// key-event inputs (PEERSSTREAMS2.md). `deltas` carries per-peer key
	// events; `resync` forces the next tick to full-read. Both are fed
	// non-blocking by the exchange's key-event subscriber; a full delta
	// buffer degrades to a resync, never to a lost change.
	deltas      chan *NetworkPeerDelta
	resync      chan struct{}
	forceResync atomic.Bool

	snapshotLock    sync.Mutex
	pendingSnapshot *NetworkPeerSnapshot
	snapshotReady   chan struct{}

	// Nil outside package tests. The callback runs after the listener worker
	// has joined and immediately before CloseAndWait returns.
	afterCloseWaitForTest func()
	// Nil outside package tests. Called with each deadline the poll timer is
	// armed for, before the wait. Set at construction, before run reads it.
	afterPollArmForTest func(deadline time.Time)
}

// NewNetworkPeerListener polls the network's peer version counter every
// `pollInterval` (jittered ±20%) and emits a Reset event with the full peer
// list whenever the counter moved (PEERS2.md). Every `fullReadEvery`-th tick
// full-reads unconditionally as insurance against a missed bump. There are
// no subscriptions and no standing connections: the reader polls at its own
// rate, and a slow or failing reader accumulates no state anywhere. The
// poll's timer waits on timerSweep, the process's sweep, and fires at its
// deadline or at most one sweep tick after it, never before; a nil timerSweep
// gives it a sweep of its own.
func NewNetworkPeerListener(
	ctx context.Context,
	networkId server.Id,
	callback func(*NetworkPeerEvent),
	pollInterval time.Duration,
	fullReadEvery int,
	timerSweep *timersweep.Sweep,
) *NetworkPeerListener {
	return newNetworkPeerListener(ctx, networkId, callback, pollInterval, fullReadEvery, GetNetworkPeers, timerSweep, nil)
}

// Constructs a listener with an injectable full read, and an observer of each
// poll deadline it arms, for deterministic lifecycle tests.
func newNetworkPeerListener(
	ctx context.Context,
	networkId server.Id,
	callback func(*NetworkPeerEvent),
	pollInterval time.Duration,
	fullReadEvery int,
	readPeers func(context.Context, server.Id) (int64, []*NetworkPeer),
	timerSweep *timersweep.Sweep,
	afterPollArm func(deadline time.Time),
) *NetworkPeerListener {
	cancelCtx, cancel := context.WithCancel(ctx)

	npl := &NetworkPeerListener{
		ctx:           cancelCtx,
		cancel:        cancel,
		done:          make(chan struct{}),
		networkId:     networkId,
		callback:      callback,
		pollInterval:  pollInterval,
		fullReadEvery: fullReadEvery,
		readPeers:     readPeers,
		timerSweep:    timerSweep,
		deltas:        make(chan *NetworkPeerDelta, 32),
		resync:        make(chan struct{}, 1),
		snapshotReady: make(chan struct{}, 1),

		afterPollArmForTest: afterPollArm,
	}
	go func() {
		defer close(npl.done)
		server.HandleError(npl.run)
	}()
	return npl
}

// Delta feeds one per-peer key event ("set" = registered/changed, "del" or
// "expired" = disconnected). Non-blocking: when the buffer is full the
// listener degrades to a resync — a delayed full read, never a lost change.
// Safe to call from the subscriber's demux goroutine.
func (self *NetworkPeerListener) Delta(clientId server.Id, event string) {
	self.ApplyDelta(newNetworkPeerDelta(clientId, event, func() networkPeerDeltaValue {
		value := networkPeerDeltaValue{}
		if event == "set" {
			value.peer = GetNetworkPeerMember(self.ctx, self.networkId, clientId)
		}
		return value
	}))
}

// DeltaWithEventId is Delta with the registry version observed once by the
// process-wide subscriber. Advancing the local version after a delivered
// delta prevents every listener from redundantly full-reading the same
// network on its next corrective tick.
func (self *NetworkPeerListener) DeltaWithEventId(clientId server.Id, event string, eventId int64) {
	self.ApplyDelta(newNetworkPeerDelta(clientId, event, func() networkPeerDeltaValue {
		value := networkPeerDeltaValue{
			eventId:    eventId,
			hasEventId: true,
		}
		if event == "set" {
			value.peer = GetNetworkPeerMember(self.ctx, self.networkId, clientId)
		}
		return value
	}))
}

// ApplyDelta non-blockingly supplies a prepared delta. Multiple listeners may
// receive the same delta; its lazy registry read executes once across them. A
// full input buffer degrades to a resync, never a lost change.
func (self *NetworkPeerListener) ApplyDelta(delta *NetworkPeerDelta) {
	select {
	case self.deltas <- delta:
	default:
		self.Resync()
	}
}

// ApplySnapshot supplies a prepared snapshot fetched once for all listeners
// of a network by the process-wide key-event subscriber. Only the newest
// pending snapshot is retained; snapshots are full state, so replacing an
// older one is lossless.
func (self *NetworkPeerListener) ApplySnapshot(snapshot *NetworkPeerSnapshot) {
	self.snapshotLock.Lock()
	self.pendingSnapshot = snapshot
	self.snapshotLock.Unlock()
	select {
	case self.snapshotReady <- struct{}{}:
	default:
	}
}

// Resync forces the next wake-up to full-read regardless of the version
// counter (events may have been dropped). Non-blocking, coalescing.
func (self *NetworkPeerListener) Resync() {
	self.forceResync.Store(true)
	select {
	case self.resync <- struct{}{}:
	default:
	}
}

func (self *NetworkPeerListener) run() {
	defer self.cancel()

	// the last synced version. `!=` (never `<`): the counter moves backward
	// when the registry is flushed, ttl-expires, or is rebuilt — any mismatch
	// resyncs from a full read.
	var eventId int64
	synced := false
	peerState := map[server.Id]networkPeerStateHash{}
	var stateHash networkPeerStateHash

	applyReset := func(snapshot *NetworkPeerSnapshot) {
		stateChanged := len(peerState) != len(snapshot.peerState) || stateHash != snapshot.stateHash
		// Always acknowledge the authoritative version, even when a delivered
		// delta already brought local state to the same result.
		eventId = snapshot.eventId
		if !synced || stateChanged {
			peerState = make(map[server.Id]networkPeerStateHash, len(snapshot.peerState))
			for clientId, hash := range snapshot.peerState {
				peerState[clientId] = hash
			}
			stateHash = snapshot.stateHash
			// in key-event mode (long corrective poll) this counts corrective
			// deliveries — expected near zero beyond registrations/resyncs; a
			// sustained rate means events are being dropped (PEERSSTREAMS2.md)
			networkPeerListenerResets.Inc()
			synced = true

			resetEvent := &NetworkPeerEvent{
				NetworkPeerEventType: NetworkPeerEventTypeReset,
				EventId:              snapshot.eventId,
				Peers:                snapshot.peers,
			}
			self.callback(resetEvent)
		}
	}
	reset := func() {
		resetEventId, resetPeers := self.readPeers(self.ctx, self.networkId)
		applyReset(PrepareNetworkPeerSnapshot(resetEventId, resetPeers))
	}

	// handleDelta applies one per-peer key event (PEERSSTREAMS2.md): `set`
	// reads the single member and delivers an Updated event; `del`/`expired`
	// delivers a disconnect marker. A subscriber-supplied delta advances the
	// shared observed version; legacy direct deltas leave reconciliation to the
	// corrective poll.
	handleDelta := func(delta *NetworkPeerDelta) {
		value, ok := delta.loadValue()
		if !ok {
			self.Resync()
			return
		}
		if synced && value.hasEventId {
			eventId = value.eventId
		}
		switch delta.event {
		case "set":
			if peer := value.peer; peer != nil {
				if oldHash, ok := peerState[delta.clientId]; ok {
					xorNetworkPeerStateHash(&stateHash, oldHash)
				}
				newHash := networkPeerStateEntryHash(peer)
				peerState[delta.clientId] = newHash
				xorNetworkPeerStateHash(&stateHash, newHash)
				self.callback(&NetworkPeerEvent{
					NetworkPeerEventType: NetworkPeerEventTypeUpdated,
					EventId:              eventId,
					Peers:                []*NetworkPeer{peer},
				})
				return
			}
			// the registration raced a remove; fall through to the marker
			fallthrough
		case "del", "expired":
			if oldHash, ok := peerState[delta.clientId]; ok {
				xorNetworkPeerStateHash(&stateHash, oldHash)
			}
			marker := networkPeerDisconnectMarker(delta.clientId, server.NowUtc())
			newHash := networkPeerStateEntryHash(marker)
			peerState[delta.clientId] = newHash
			xorNetworkPeerStateHash(&stateHash, newHash)
			self.callback(&NetworkPeerEvent{
				NetworkPeerEventType: NetworkPeerEventTypeRemoved,
				EventId:              eventId,
				Peers:                []*NetworkPeer{marker},
			})
		}
	}

	jitterInterval := func(consecutiveErrors int) time.Duration {
		// ±20% jitter spreads fleet polls; error backoff (up to 4x) keeps a
		// sick slot from being hammered
		interval := self.pollInterval + time.Duration((mathrand.Float64()*0.4-0.2)*float64(self.pollInterval))
		return interval << consecutiveErrors
	}

	consecutiveErrors := 0
	tick := 0
	// the poll deadline is absolute so a stream of deltas cannot starve the
	// corrective poll (PEERSSTREAMS2.md §5.4). Its one timer waits on the
	// sweep, which a delta or snapshot leaves armed: a time.After per pass
	// left a runtime timer in a P's heap as a zombie after each one
	// (CPUOPT7 §11).
	nextPollTime := time.Now().Add(jitterInterval(0))
	pollTimer := self.timerSweep.NewTimer(time.Until(nextPollTime))
	defer pollTimer.Stop()
	if self.afterPollArmForTest != nil {
		self.afterPollArmForTest(nextPollTime)
	}
	for {
		select {
		case <-self.ctx.Done():
			return
		case delta := <-self.deltas:
			// contain redis panics to the delta; a failed delta read degrades
			// to a forced resync, never a lost change. Resync (not a bare
			// flag store) so the repair wakes promptly instead of waiting
			// for the next poll
			if r := server.HandleError(func() {
				handleDelta(delta)
			}); r != nil {
				self.Resync()
			}
			continue
		case <-self.snapshotReady:
			self.snapshotLock.Lock()
			snapshot := self.pendingSnapshot
			self.pendingSnapshot = nil
			self.snapshotLock.Unlock()
			if snapshot != nil {
				if r := server.HandleError(func() {
					applyReset(snapshot)
				}); r != nil {
					self.Resync()
				}
			}
			continue
		case <-self.resync:
		case <-pollTimer.C:
		}

		tick += 1
		force := self.forceResync.Swap(false)
		// contain redis panics to the tick: a failed poll must never kill the
		// listener (2026-07-15: panicked listeners died permanently and their
		// clients silently stopped receiving peer updates). The periodic full
		// read (fullReadEvery) re-reads the snapshot as a cheap hygiene check;
		// it still only delivers on a version change. A forced resync (dropped
		// or failed key events, subscriber (re)connect) always full-reads.
		if r := server.HandleError(func() {
			if force {
				synced = false
			}
			if !synced ||
				(0 < self.fullReadEvery && tick%self.fullReadEvery == 0) ||
				GetNetworkPeerEventId(self.ctx, self.networkId) != eventId {
				reset()
			}
		}); r != nil {
			consecutiveErrors = min(consecutiveErrors+1, 2)
			if force {
				// the resync did not complete; keep it pending
				self.forceResync.Store(true)
			}
		} else {
			consecutiveErrors = 0
		}
		// a resync's full read counts as the poll, so it moves the deadline
		// too, and a fire not yet received is discarded
		nextPollTime = time.Now().Add(jitterInterval(consecutiveErrors))
		pollTimer.Reset(time.Until(nextPollTime))
		if self.afterPollArmForTest != nil {
			self.afterPollArmForTest(nextPollTime)
		}
	}
}

func (self *NetworkPeerListener) Close() {
	self.cancel()
}

// CloseAndWait cancels the listener and joins its poll worker and any callback
// already admitted by that worker. A listener callback must not call this
// method because it would wait for itself; it may call the non-joining Close.
func (self *NetworkPeerListener) CloseAndWait() {
	self.Close()
	<-self.done
	if self.afterCloseWaitForTest != nil {
		self.afterCloseWaitForTest()
	}
}

type NetworkPeersResult struct {
	// connected peers
	Peers []*NetworkPeer `json:"peers"`
	// disconnect markers within the disconnected window
	Disconnected      []*NetworkPeer `json:"disconnected,omitempty"`
	DisconnectedCount int            `json:"disconnected_count"`

	Error *NetworkPeersError `json:"error,omitempty"`
}

type NetworkPeersError struct {
	Message string `json:"message"`
}

// GetNetworkPeersForSession backs the fast peer discovery api. Allowed for
// network-level non-guest sessions (all peers) and top-level client sessions
// (peers excluding self). Reads only the redis peer registry.
func GetNetworkPeersForSession(session *session.ClientSession) (*NetworkPeersResult, error) {
	var selfClientId *server.Id
	if session.ByJwt.ClientId != nil {
		// only top-level clients have peers
		clientId := *session.ByJwt.ClientId
		topLevel := false
		isolated := false
		server.Db(session.Ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				session.Ctx,
				`
					SELECT
						network_client.source_client_id,
						EXISTS (
							SELECT 1 FROM network_client_acl_group
							WHERE
								network_client_acl_group.client_id = network_client.client_id AND
								network_client_acl_group.acl_group = 'isolated'
						) AS is_isolated
					FROM network_client
					WHERE
						network_client.client_id = $1 AND
						network_client.network_id = $2 AND
						network_client.active = true
				`,
				clientId,
				session.ByJwt.NetworkId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					var sourceClientId *server.Id
					server.Raise(result.Scan(&sourceClientId, &isolated))
					topLevel = sourceClientId == nil
				}
			})
		})
		if !topLevel {
			return &NetworkPeersResult{
				Error: &NetworkPeersError{
					Message: "Not allowed.",
				},
			}, nil
		}
		if isolated {
			// an isolated client receives no peer list
			return &NetworkPeersResult{
				Peers: []*NetworkPeer{},
			}, nil
		}
		selfClientId = &clientId
	}

	_, allPeers := GetNetworkPeers(session.Ctx, session.ByJwt.NetworkId)

	result := &NetworkPeersResult{
		Peers: []*NetworkPeer{},
	}
	for _, peer := range allPeers {
		if selfClientId != nil && peer.ClientId == *selfClientId {
			continue
		}
		if peer.DisconnectTime != nil {
			result.Disconnected = append(result.Disconnected, peer)
		} else {
			result.Peers = append(result.Peers, peer)
		}
	}
	result.DisconnectedCount = len(result.Disconnected)

	return result, nil
}

// §8.19's peer-list filter (ACL-M6-04; R-ACL-1, R-ACL-8, D-ACL-11). In a network
// with a head row, while the process's contract gate is on, the resident sends
// a client only the peers it may reach: reach(client, peer) in the network's
// verified state, as §8.10's contract rule reads it, D-ACL-5's legacy rule
// included. The list is one complete per-network list, read once and shared by
// every listener of the network (PEERSSTREAMS2.md), so the filter runs at send,
// per client, on a new slice, and never touches the shared peers. A network with
// no head row, or a process with no gate on, keeps today's exact path and reads
// nothing more (R-ACL-8). A state that is not loaded, or a fact the filter
// cannot read, sends an empty list, never an unfiltered one. Isolated clients
// stay as they are: unlisted, and sent no list (network_client_acl_group).
//
// The facts are each client's subject as the contract gate reads a contract's
// end (ProvideRelationshipAclEnd), read for a batch of clients in one query and
// kept per process: a client's subject, binding and owner row do not change
// once its binding is written, so only those facts are kept, for FactsTtl, and
// a sidecar's client read before its binding is read again next time. The
// filter itself reads memory only.

// Tunables of the peer filter's facts.
type NetworkPeerAclSettings struct {
	// How long a client's settled facts answer before they are read again: its
	// subject, binding and owner row are fixed once its binding is written, so
	// this bounds only what a removed client costs to keep.
	FactsTtl time.Duration
	// The most clients' facts one process keeps; a read past it empties the
	// cache first.
	FactsMaxCount int
	// How long one read of a batch's facts may run.
	FactsTimeout time.Duration
}

func DefaultNetworkPeerAclSettings() *NetworkPeerAclSettings {
	return &NetworkPeerAclSettings{
		FactsTtl:      10 * time.Minute,
		FactsMaxCount: 100 * 1000,
		FactsTimeout:  5 * time.Second,
	}
}

// The facts a network's peer filter needs are not linked here (MG0, MG1, MG2).
var ErrNetworkPeerAclUnavailable = errors.New("Peer facts need MG0, MG1 and MG2.")

// One client's facts as the cache keeps them.
type networkPeerAclFactsEntry struct {
	networkId  server.Id
	end        *ProvideRelationshipAclEnd
	expireTime time.Time
}

// The process's settled facts by client.
type networkPeerAclFactsCache struct {
	stateLock       sync.Mutex
	clientIdEntries map[server.Id]networkPeerAclFactsEntry
}

var networkPeerAclFacts = &networkPeerAclFactsCache{
	clientIdEntries: map[server.Id]networkPeerAclFactsEntry{},
}

// Empties the process's facts, for tests.
func Testing_ClearNetworkPeerAclFacts() {
	networkPeerAclFacts.stateLock.Lock()
	defer networkPeerAclFacts.stateLock.Unlock()
	networkPeerAclFacts.clientIdEntries = map[server.Id]networkPeerAclFactsEntry{}
}

// Whether an end's facts are settled: a sidecar's client once its binding is
// written, or any client that is no sidecar's.
func (self *ProvideRelationshipAclEnd) settled() bool {
	return self.SidecarId != nil || !(self.StrictExp || self.Tagged)
}

// The facts of clientIds in networkId: each kept one that is fresh, the rest
// read in one query. A client the query does not find active in the network
// maps to nothing. Errs, with nothing answered, when the read fails.
func GetNetworkPeerAclEnds(ctx context.Context, networkId server.Id, clientIds []server.Id) (map[server.Id]*ProvideRelationshipAclEnd, error) {
	if !server.SidecarMg0Linked() || !server.SidecarMg1Linked() || !server.SidecarMg2Linked() {
		return nil, ErrNetworkPeerAclUnavailable
	}
	settings := DefaultNetworkPeerAclSettings()
	now := time.Now()
	ends := make(map[server.Id]*ProvideRelationshipAclEnd, len(clientIds))
	missing := []server.Id{}
	func() {
		networkPeerAclFacts.stateLock.Lock()
		defer networkPeerAclFacts.stateLock.Unlock()
		for _, clientId := range clientIds {
			entry, found := networkPeerAclFacts.clientIdEntries[clientId]
			if found && entry.networkId == networkId && now.Before(entry.expireTime) {
				ends[clientId] = entry.end
			} else if !slices.Contains(missing, clientId) {
				missing = append(missing, clientId)
			}
		}
	}()
	if len(missing) == 0 {
		return ends, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, settings.FactsTimeout)
	defer cancel()
	read := map[server.Id]*ProvideRelationshipAclEnd{}
	if r := server.HandleError(func() {
		server.Db(readCtx, func(conn server.PgConn) {
			result, err := conn.Query(
				readCtx,
				`
					SELECT
						c.client_id`+networkClientAclEndColumns("c")+`
					FROM network_client c`+networkClientAclEndJoins("c")+`
					WHERE
						c.network_id = $1 AND
						c.client_id = ANY($2) AND
						c.active = true
				`,
				networkId,
				missing,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					scan := &provideRelationshipAclScan{}
					server.Raise(result.Scan(append([]any{&clientId}, scan.destinations()...)...))
					read[clientId] = scan.end(&networkId)
				}
			})
		})
	}); r != nil {
		return nil, fmt.Errorf("peer facts: %v", r)
	}
	func() {
		networkPeerAclFacts.stateLock.Lock()
		defer networkPeerAclFacts.stateLock.Unlock()
		if settings.FactsMaxCount < len(networkPeerAclFacts.clientIdEntries)+len(read) {
			networkPeerAclFacts.clientIdEntries = map[server.Id]networkPeerAclFactsEntry{}
		}
		for clientId, end := range read {
			if end.settled() {
				networkPeerAclFacts.clientIdEntries[clientId] = networkPeerAclFactsEntry{
					networkId:  networkId,
					end:        end,
					expireTime: now.Add(settings.FactsTtl),
				}
			}
		}
	}()
	for clientId, end := range read {
		ends[clientId] = end
	}
	return ends, nil
}

// The peers of peers a client may be sent under view (§8.19), in a new slice:
// every peer for an unfiltered view, none for an unavailable one, and for a
// filtered one each peer the viewer may reach, a disconnect marker included, so
// a client learns nothing of a peer it may not reach, even its leaving. ends
// holds the viewer's facts and each peer's; a peer with none is not sent, and a
// viewer with none is sent nothing.
func FilterNetworkPeers(
	view sidecar.AclPeerView,
	viewerId server.Id,
	ends map[server.Id]*ProvideRelationshipAclEnd,
	peers []*NetworkPeer,
	now time.Time,
) []*NetworkPeer {
	switch view.Listing {
	case sidecar.AclPeerListingUnfiltered:
		return slices.Clone(peers)
	case sidecar.AclPeerListingFiltered:
	default:
		return []*NetworkPeer{}
	}
	listed := []*NetworkPeer{}
	viewerEnd := ends[viewerId]
	if viewerEnd == nil {
		return listed
	}
	viewer := viewerEnd.ContractEnd()
	for _, peer := range peers {
		peerEnd := ends[peer.ClientId]
		if peerEnd == nil {
			continue
		}
		peerContractEnd := peerEnd.ContractEnd()
		if view.Listed(&viewer, &peerContractEnd, now) {
			listed = append(listed, peer)
		}
	}
	return listed
}
