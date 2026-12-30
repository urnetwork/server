package model

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The Embed plan's per-network client allowance (EMBED1.md).
//
// A network without a `network_top_level_client_limit` row may have as many
// top-level clients as it likes (owner decision 1530: "remove the older limit
// and just keep the concurrent device limit"), and its tier's pro.yml
// `concurrent_clients` says how many are connected at once.
// Ops sets a row for a network on an Embed plan (`bringyourctl network
// client-limit`), and the row's limit is then the network's client allowance
// for both: the AuthNetworkClient create cap and the concurrent connection
// limit (NetworkConcurrentClientsExceeded, CanConnectNetworkPeer and the
// provider intent's normal client limit). Both stay gated by
// enforce_concurrent_clients. The peer valve (peer_model.go) goes by its own
// constant, so a large embedded network keeps its peer list off and its users
// stay invisible to each other; past it the create cap alone holds such a
// network (networkClientsUncounted).
//
// A provider is no device: a provider install by its record, and one from
// before the records by what the server measured (recordlessProviderSql). So
// neither counts among the devices GET /network/embed reports for a network
// without a row, nor among an app's newest devices
// (network_client_list_newest.go). An Embed plan row counts every installation
// but the recorded ones, as its allowance is agreed.

// The largest limit ops may set. The create cap counts with `LIMIT limit+1`,
// so the bound also bounds that scan.
const MaxNetworkTopLevelClientLimit = 10_000_000

var ErrNetworkNotFound = errors.New("Network does not exist.")

type NetworkTopLevelClientLimit struct {
	NetworkId server.Id
	// 0 without Override: no limit on how many top-level clients the network has
	Limit int
	// whether the network has an Embed plan row
	Override bool
}

// readNetworkTopLevelClientLimit returns the network's Embed plan allowance and
// whether it has one. A network without one has no limit of its top-level
// clients, and reads 0 and false.
func readNetworkTopLevelClientLimit(ctx context.Context, query server.PgCanQuery, networkId server.Id) (limit int, override bool) {
	result, err := query.Query(
		ctx,
		`
			SELECT top_level_client_limit
			FROM network_top_level_client_limit
			WHERE network_id = $1
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&limit))
			override = true
		}
	})
	return
}

// networkTopLevelClientCapReached reports whether the network has no room for
// one more device under the create cap: its clients reach its Embed plan's
// allowance. The count stops one past the limit, since only the threshold
// matters. A network without an Embed plan row has no cap, and nothing is
// counted for it.
func networkTopLevelClientCapReached(ctx context.Context, query server.PgCanQuery, networkId server.Id) bool {
	limit, capped := readNetworkTopLevelClientLimit(ctx, query, networkId)
	return capped && limit <= countNetworkActiveTopLevelClients(ctx, query, networkId, limit+1, topLevelClientCountExamineBudget)
}

// The create cap's refusal of a device, the check AuthNetworkClient makes in
// its transaction, read before it on a pooled connection: nil when there is
// room, while enforcement is dark (no i/o), and for a create the cap exempts (a
// provider install, a hosted proxy, an ancillary client). A registration over
// the cap is refused with it before the network's allocation lock
// (authNetworkClientWithParentState); the transaction decides every other
// create as before. Only a network with an Embed plan row has a cap.
func topLevelClientCapRefusalBeforeTx(ctx context.Context, networkId server.Id, authClient *AuthNetworkClientArgs) *AuthNetworkClientError {
	if !Pro().EnforceConcurrentClients || authClient.ProvideIntent || authClient.ProxyConfig != nil || authClient.SourceClientId != nil {
		return nil
	}
	exceeded := false
	server.Db(ctx, func(conn server.PgConn) {
		exceeded = networkTopLevelClientCapReached(ctx, conn, networkId)
	})
	if !exceeded {
		return nil
	}
	return topLevelClientCapRefusal()
}

// The create cap's refusal. It names no limit of a plan, since no plan has one
// (owner decision 1530): the caller is a business's app under its Embed plan.
func topLevelClientCapRefusal() *AuthNetworkClientError {
	return &AuthNetworkClientError{
		ClientLimitExceeded: true,
		Message:             "Client limit exceeded.",
	}
}

// The most active top-level clients one count reads to find the network's
// devices among them (countNetworkActiveTopLevelClients for the create cap,
// countNetworkActiveDevices). A network whose top-level clients are mostly
// hosted proxies can hold thousands more of them than devices, and the count
// skips those, so the read is bounded rather than walking them all on every
// create. A network with more top-level clients than this is counted from the
// first this many, which can only undercount: the cap then lets a create
// through rather than refusing one. An Embed plan row above it reads up to its
// limit. Variable only so tests can change it.
var topLevelClientCountExamineBudget = 50_000

// Testing_SetTopLevelClientCountExamineBudget sets the read bound of the create
// cap's count and returns a function that restores it. Tests that use it must
// not run in parallel.
func Testing_SetTopLevelClientCountExamineBudget(budget int) func() {
	prev := topLevelClientCountExamineBudget
	topLevelClientCountExamineBudget = budget
	return func() {
		topLevelClientCountExamineBudget = prev
	}
}

// The most clients one count looks up provider evidence for
// (recordlessProviderSql): the clients left of the examined ones once the
// provider installs and hosted proxies are out. It keeps the count short for a
// network with very many providers from before the install records. As with
// topLevelClientCountExamineBudget, a network with more is counted from the
// first this many, which can only undercount. Variable only so tests can change
// it.
var topLevelClientEvidenceBudget = 5_000

// Testing_SetTopLevelClientEvidenceBudget sets the evidence bound of the
// devices' count and returns a function that restores it. Tests that use it must
// not run in parallel.
func Testing_SetTopLevelClientEvidenceBudget(budget int) func() {
	prev := topLevelClientEvidenceBudget
	topLevelClientEvidenceBudget = budget
	return func() {
		topLevelClientEvidenceBudget = prev
	}
}

// Providers created from this time on have an install record: our released
// provider programs declare provide intent when they register, and the server
// records it (network_client_provider_intent). A program that does not declare
// it registers a device. A provider created before this time may have no record,
// and is recognized by recordlessProviderSql instead. The time is fixed and
// past, so no new client joins that group, and the idle reaper
// (TopLevelClientIdleExpiration) empties it.
var providerInstallRecordsSince = time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)

// recordlessProviderSql is true for a provider from before the install records:
// a client created before providerInstallRecordsSince that is set to provide
// publicly now, and that the server itself has used as a provider, which its
// own probe's measured outcomes show (provider_egress_probe_cycle), passed or
// failed. The client's word alone, the public provide key, is not enough. A
// provider whose probes fail is a provider still; whether it is exempt from the
// concurrent limit stays the connection gate's decision
// (provider_intent_model.go).
//
// The caller names the parameters that hold the public provide mode and
// providerInstallRecordsSince. The lookups are fenced (OFFSET 0): each stays
// one primary key probe for a client, never a read of either table whole. The
// caller supplies trusted SQL expressions, never request text.
func recordlessProviderSql(clientIdExpression string, createTimeExpression string, publicModeParam string, recordsSinceParam string) string {
	return fmt.Sprintf(`(
						%[2]s < %[4]s AND
						EXISTS (
							SELECT 1 FROM provide_key
							WHERE
								provide_key.client_id = %[1]s AND
								provide_key.provide_mode = %[3]s
							OFFSET 0
						) AND
						EXISTS (
							SELECT 1 FROM provider_egress_probe_cycle
							WHERE
								provider_egress_probe_cycle.client_id = %[1]s AND
								0 < provider_egress_probe_cycle.outcome_count
							OFFSET 0
						)
					)`, clientIdExpression, createTimeExpression, publicModeParam, recordsSinceParam)
}

// countNetworkActiveTopLevelClients counts the network's active top-level
// clients (no source_client_id) that are neither provider installs nor hosted
// proxies, nor, where MG0 is linked, declared no-egress sidecars (DESIGN.md
// 20.8): what an Embed plan's allowance counts, for the AuthNetworkClient
// create cap and GET /network/embed. A hosted proxy is governed by its own cap
// and create rate (network_client_proxy_limit.go), not by this one (owner
// decision 2026-11-08), so a network with many proxies can still add its
// devices. The count stops at scanLimit clients: the create cap passes its limit + 1, since only the
// threshold matters there, and GET /network/embed passes the largest allowance
// + 1, so its count is exact for any allowance. It reads at most examineLimit
// top-level clients to find them (topLevelClientCountExamineBudget).
func countNetworkActiveTopLevelClients(ctx context.Context, query server.PgCanQuery, networkId server.Id, scanLimit int, examineLimit int) int {
	count := 0
	result, err := query.Query(
		ctx,
		`
			SELECT COUNT(*) AS top_level_client_count
			FROM (
				SELECT 1
				FROM (
					SELECT network_client.client_id
					FROM network_client
					WHERE
						network_client.network_id = $1 AND
						network_client.active = true AND
						network_client.source_client_id IS NULL
					LIMIT $3
				) top_level
				WHERE
					NOT EXISTS (
						SELECT 1 FROM network_client_provider_intent
						WHERE network_client_provider_intent.client_id = top_level.client_id
					) AND
					NOT EXISTS (
						SELECT 1 FROM proxy_device_config
						WHERE proxy_device_config.client_id = top_level.client_id
					)`+notDeclaredNoEgressClientSql("top_level.client_id")+`
				LIMIT $2
			) t
		`,
		networkId,
		scanLimit,
		max(scanLimit, examineLimit),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&count))
		}
	})
	return count
}

// The devices of countNetworkActiveDevices. $1 the network, $2 the most devices
// to count, $3 the most top-level clients to read, $4 the most of them to look
// up provider evidence for, $5 the public provide mode, $6
// providerInstallRecordsSince. The inner limits are fences too: the evidence is
// looked up only for clients that are neither provider installs nor hosted
// proxies nor, where MG0 is linked, declared no-egress sidecars, one at a time,
// until $2 devices are found.
var countNetworkActiveDevicesSql = `
			SELECT COUNT(*) AS device_count
			FROM (
				SELECT 1
				FROM (
					SELECT top_level.client_id, top_level.create_time
					FROM (
						SELECT network_client.client_id, network_client.create_time
						FROM network_client
						WHERE
							network_client.network_id = $1 AND
							network_client.active = true AND
							network_client.source_client_id IS NULL
						LIMIT $3
					) top_level
					WHERE
						NOT EXISTS (
							SELECT 1 FROM network_client_provider_intent
							WHERE network_client_provider_intent.client_id = top_level.client_id
						) AND
						NOT EXISTS (
							SELECT 1 FROM proxy_device_config
							WHERE proxy_device_config.client_id = top_level.client_id
						)` + notDeclaredNoEgressClientSql("top_level.client_id") + `
					LIMIT $4
				) candidate
				WHERE NOT ` + recordlessProviderSql("candidate.client_id", "candidate.create_time", "$5", "$6") + `
				LIMIT $2
			) t
		`

// countNetworkActiveDevices counts the devices of a network without an Embed
// plan row, which GET /network/embed reports: the clients of
// countNetworkActiveTopLevelClients without the providers from before the
// install records (recordlessProviderSql). It stops
// at scanLimit devices, reads at most examineLimit top-level clients, and looks
// up provider evidence for at most topLevelClientEvidenceBudget of them, so it
// stays short for a network with any number of providers. Neither bound is
// under scanLimit. A network with more clients than a bound is counted from the
// first ones alone, so the count is a lower bound there.
func countNetworkActiveDevices(ctx context.Context, query server.PgCanQuery, networkId server.Id, scanLimit int, examineLimit int) int {
	count := 0
	result, err := query.Query(
		ctx,
		countNetworkActiveDevicesSql,
		networkId,
		scanLimit,
		max(scanLimit, examineLimit),
		max(scanLimit, topLevelClientEvidenceBudget),
		ProvideModePublic,
		providerInstallRecordsSince,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&count))
		}
	})
	return count
}

func GetNetworkTopLevelClientLimit(ctx context.Context, networkId server.Id) *NetworkTopLevelClientLimit {
	limit := &NetworkTopLevelClientLimit{
		NetworkId: networkId,
	}
	server.Db(ctx, func(conn server.PgConn) {
		limit.Limit, limit.Override = readNetworkTopLevelClientLimit(ctx, conn, networkId)
	})
	return limit
}

func networkTopLevelClientLimitMessage(limit int) string {
	if limit < 1 || MaxNetworkTopLevelClientLimit < limit {
		return fmt.Sprintf("The limit must be between 1 and %d.", MaxNetworkTopLevelClientLimit)
	}
	return ""
}

// networkExistsInTx reports whether the network exists.
func networkExistsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (exists bool) {
	result, err := tx.Query(ctx, `SELECT true FROM network WHERE network_id = $1`, networkId)
	server.WithPgResult(result, err, func() {
		exists = result.Next()
	})
	return
}

func upsertNetworkTopLevelClientLimitInTx(ctx context.Context, tx server.PgTx, networkId server.Id, limit int, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_top_level_client_limit (
				network_id,
				top_level_client_limit,
				update_time
			)
			VALUES ($1, $2, $3)
			ON CONFLICT (network_id) DO UPDATE
			SET
				top_level_client_limit = $2,
				update_time = $3
		`,
		networkId,
		limit,
		now,
	))
}

func deleteNetworkTopLevelClientLimitInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`DELETE FROM network_top_level_client_limit WHERE network_id = $1`,
		networkId,
	))
}

// SetNetworkTopLevelClientLimit sets the Embed plan limit for a network.
func SetNetworkTopLevelClientLimit(ctx context.Context, networkId server.Id, limit int) error {
	if message := networkTopLevelClientLimitMessage(limit); message != "" {
		return errors.New(message)
	}
	var returnErr error
	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = nil
		if !networkExistsInTx(ctx, tx, networkId) {
			returnErr = ErrNetworkNotFound
			return
		}
		upsertNetworkTopLevelClientLimitInTx(ctx, tx, networkId, limit, server.NowUtc())
	})
	if returnErr == nil {
		// this process enforces the change at once; others within the cache ttl
		networkClientLimitLocal.Remove(networkId)
		embedAllowances.Reset()
	}
	return returnErr
}

// ClearNetworkTopLevelClientLimit takes the Embed plan limit away: the network
// has no limit of top-level clients again.
func ClearNetworkTopLevelClientLimit(ctx context.Context, networkId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		deleteNetworkTopLevelClientLimitInTx(ctx, tx, networkId)
	})
	networkClientLimitLocal.Remove(networkId)
	embedAllowances.Reset()
}

// The concurrent gates read the override on every connection activation while
// enforcement is on, and ops changes it rarely, so each process keeps it for a
// short ttl. Set and Clear refresh this process at once; other processes pick
// the change up within the ttl.
const networkClientLimitLocalCacheTtl = 30 * time.Second

// A full cache restarts rather than growing; misses reload from the db.
const networkClientLimitLocalCacheMaxSize = 8192

type networkClientLimitLocalEntry struct {
	limit    int
	override bool
	expiry   time.Time
}

type networkClientLimitLocalCache struct {
	stateLock sync.Mutex
	entries   map[server.Id]networkClientLimitLocalEntry
}

func newNetworkClientLimitLocalCache() *networkClientLimitLocalCache {
	return &networkClientLimitLocalCache{
		entries: map[server.Id]networkClientLimitLocalEntry{},
	}
}

func (self *networkClientLimitLocalCache) Get(networkId server.Id, now time.Time) (entry networkClientLimitLocalEntry, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entry, ok = self.entries[networkId]
	if ok && !now.Before(entry.expiry) {
		delete(self.entries, networkId)
		return networkClientLimitLocalEntry{}, false
	}
	return entry, ok
}

func (self *networkClientLimitLocalCache) Put(networkId server.Id, entry networkClientLimitLocalEntry) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if _, ok := self.entries[networkId]; !ok && networkClientLimitLocalCacheMaxSize <= len(self.entries) {
		clear(self.entries)
	}
	self.entries[networkId] = entry
}

func (self *networkClientLimitLocalCache) Remove(networkId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.entries, networkId)
}

func (self *networkClientLimitLocalCache) Clear() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	clear(self.entries)
}

var networkClientLimitLocal = newNetworkClientLimitLocalCache()

// Testing_ClearNetworkClientLimitCache drops this process's cached overrides,
// so a test observes a row written directly to the db.
func Testing_ClearNetworkClientLimitCache() {
	networkClientLimitLocal.Clear()
	embedAllowances.Reset()
}

// Testing_NetworkClientLimitCached returns the Embed plan override this
// process's cache holds for the network, and whether it holds an entry,
// whatever the entry's expiry.
func Testing_NetworkClientLimitCached(networkId server.Id) (override bool, cached bool) {
	networkClientLimitLocal.stateLock.Lock()
	defer networkClientLimitLocal.stateLock.Unlock()
	entry, cached := networkClientLimitLocal.entries[networkId]
	return entry.override, cached
}

// networkClientLimitOverride returns the network's Embed plan limit and
// whether it has one, through the process cache.
func networkClientLimitOverride(ctx context.Context, networkId server.Id) (limit int, override bool) {
	now := server.NowUtc()
	if entry, ok := networkClientLimitLocal.Get(networkId, now); ok {
		return entry.limit, entry.override
	}
	clientLimit := GetNetworkTopLevelClientLimit(ctx, networkId)
	networkClientLimitLocal.Put(networkId, networkClientLimitLocalEntry{
		limit:    clientLimit.Limit,
		override: clientLimit.Override,
		expiry:   now.Add(networkClientLimitLocalCacheTtl),
	})
	return clientLimit.Limit, clientLimit.Override
}

// readNetworkClientLimitLocalEntry reads the network's Embed plan limit on the
// caller's own connection or transaction, as an entry of the process cache.
// The caller puts it in the cache once it may publish the read, which keeps a
// hosted mint to its one pooled connection (authNetworkClientWithParentState).
func readNetworkClientLimitLocalEntry(ctx context.Context, query server.PgCanQuery, networkId server.Id) networkClientLimitLocalEntry {
	now := server.NowUtc()
	limit, override := readNetworkTopLevelClientLimit(ctx, query, networkId)
	return networkClientLimitLocalEntry{
		limit:    limit,
		override: override,
		expiry:   now.Add(networkClientLimitLocalCacheTtl),
	}
}

// networkConcurrentClientLimit is the network's concurrent connected top-level
// client limit, whether or not it is enforced: the Embed plan row's limit when
// the network has one, otherwise its tier's pro.yml concurrent_clients. Zero or
// less is unlimited. The tier is only read for a network without a row.
func networkConcurrentClientLimit(ctx context.Context, networkId server.Id) int {
	limit, _, _ := networkConcurrentClientLimitTier(ctx, networkId, "")
	return limit
}

// networkConcurrentClientLimitTier is networkConcurrentClientLimit with where
// the limit comes from: override is true for an Embed plan row, and isPro is
// whether the network's tier is a paid one, only for a network without a row,
// so it is false whenever override is true.
//
// tier is the network's where the caller has read it, and "" has it read here,
// live (never from a jwt claim). It is NetworkTierOf's, the reading that
// GET /sidecar/limits names, and not IsProNetwork's: each has a cache entry of
// its own, so where a plan starts or ends with no writer they can differ for
// ProCacheTtl and ProLocalCacheTtl, and the answer would name one plan with
// the other's number of devices.
func networkConcurrentClientLimitTier(ctx context.Context, networkId server.Id, tier NetworkTier) (limit int, override bool, isPro bool) {
	if limit, override := networkClientLimitOverride(ctx, networkId); override {
		return limit, true, false
	}
	if tier == "" {
		tier = NetworkTierOf(ctx, networkId)
	}
	isPro = tier != NetworkTierFree
	return Pro().MaxConcurrentClients(isPro), false, isPro
}

// networkConcurrentClientLimitRefusal is the client-creation refusal of a
// network that already has its plan's full complement of connected top-level
// clients, or nil when there is room. While enforcement is dark it is nil at
// once, with no redis and no db lookup. See concurrentClientLimitRefusal for
// what the refusal offers. A network on an Embed plan whose peers are off counts
// only its providers (networkClientsUncounted), so the ordinary clients this gate
// creates are not held against them, as CanConnectNetworkPeer does not hold
// their connections.
//
// A count that does not read refuses nobody (owner decision 1496): the
// connection's gate decides.
func networkConcurrentClientLimitRefusal(ctx context.Context, networkId server.Id) (refusal *AuthNetworkClientError) {
	// dark, or no pro.yml at all -> no limit, and no i/o to find that out
	if !ConcurrentClientsEnforced() {
		return nil
	}
	if err := server.HandleError(func() {
		if networkClientsUncounted(ctx, networkId, NetworkPeersEnabled(ctx, networkId)) {
			return
		}
		limit, override, isPro := networkConcurrentClientLimitTier(ctx, networkId, "")
		connectedCount := GetNetworkEnforceableConnectedCount(ctx, networkId)
		if concurrentClientLimitExceeded(limit, connectedCount) {
			refusal = concurrentClientLimitRefusal(override, isPro, limit, Pro().MaxConcurrentClients(true), connectedCount)
		}
	}); err != nil {
		glog.Warningf("[nc][%s]the connected clients did not read, so nothing is refused for them: %v\n", networkId, err)
		return nil
	}
	return refusal
}

// The refusal of a client limit as a sidecar.QuotaRefusal, or nil for a refusal
// that names no limit.
func (self *AuthNetworkClientError) quotaRefusal() *sidecar.QuotaRefusal {
	if self == nil || self.LimitKey == "" {
		return nil
	}
	return &sidecar.QuotaRefusal{
		LimitKey: self.LimitKey,
		Limit:    self.Limit,
		Used:     self.Used,
		Upgrade:  self.UpgradeRequired,
	}
}

// addProxyClientLimitToClientList marks each listed hosted proxy that the
// connection-activation gate refuses now (CanConnectNetworkPeer): the
// network's connected top-level clients fill its limit, and the proxy is not
// one of them. Its device is then closed with the client limit close when it
// goes active, holds off for at least 15 minutes (connect
// transport_client_limit.go), and its traffic waits; the extension's health
// check sees only a proxy that does not answer, and showed the wait for a
// provider. Each such proxy carries the refusal client creation gives at the
// limit (networkConcurrentClientLimitRefusal), so a client says what the
// apps say for a held device: Get Pro when upgrade_required, otherwise free a
// slot. Nothing changes who is refused or when. A network with room, with its
// peers off, or with enforcement dark marks none, and only a network at its
// limit reads which proxies are connected. Read best effort: a list that
// cannot reach it still lists the proxies, with no marks.
func addProxyClientLimitToClientList(ctx context.Context, networkId server.Id, result *NetworkClientsResult) {
	err := server.HandleError(func() {
		refusal := networkConcurrentClientLimitRefusal(ctx, networkId)
		if refusal == nil || len(result.Clients) == 0 {
			return
		}
		clientIds := make([]server.Id, 0, len(result.Clients))
		for _, client := range result.Clients {
			clientIds = append(clientIds, client.ClientId)
		}
		connected := networkPeersConnected(ctx, networkId, clientIds)
		for _, client := range result.Clients {
			if !connected[client.ClientId] {
				clientRefusal := *refusal
				client.ClientLimit = &clientRefusal
			}
		}
	})
	if err != nil {
		glog.Infof("[nc][%s]proxy client limit unread, listed without it: %v\n", networkId, err)
		for _, client := range result.Clients {
			client.ClientLimit = nil
		}
	}
}

// ClientLimitUpgradeClaim is the client_limit_upgrade claim of a client token
// of the network (session.ByJwt.ClientLimitUpgrade): whether UR Pro raises the
// network's concurrent client limit. The apps' sdk offers the upgrade for a
// client limit hold only when it is true, since the hold's close says nothing
// about the plan. Pro is the network's live tier, read by the caller; the
// Embed allowance comes through the process cache.
func ClientLimitUpgradeClaim(ctx context.Context, networkId server.Id, isPro bool) *bool {
	_, override := networkClientLimitOverride(ctx, networkId)
	return clientLimitUpgradeClaim(override, isPro)
}

// clientLimitUpgradeClaim is ClientLimitUpgradeClaim from what decides it: no
// plan lifts an Embed allowance, a Pro network is already on the highest
// plan, and a free network gains only when Pro's limit is higher than free's
// (unlimited counts as higher).
func clientLimitUpgradeClaim(override bool, isPro bool) *bool {
	freeLimit := Pro().MaxConcurrentClients(false)
	proLimit := Pro().MaxConcurrentClients(true)
	raises := !override && !isPro && 0 < freeLimit && (proLimit <= 0 || freeLimit < proLimit)
	return &raises
}

// concurrentLimitCreationExempt reports whether a create skips the concurrent
// client limit's creation gate: the sign-in of a URnetwork app (owner decision
// 2026-11-08). The app's client is created, and while the network is over its
// limit the connection gate (CanConnectNetworkPeer) holds the device off, where
// the app shows what to do: Get Pro, and its device list to free a slot. A
// creation refused at sign-in left the new device with no session to reach
// either.
//
// An app is a caller whose client info names one of the apps' device types,
// creating a device rather than a hosted proxy (a proxy keeps the gate, which
// ur.io and the extension prompt on), with a network token: never an API key,
// whose caller is an agent. The client info is the caller's own claim. A caller
// that claims an app only gets clients that the connection gate still holds off
// past the limit, so it uses no more than the limit however many it creates,
// and a client that stays away goes with the idle reaper
// (TopLevelClientIdleExpiration).
func concurrentLimitCreationExempt(authClient *AuthNetworkClientArgs, clientSession *session.ClientSession) bool {
	return authClient.ProxyConfig == nil && isAppSession(clientSession)
}

// isAppSession reports whether the caller names one of the apps' device types
// in its client info, without an API key. It is the caller's own claim.
func isAppSession(clientSession *session.ClientSession) bool {
	if clientSession.ApiKeyAuthenticated {
		return false
	}
	switch clientSession.ClientInfo.DeviceType {
	case "android", "ios", "macos", "windows", "linux":
		return true
	default:
		return false
	}
}

// concurrentClientLimitRefusal is the refusal of a network over its concurrent
// connected client limit. It asks for an upgrade only when an upgrade lifts the
// limit: a network on the free tier, with no Embed plan row, whose Pro tier
// allows more than `connectedCount` (a `proLimit` of zero or less is
// unlimited). A Pro network at the Pro tier's limit, and a network whose
// allowance is an Embed plan row that no plan changes, are told to free a slot
// instead. The apps show the upgrade flow only for upgrade_required, and the
// auth-client handler quotes an agent an x402 Team month, whose clients are
// Pro's, only for it, so neither sells a plan that would not let the client
// connect.
func concurrentClientLimitRefusal(override bool, isPro bool, limit int, proLimit int, connectedCount int) *AuthNetworkClientError {
	reached := fmt.Sprintf("Your plan allows %d devices at once, and %d are connected.", limit, connectedCount)
	if limit == 1 && connectedCount == 1 {
		reached = "Your plan allows one device at once, and one is connected."
	}
	refusal := &AuthNetworkClientError{
		ClientLimitExceeded: true,
		Message:             reached + " Disconnect or remove another device to connect this one.",
		LimitKey:            sidecar.QuotaLimitKeyConcurrentClients,
		Limit:               int64(limit),
		Used:                int64(connectedCount),
	}
	if !override && !isPro && (proLimit <= 0 || connectedCount < proLimit) {
		refusal.UpgradeRequired = true
		refusal.agentMessage = refusal.Message + " For more, a person can add a plan at " + agentPlanUrl + "."
		refusal.Message = reached + " Disconnect another device, or upgrade to UR Pro to connect more."
	}
	return refusal
}

// ConcurrentClientsEnforced reports whether the plan's limit of devices refuses
// anybody now: pro.yml's enforce_concurrent_clients, unless the live switch
// plan_limits is closed. An Embed plan's create cap goes by
// enforce_concurrent_clients alone.
func ConcurrentClientsEnforced() bool {
	return Pro().EnforceConcurrentClients && !planLimitsLifted()
}

// concurrentClientLimitExceeded reports whether a network with `connectedCount`
// connected top-level clients has no room for one more under `limit`. Like
// ProConfig.ConcurrentClientsExceeded it folds in the enforce_concurrent_clients
// rollout switch, so while enforcement is dark it is always false.
func concurrentClientLimitExceeded(limit int, connectedCount int) bool {
	if !ConcurrentClientsEnforced() {
		return false
	}
	if limit <= 0 {
		return false
	}
	return limit <= connectedCount
}
