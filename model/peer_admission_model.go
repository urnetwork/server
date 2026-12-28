package model

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// concurrent_clients' gate at a resident's nomination counts and adds in one step (QD-1480),
// as QD-1400 made sidecar_clients' gate do (sidecar_client_count_model.go).
//
// The count lives in Redis: a network's enforceable connected count is count_clients
// (provider_intent_model.go) over the network's peer registries, {np_<network_id>}connected,
// connected_proxy and connected_provider, with the provider intent exemption, all under the
// network's peer hash tag. The gate used to read that count and write nothing, and a connection
// was marked later: a listed client, an isolated client and a provider install at their
// transport's announce, after its window of up to 5 s (or, with no resident yet, once one
// appeared, registerWhenResident), and a hosted proxy only at its resident's first poll,
// ExchangeResidentTtl/4 after the nomination. Nominations of one network racing inside that gap
// each read the same count and passed, past the limit.
//
// The gate (AdmitNetworkPeer) is now one script under the network's peer hash tag that counts
// and adds. It adds the admitted client to {np_<network_id>}connected_proxy, the registry of
// counted clients that are never listed, scored by the hold's expiry (the resident's ttl past
// the gate), so count_clients counts the client from its gate on, as a normal client, in every
// count: this gate's, the creation cap's (networkConcurrentClientLimitRefusal) and the provider
// intent's normal slot decision. A hosted proxy's or an isolated client's hold is the start of
// its own registration there, which its poll or its announce keeps. A listed client's and a
// provider install's registration takes the hold over: AddNetworkPeer and AddNetworkProviderPeer
// remove it in the script that registers the client, so the client counts once.
//
//   - a client live in any of the three registries is counted already (a reconnect, a resident
//     replacement) and passes: a hold is kept at the later of its expiry and the new one, or a
//     millisecond past the new one when the two are equal, so that no two connections of the
//     client hold one expiry; a registered client's leftover hold goes.
//   - otherwise the client is added while the network's normal count, without it, is below its
//     limit (its Embed plan allowance, else its tier's concurrent_clients), and refused with
//     nothing written when it is not.
//   - from the gate on, the hold is its connection's: a nomination that fails after its gate
//     added the hold releases it (ReleaseNetworkPeerAdmission), and the resident's close removes
//     it (RemoveNetworkPeerHold), each only while the hold still holds the expiry its own
//     connection wrote, so a newer connection's hold stays. A lost release ages out at the
//     hold's expiry, and each gate first removes a bounded batch of expired entries.
//
// Every exemption the gate had stays, in its order, and writes nothing: enforcement dark
// (pro.yml enforce_concurrent_clients false, with no I/O at all), a client that is not top
// level, which belongs to a device that counts already (its Sidecar connection, a session's own
// client, its window and forwarding clients), a connection that declared
// provide intent (judged by its provider intent state, ConnectProviderIntent), a client of
// sidecar.yml's urnetwork_edge (edgeNetworkExempt), and an unknown client, for which it fails
// open. A network without a limit is admitted with nothing counted
// or written. A device whose top-level client is a sidecar's own, egress or not (a computer with
// `ur` alone, a computer in the cloud, a browser on ur.io), counts as any other device (owner
// decision 1515): its hold is the start of its registration in connected_proxy, as an isolated
// client's is. A network whose peers are off (NetworkPeersEnabled) is held to its plan's limit like
// any other (owner decision 1539): its ordinary clients register unlisted, in the provider registry,
// which takes the hold over (AddNetworkUnlistedPeer). Where nothing registers a network's clients,
// on an Embed plan with peers off (networkClientsUncounted) and where the exchange's own peers are
// off (EnableNetworkPeers), nothing would take a hold over or keep it: the gate only checks there,
// and writes nothing.
//
// The device that holds the network's own storage gets in at the limit too (decision 1560): without it
// nobody of the network reaches its log or its files, and a device that took its place while it
// restarted would keep it out. Asked only once the count refused a client, the sockets registry says
// whether that client serves the network's storage now (networkStoreServedBy). It is then added past the
// limit while the network's count without it is no more than the limit, and above that, as after a
// smaller plan, while no other client that was let in so ({np_<network_id>}store_place) is live. It
// counts as one like any device, so nobody else gets in until the count is under the limit.
//
// That a client serves the storage is its own word: it signs the registration itself, and api can't
// read a log that the network keeps on its own devices. What a cheat wins by it is one connected device
// more than its network could have without, never a second, and no data: whom a device lets read is
// decided by the network's log, on the devices.
//
// What the gate costs does not grow with the network: the counts are three ZCOUNTs and the exempt
// index (provider_intent_exempt_index.go), O(log n) each, and an admission writes one entry. Only a
// client at the limit costs the registry's read, and only the storage's device a second count.
//
// What stays soft: when Redis loses the hosted proxy registry, the clients between their gate
// and their registration go uncounted until they register. While a binary without this code
// still registers clients (a rollout with enforcement on), a listed client it registers keeps
// its hold too, and counts twice until the hold's expiry or its next gate.

// How the gate keeps its holds.
type NetworkPeerAdmissionSettings struct {
	// The most expired entries of a network's hosted proxy registry one gate removes, so a gate's
	// work stays bounded. Expired entries count nowhere, so this only bounds the key's size
	// between the registrations' own prunes. Zero or negative removes none.
	PruneLimit int64
}

func DefaultNetworkPeerAdmissionSettings() *NetworkPeerAdmissionSettings {
	return &NetworkPeerAdmissionSettings{
		PruneLimit: 64,
	}
}

var networkPeerAdmissionSettings = DefaultNetworkPeerAdmissionSettings()

// How long the client last let in past the limit as the storage's device is known, from the network's
// last gate on, a refused one too. The key names a device, so it goes with that device
// (releaseRemovedClientSlot) and with the network (removeDeletedNetworkPeerState).
const networkPeerStorePlaceTtl = 7 * 24 * time.Hour

// string: the client id bytes of the client that the gate last let in past the limit, as the device
// that holds the network's storage.
func networkPeerStorePlaceKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}store_place", networkId)
}

// The gate's one step, under the network's peer hash tag. KEYS are providerIntentKeys': the
// intent records, presences and record expiries, the connected, hosted proxy and provider
// registries and the exempt index, and KEYS[8] networkPeerStorePlaceKey's. ARGV[1] is the client's member; ARGV[2] now and ARGV[3] the
// first live expiry, now + 1, in unix ms; ARGV[4] the network's limit, 0 or less for none;
// ARGV[5] the hold's expiry in unix ms, 0 for a gate that only checks and writes nothing;
// ARGV[6] the key's ttl in seconds; ARGV[7] the exempt index's build limit; ARGV[8] the
// prune bound; ARGV[9] 1 for the device that holds the network's storage, else 0; and ARGV[10] the
// ttl of KEYS[8] in seconds. A client live in the connected or provider registry passes, its leftover hold
// removed. One live in the hosted proxy registry, a hold or a hosted proxy's or isolated client's
// registration, passes, its entry kept at the later of its expiry and ARGV[5], or a millisecond
// past ARGV[5] when they are equal. Otherwise count_clients counts the network's normal clients
// without it, and it is added while they are fewer than the limit. The storage's device is added at
// the limit too, and past it while no other client that KEYS[8] names is live, and KEYS[8] then names
// it. A refusal writes nothing.
// Returns {admitted, added, the hold's expiry or 0, the normal count or -1 when none was made,
// count_clients' path or 0}. A run repeated after a lost reply finds its own hold and reports it
// kept, not added, so a nomination failing after it releases nothing, and the hold lapses at its
// expiry.
var networkPeerAdmitScript = redis.NewScript(providerIntentCountLua + `
local pi_key = KEYS[1]
local present_key = KEYS[2]
local expire_key = KEYS[3]
local connected_key = KEYS[4]
local proxy_key = KEYS[5]
local provider_key = KEYS[6]
local index_key = KEYS[7]
local place_key = KEYS[8]

local member = ARGV[1]
local now = ARGV[2]
local live_min = ARGV[3]
local limit = tonumber(ARGV[4])
local expiry_ms = tonumber(ARGV[5])
local key_ttl_seconds = ARGV[6]
local build_limit = ARGV[7]
local prune_limit = tonumber(ARGV[8])
local serves_store = ARGV[9] == '1'
local place_ttl_seconds = ARGV[10]
local live_min_ms = tonumber(live_min)
local hold = 0 < expiry_ms

if hold then
	redis.call('EXPIRE', place_key, place_ttl_seconds)
end

if hold and 0 < prune_limit then
	local expired = redis.call('ZRANGEBYSCORE', proxy_key, '-inf', now, 'LIMIT', 0, prune_limit)
	for _, expired_member in ipairs(expired) do
		redis.call('ZREM', proxy_key, expired_member)
	end
end

for _, registry_key in ipairs({connected_key, provider_key}) do
	local registered = redis.call('ZSCORE', registry_key, member)
	if registered and live_min_ms <= tonumber(registered) then
		if hold then
			redis.call('ZREM', proxy_key, member)
		end
		return {1, 0, 0, -1, 0}
	end
end

local held = redis.call('ZSCORE', proxy_key, member)
if held and live_min_ms <= tonumber(held) then
	if not hold then
		return {1, 0, 0, -1, 0}
	end
	local held_ms = tonumber(held)
	if held_ms <= expiry_ms then
		if held_ms == expiry_ms then
			held_ms = expiry_ms + 1
		else
			held_ms = expiry_ms
		end
		redis.call('ZADD', proxy_key, string.format('%.0f', held_ms), member)
	end
	redis.call('EXPIRE', proxy_key, key_ttl_seconds)
	return {1, 0, held_ms, -1, 0}
end

if limit <= 0 then
	return {1, 0, 0, -1, 0}
end
local normal_count, exempt_count, count_path = count_clients(pi_key, present_key, expire_key, connected_key, proxy_key, provider_key, index_key, live_min, member, build_limit, key_ttl_seconds)
if limit <= normal_count then
	if not (hold and serves_store) then
		return {0, 0, 0, normal_count, count_path}
	end
	if limit < normal_count then
		local placed = redis.call('GET', place_key)
		if placed and placed ~= member then
			for _, registry_key in ipairs({connected_key, proxy_key, provider_key}) do
				local placed_until = redis.call('ZSCORE', registry_key, placed)
				if placed_until and live_min_ms <= tonumber(placed_until) then
					return {0, 0, 0, normal_count, count_path}
				end
			end
		end
	end
	redis.call('SET', place_key, member, 'EX', place_ttl_seconds)
end
if not hold then
	return {1, 0, 0, normal_count, count_path}
end
redis.call('ZADD', proxy_key, ARGV[5], member)
redis.call('EXPIRE', proxy_key, key_ttl_seconds)
return {1, 1, expiry_ms, normal_count, count_path}
`)

// KEYS[1] is networkPeerStorePlaceKey's. Removes it while it names the client ARGV[1]. Returns 1 when it did.
var networkPeerStorePlaceRemoveScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('DEL', KEYS[1])
end
return 0
`)

// Forgets that clientId, a removed client, was let in past the limit as the storage's device.
func removeNetworkPeerStorePlace(ctx context.Context, networkId server.Id, clientId server.Id) {
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(networkPeerStorePlaceRemoveScript.Run(
			ctx, r, []string{networkPeerStorePlaceKey(networkId)}, string(clientId.Bytes()),
		).Err())
	})
}

// networkPeerAdmitScript's KEYS.
func networkPeerAdmitKeys(networkId server.Id) []string {
	return append(providerIntentKeys(networkId), networkPeerStorePlaceKey(networkId))
}

// KEYS[1] is the network's hosted proxy registry. Removes the member ARGV[1] while its expiry
// is still ARGV[2], the one its connection last wrote, so a newer connection's hold, and a
// registration written since, stay. Returns 1 when it removed the entry.
var networkPeerHoldRemoveScript = redis.NewScript(`
local score = redis.call('ZSCORE', KEYS[1], ARGV[1])
if score and tonumber(score) == tonumber(ARGV[2]) then
	redis.call('ZREM', KEYS[1], ARGV[1])
	return 1
end
return 0
`)

// One connection's admission against its network's concurrent_clients, at its nomination.
type NetworkPeerAdmission struct {
	ClientId server.Id
	// Whether the connection may proceed.
	Admitted bool
	// The network whose hosted proxy registry holds the client's hold; nil when the gate holds
	// nothing for this connection: an exempt or already registered client, a gate that only
	// checked, or a refusal.
	NetworkId *server.Id
	// The hold's expiry after the admission, unix ms; 0 for none.
	HoldExpiryMs int64
	// Whether this admission added the hold, rather than finding the client counted already: a
	// nomination that fails after it releases what it added.
	Added bool
	// The network's limit, 0 or less for none, and its normal connected count the gate found
	// without the client, -1 when it counted nothing: a refusal's numbers.
	Limit          int
	ConnectedCount int
}

// The gate at a resident's nomination: whether clientId may become a connected top-level client
// of its network without passing the network's concurrent client limit, the client counted and
// added in one step when it is new (the header). A refusal closes the connection with the client
// limit's 4001. holdTtl is the hold's ttl, the resident's ExchangeResidentTtl, which the
// client's registration takes over within; zero or negative holds nothing, and the gate only
// checks, for an exchange whose peers are off, whose clients are never registered.
func AdmitNetworkPeer(ctx context.Context, clientId server.Id, provideIntent bool, holdTtl time.Duration) *NetworkPeerAdmission {
	admission := &NetworkPeerAdmission{
		ClientId:       clientId,
		Admitted:       true,
		ConnectedCount: -1,
	}
	// dark, or no pro.yml at all: admitted, and no i/o to find that out
	if !ConcurrentClientsEnforced() {
		return admission
	}
	// an unknown or inactive client reads as not top level, and passes
	networkId, topLevel, category, _, peersEnabled := GetNetworkPeerProfile(ctx, clientId)
	if !topLevel {
		return admission
	}
	// a sidecar's client declared no egress and never qualifies as a provider, so an intent it
	// declares all the same takes a device's place like any other connection of it
	if provideIntent && category != NetworkPeerCategorySidecar {
		state := GetProviderIntentState(ctx, networkId, clientId)
		admission.Admitted = state == nil || state.Status != ProviderIntentStatusOverLimit
		return admission
	}
	// the platform's own edge clients have no plan to be held to
	if edgeNetworkExempt(networkId) {
		return admission
	}
	if networkClientsUncounted(ctx, networkId, peersEnabled) {
		// such a network registers only its provider installs and intent connections
		// (CountProviderIntentConnection), so its count holds providers alone: an ordinary
		// connection there is neither counted nor checked against it
		if category != NetworkPeerCategoryProvider {
			return admission
		}
		// nothing registers the network's clients, so a hold would be counted with no
		// registration to take it over
		holdTtl = 0
	}
	return admitNetworkPeerInNetwork(ctx, networkId, clientId, holdTtl)
}

// Whether networkId is the network of the edge blocks' platform clients, which sidecar.yml's
// urnetwork_edge names. tlsedge, mxedge's router and smtpedge each connect K clients there for
// every host and deploy slot (MintEdgeClient), so their number follows the deployment and no
// plan: held to a tier's concurrent_clients, two on Free, a block never has its K and never gets
// ready. api's internal edge route makes them, for the hosts and up to the K that edge.yml names.
//
// A file that names no network exempts none, and neither does a failed first read
// (server.SidecarConfig.FailedFirstRead), whose process doesn't know which network it is: the
// limit then applies to the edge network as to any other. That closes nobody for good. A client
// counted already passes (a reconnect, a resident replacement), a refused one holds its dials for
// at least 15 minutes (connect/provider_intent.go) and asks again, and the first good read, at
// most the reread interval after the file is whole, exempts it. A broken push after a good read
// keeps that read, and its exemption.
func edgeNetworkExempt(networkId server.Id) bool {
	edgeNetworkId, ok := server.CurrentSidecarConfig().UrnetworkEdge()
	return ok && networkId == edgeNetworkId
}

// The gate for a counted top-level client of networkId, holding nothing for a non-positive holdTtl. A
// client that the count refuses is asked for once more where it serves the network's storage (the header).
func admitNetworkPeerInNetwork(ctx context.Context, networkId server.Id, clientId server.Id, holdTtl time.Duration) *NetworkPeerAdmission {
	limit := networkConcurrentClientLimit(ctx, networkId)
	admission := runNetworkPeerAdmission(ctx, networkId, clientId, limit, holdTtl, false)
	if admission.Admitted || holdTtl <= 0 || !networkStoreServedBy(ctx, networkId, clientId) {
		return admission
	}
	return runNetworkPeerAdmission(ctx, networkId, clientId, limit, holdTtl, true)
}

// Whether clientId is registered now as the device that serves networkId's own storage: a live lease of
// its own on evs/store, marked network. A device keeps the lease over HTTPS, so it has one while its
// connection is refused. False where the registry can't be read: the device asks again
// (sidecar_device_limit.go).
func networkStoreServedBy(ctx context.Context, networkId server.Id, clientId server.Id) bool {
	listeners, err := NewSocketStore(nil, nil).ListListeners(ctx, connect.Id(networkId), []byte(sidecar.SocketStoreName))
	if err != nil {
		glog.Infof("[npeer]who serves a network's storage was not read: %s\n", err)
		return false
	}
	for _, listener := range listeners {
		if listener.Candidate.ListenerClientId == connect.Id(clientId) {
			return listener.Registration.AppMode == sidecar.SocketStoreAppModeNetwork
		}
	}
	return false
}

// The gate's script. servesStore says that the client is the device that holds the network's storage.
func runNetworkPeerAdmission(
	ctx context.Context,
	networkId server.Id,
	clientId server.Id,
	limit int,
	holdTtl time.Duration,
	servesStore bool,
) *NetworkPeerAdmission {
	servesStoreArg := 0
	if servesStore {
		servesStoreArg = 1
	}
	now := server.NowUtc()
	holdExpiryMs := int64(0)
	if 0 < holdTtl {
		holdExpiryMs = now.Add(holdTtl).UnixMilli()
	}
	settings := networkPeerAdmissionSettings
	var values []int64
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		values, err = networkPeerAdmitScript.Run(
			ctx,
			r,
			networkPeerAdmitKeys(networkId),
			string(clientId.Bytes()),
			now.UnixMilli(),
			// count only entries whose expiry is still in the future
			now.UnixMilli()+1,
			limit,
			holdExpiryMs,
			int64(networkPeerKeyTtl/time.Second),
			providerIntentExemptBuildLimit,
			settings.PruneLimit,
			servesStoreArg,
			int64(networkPeerStorePlaceTtl/time.Second),
		).Int64Slice()
		if err != nil {
			panic(err)
		}
	})
	if len(values) != 5 {
		panic(fmt.Errorf("the network peer admission answered %v", values))
	}
	countProviderIntentCountPath(values[4])
	admission := &NetworkPeerAdmission{
		ClientId:       clientId,
		Admitted:       values[0] == 1,
		Limit:          limit,
		ConnectedCount: int(values[3]),
	}
	if admission.Admitted && values[2] != 0 {
		admission.NetworkId = &networkId
		admission.Added = values[1] == 1
		admission.HoldExpiryMs = values[2]
	}
	return admission
}

// Removes the hold an admission added, for a nomination that failed after its gate, while the
// hold still holds the expiry the admission wrote. Nothing for an admission that added nothing.
func ReleaseNetworkPeerAdmission(ctx context.Context, admission *NetworkPeerAdmission) {
	if admission == nil || !admission.Added || admission.NetworkId == nil {
		return
	}
	RemoveNetworkPeerHold(ctx, *admission.NetworkId, admission.ClientId, admission.HoldExpiryMs)
}

// Removes a client's hold, as its resident closes, while the hold still holds holdExpiryMs, the
// expiry that resident's gate left, so a newer connection's hold stays, and so does a hosted
// proxy's or an isolated client's registration written over it since. A hold the client's
// registration took over is gone already. Nothing for holdExpiryMs 0, a resident that held
// nothing.
func RemoveNetworkPeerHold(ctx context.Context, networkId server.Id, clientId server.Id, holdExpiryMs int64) {
	if holdExpiryMs == 0 {
		return
	}
	server.Redis(ctx, func(r server.RedisClient) {
		err := networkPeerHoldRemoveScript.Run(
			ctx,
			r,
			[]string{networkPeerConnectedProxyKey(networkId)},
			string(clientId.Bytes()),
			holdExpiryMs,
		).Err()
		if err != nil && err != server.RedisNil {
			panic(err)
		}
	})
}

// Replaces the gate's settings, returning a restore function, for tests.
func Testing_SetNetworkPeerAdmissionSettings(settings *NetworkPeerAdmissionSettings) func() {
	prev := networkPeerAdmissionSettings
	networkPeerAdmissionSettings = settings
	return func() { networkPeerAdmissionSettings = prev }
}
