// The kept slots of failed providers.
//
// A provider that failed qualification stays connected only while it holds one
// of its network's normal slots (provider_intent_model.go), and each of its
// connections decides that slot again. Without a kept slot, a restart gave the
// slot up: the network's other failed providers dial every 15 to 20 minutes and
// take what is free, so a host that updated came back to no slots.
//
// Where the control allows it, a failed provider that held a normal slot keeps
// it for providerIntentSlotKeepTimeout after its intent connection ends. The
// network's kept slots are a zset beside its registries. The slot decision of
// another failed provider counts them with the connected clients
// (count_kept_slots), so it gives no slot of an absent provider away, and the
// provider that returns is judged without its own.
//
// Keeping never adds a connected failed provider: a decision compares the limit
// with the connected clients plus the kept slots, never with fewer clients than
// without them, and a provider that returns decides its slot as before. Between
// a disconnect and the return the slot is empty. The returned provider's slot
// counts until its connection is registered.
//
// Only failed providers wait for a kept slot. Ordinary clients are judged on the
// connected clients alone (GetNetworkConnectedClientCounts), so a device of the
// account takes a free slot at once, and a provider then finds one fewer when
// it returns.
//
// A kept slot is written by the connection's end. A connection that ends
// without one (its process died) keeps none, and its slot is free once its
// registration ages out.
//
// The control is two fields of the runtime control hash, in the shape of the
// failed providers' exemption (provider_failed_exempt_control.go):
// `providerSlotKeep`, the connect groups, and `providerSlotKeepShare`, the share
// of address groups. While either is missing or does not parse no slot is kept,
// and a slot kept before that is free after its timeout.
package model

import (
	"context"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

// How long a failed provider's normal slot is kept after its intent connection
// ends: a host that updates its providers redials all of them well within it.
const providerIntentSlotKeepTimeout = 30 * time.Minute

// The most kept slots count_kept_slots looks up in the registries per command,
// under the redis scripts' limit on arguments.
const providerIntentKeptSlotBatchCount = 1000

// the `event` label values of urnetwork_provider_intent_slot_keeps_total
const (
	// a connection ended and its client's slot was kept
	providerIntentSlotKeepEventKept = "kept"
	// a client connected while its slot was kept, and has it again
	providerIntentSlotKeepEventReturned = "returned"
	// a client connected while its slot was kept, and got none: ordinary
	// clients of its network had taken it
	providerIntentSlotKeepEventLost = "lost"
)

var providerIntentSlotKeepsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_provider_intent_slot_keeps_total",
	Help: "Normal client slots kept for failed providers whose connection ended, and what the provider found when it returned in time: its slot, or none",
}, []string{"event"})

// Every label value is exported from the start, so a rate is defined before
// the first event.
func init() {
	for _, event := range []string{
		providerIntentSlotKeepEventKept,
		providerIntentSlotKeepEventReturned,
		providerIntentSlotKeepEventLost,
	} {
		providerIntentSlotKeepsCounter.WithLabelValues(event)
	}
	prometheus.MustRegister(providerIntentSlotKeepsCounter)
}

// The fields of the control hash. No other reader uses them.
const (
	ConnectMoveControlFieldProviderSlotKeep      = "providerSlotKeep"
	ConnectMoveControlFieldProviderSlotKeepShare = "providerSlotKeepShare"
)

var providerSlotKeepControlFields = providerIntentControlFields{
	connectGroups: ConnectMoveControlFieldProviderSlotKeep,
	share:         ConnectMoveControlFieldProviderSlotKeepShare,
}

// Reads where failed providers' slots are kept.
func GetProviderSlotKeepControl(ctx context.Context) (ProviderIntentControl, error) {
	return getProviderIntentControl(ctx, providerSlotKeepControlFields)
}

// Sets where failed providers' slots are kept and reads it back
// (setProviderIntentControl).
func SetProviderSlotKeepControl(ctx context.Context, connectGroups string, sharePercent int) (ProviderIntentControl, error) {
	return setProviderIntentControl(ctx, providerSlotKeepControlFields, connectGroups, sharePercent)
}

// Turns keeping off and reads it back (removeProviderIntentControl). A slot
// kept before is free after its timeout.
func RemoveProviderSlotKeepControl(ctx context.Context) (ProviderIntentControl, error) {
	return removeProviderIntentControl(ctx, providerSlotKeepControlFields)
}

// zset: client id bytes of the failed clients whose normal slot is kept, scored
// by the end of the keep in unix milli
func providerIntentKeptSlotKey(networkId server.Id) string {
	return fmt.Sprintf("{np_%s}pi_kept", networkId)
}

// The network's kept slots at `live_min` that its connected clients do not
// count, without `skip_member`. A client that is live in a registry is already
// counted there: its registration outlives its connection until it is removed
// or ages out, and another connection of it can be open.
var providerIntentKeptSlotCountLua = fmt.Sprintf(`
local function count_kept_slots(kept_key, connected_key, provider_key, live_min, skip_member)
	local live_min_ms = tonumber(live_min)
	local members = redis.call('ZRANGEBYSCORE', kept_key, live_min, '+inf')
	local count = 0
	local batch = {}
	local function count_batch()
		local connected = redis.call('ZMSCORE', connected_key, unpack(batch))
		local installed = redis.call('ZMSCORE', provider_key, unpack(batch))
		for i = 1, #batch do
			local registered = connected[i] and live_min_ms <= tonumber(connected[i])
				or installed[i] and live_min_ms <= tonumber(installed[i])
			if not registered then
				count = count + 1
			end
		end
		batch = {}
	end
	for _, member in ipairs(members) do
		if member ~= skip_member then
			batch[#batch + 1] = member
			if %d <= #batch then
				count_batch()
			end
		end
	end
	if 0 < #batch then
		count_batch()
	end
	return count
end
`, providerIntentKeptSlotBatchCount)

// Keeps the slot of a client whose intent connection ended, when its live
// record says it holds a normal slot and its slot was not released
// (networkPeerReleasedKey: the client was removed). A client over the limit,
// exempt, or judged again since holds none. Kept slots past their end are
// dropped, a bounded batch per call. Returns 1 when kept.
var providerIntentKeepSlotScript = redis.NewScript(fmt.Sprintf(`
local pi_key = KEYS[1]
local expire_key = KEYS[2]
local kept_key = KEYS[3]
local released_key = KEYS[4]

local member = ARGV[1]
local now = ARGV[2]
local kept_until = ARGV[3]
local key_ttl_seconds = ARGV[4]
local prune_limit = tonumber(ARGV[5])

local expired = redis.call('ZRANGEBYSCORE', kept_key, '-inf', now, 'LIMIT', 0, prune_limit)
if 0 < #expired then
	redis.call('ZREM', kept_key, unpack(expired))
end

local expire = redis.call('ZSCORE', expire_key, member)
if expire == false or tonumber(expire) <= tonumber(now) then
	return 0
end
local record = redis.call('HGET', pi_key, member)
if record == false or string.match(record, '^(%%S+)') ~= '%s' then
	return 0
end
if redis.call('EXISTS', released_key) == 1 then
	return 0
end
redis.call('ZADD', kept_key, kept_until, member)
redis.call('EXPIRE', kept_key, key_ttl_seconds)
return 1
`, ProviderIntentStatusNormal))

// KeepProviderIntentSlot keeps the normal slot of a failed client whose intent
// connection from `addressGroup` on `connectGroup` ended, where the control
// allows it and while the limit is enforced. Reports whether it was kept. A
// control that can't be read keeps none.
func KeepProviderIntentSlot(ctx context.Context, networkId server.Id, clientId server.Id, addressGroup string, connectGroup string) (kept bool) {
	return keepProviderIntentSlotAt(ctx, networkId, clientId, addressGroup, connectGroup, server.NowUtc())
}

// Keeps at an explicit time, for deterministic tests.
func keepProviderIntentSlotAt(ctx context.Context, networkId server.Id, clientId server.Id, addressGroup string, connectGroup string, now time.Time) (kept bool) {
	if !Pro().EnforceConcurrentClients {
		return false
	}
	control, err := GetProviderSlotKeepControl(ctx)
	if err != nil || !control.Allows(connectGroup, addressGroup) {
		return false
	}
	server.Redis(ctx, func(r server.RedisClient) {
		keptInt, err := providerIntentKeepSlotScript.Run(
			ctx,
			r,
			[]string{
				providerIntentKey(networkId),
				providerIntentExpireKey(networkId),
				providerIntentKeptSlotKey(networkId),
				networkPeerReleasedKey(networkId, clientId),
			},
			string(clientId.Bytes()),
			now.UnixMilli(),
			now.Add(providerIntentSlotKeepTimeout).UnixMilli(),
			int64(networkPeerKeyTtl/time.Second),
			providerIntentPruneLimit,
		).Int()
		if err != nil {
			panic(err)
		}
		kept = keptInt == 1
	})
	if kept {
		providerIntentSlotKeepsCounter.WithLabelValues(providerIntentSlotKeepEventKept).Inc()
	}
	return
}

// Drops the kept slot of a client that was removed from its network.
func releaseProviderIntentKeptSlot(ctx context.Context, networkId server.Id, clientId server.Id) {
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.ZRem(ctx, providerIntentKeptSlotKey(networkId), string(clientId.Bytes())).Err())
	})
}

// Testing_ProviderIntentSlotKept reports whether a client's slot is kept now.
func Testing_ProviderIntentSlotKept(ctx context.Context, networkId server.Id, clientId server.Id) (kept bool) {
	return providerIntentSlotKeptAt(ctx, networkId, clientId, server.NowUtc())
}

// Whether a client's slot is kept at `now`.
func providerIntentSlotKeptAt(ctx context.Context, networkId server.Id, clientId server.Id, now time.Time) (kept bool) {
	server.Redis(ctx, func(r server.RedisClient) {
		keptUntilMs, err := r.ZScore(ctx, providerIntentKeptSlotKey(networkId), string(clientId.Bytes())).Result()
		if err == server.RedisNil {
			return
		}
		server.Raise(err)
		kept = now.UnixMilli() < int64(keptUntilMs)
	})
	return
}
