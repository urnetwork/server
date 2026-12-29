package model

// Marks the open proxies of agent keys with locations to keep the location
// they were created with (ProxyDeviceConfig.LocationFixed), which a proxy
// opened since then is stored with. `bringyourctl network
// keep-proxy-locations` runs it (bringyourctl/network_keep_proxy_locations.go).
//
// Only a proxy at a place its key allows now is marked: the location its
// config names, or for a unique exit every place the exit is drawn from, and
// the backup of a fixed IP. Any other is listed and left as it is.
//
// A device reads its config when its host creates it, from the Redis mirror
// when there is one, so the mark holds from the device's next creation on and
// must be in both. A writer that read the config before the mark can still
// write its mirror after it, for proxyDeviceConfigMirrorWriteWindow: the read
// finds such a mirror, and marks the proxy again.

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

var errProxyDeviceConfigMirrorNotWritten = errors.New("the config's mirror was not written")

type AgentKeyProxyLocationState string

const (
	// at a place its key allows, and not marked yet, or marked in its row and
	// not in its mirror
	AgentKeyProxyLocationMark AgentKeyProxyLocationState = "mark"
	// marked
	AgentKeyProxyLocationKept AgentKeyProxyLocationState = "kept"
	// at a place its key does not allow, or its config does not say where
	AgentKeyProxyLocationOutside AgentKeyProxyLocationState = "outside"
)

type AgentKeyProxyLocation struct {
	ProxyId    server.Id
	ClientId   server.Id
	AgentKeyId server.Id
	State      AgentKeyProxyLocationState
	// the config the state was decided from, as stored
	ConfigJson string
}

// The open proxies of every usable agent key with locations, by proxy id: of
// the clients the key opened, and of those that descend from them. Reads only.
func GetAgentKeyProxyLocations(ctx context.Context) []*AgentKeyProxyLocation {
	policies := map[server.Id]*AgentKeyPolicy{}
	proxies := []*AgentKeyProxyLocation{}
	now := server.NowUtc()
	server.Db(ctx, func(conn server.PgConn) {
		// reset in case the read is retried on a transient error
		clear(policies)
		proxies = proxies[:0]
		result, err := conn.Query(
			ctx,
			`SELECT `+agentKeyPolicyColumns+` FROM account_api_key_policy WHERE 0 < cardinality(locations)`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				if policy := scanAgentKeyPolicy(result); policy.UsableAt(now) {
					policies[policy.ApiKeyId] = policy
				}
			}
		})
		agentKeyIds := make([]server.Id, 0, len(policies))
		for agentKeyId := range policies {
			agentKeyIds = append(agentKeyIds, agentKeyId)
		}
		// a client under two keys' clients is its nearest one's, as
		// agentKeyOfClient has it
		result, err = conn.Query(
			ctx,
			`
				WITH RECURSIVE opened AS (
					SELECT client_id, api_key_id, 1 AS depth
					FROM account_api_key_client
					WHERE api_key_id = ANY($1)
					UNION ALL
					SELECT child.client_id, opened.api_key_id, opened.depth + 1
					FROM opened
					CROSS JOIN LATERAL (
						-- the active child index, a parent at a time
						SELECT client_id
						FROM network_client
						WHERE source_client_id = opened.client_id AND active
						OFFSET 0
					) AS child
					WHERE opened.depth < $2
				)
				SELECT DISTINCT ON (proxy_device_config.proxy_id)
					proxy_device_config.proxy_id,
					proxy_device_config.client_id,
					opened.api_key_id,
					proxy_device_config.config_json
				FROM opened
				INNER JOIN network_client ON
					network_client.client_id = opened.client_id AND
					network_client.active
				INNER JOIN proxy_device_config ON
					proxy_device_config.client_id = opened.client_id
				ORDER BY proxy_device_config.proxy_id, opened.depth
			`,
			agentKeyIds,
			session.ClientAncestryDepthLimit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				proxy := &AgentKeyProxyLocation{}
				server.Raise(result.Scan(&proxy.ProxyId, &proxy.ClientId, &proxy.AgentKeyId, &proxy.ConfigJson))
				proxies = append(proxies, proxy)
			}
		})
	})
	for _, proxy := range proxies {
		proxy.State = agentKeyProxyLocationState(ctx, policies[proxy.AgentKeyId], proxy)
	}
	return proxies
}

func agentKeyProxyLocationState(ctx context.Context, policy *AgentKeyPolicy, proxy *AgentKeyProxyLocation) AgentKeyProxyLocationState {
	proxyDeviceConfig := &ProxyDeviceConfig{}
	if err := json.Unmarshal([]byte(proxy.ConfigJson), proxyDeviceConfig); err != nil {
		return AgentKeyProxyLocationOutside
	}
	proxyDeviceConfig.normalizeStoredLocation(ctx)
	if proxyDeviceConfig.LocationFixed {
		if proxyDeviceConfigMirrorUnmarked(ctx, proxy.ProxyId) {
			return AgentKeyProxyLocationMark
		}
		return AgentKeyProxyLocationKept
	}
	for _, place := range storedProxyPlaces(ctx, proxyDeviceConfig) {
		if !agentKeyLocationAllowed(ctx, policy, place) {
			return AgentKeyProxyLocationOutside
		}
	}
	return AgentKeyProxyLocationMark
}

// Whether the proxy has a mirror that does not mark it. A proxy without a
// mirror is read from its row.
func proxyDeviceConfigMirrorUnmarked(ctx context.Context, proxyId server.Id) (unmarked bool) {
	server.Redis(ctx, func(r server.RedisClient) {
		configJson, err := r.Get(ctx, proxyDeviceConfigKey(proxyId)).Result()
		if errors.Is(err, redis.Nil) {
			return
		}
		server.Raise(err)
		proxyDeviceConfig := &ProxyDeviceConfig{}
		unmarked = json.Unmarshal([]byte(configJson), proxyDeviceConfig) != nil || !proxyDeviceConfig.LocationFixed
	})
	return
}

// Every place an open proxy may leave from, as agentKeyProxyPlaces has them at
// its creation. The location a unique exit's config names is the exit it has
// now, so its places are the ones the exit is drawn from. A nil place is one
// the config does not say.
func storedProxyPlaces(ctx context.Context, proxyDeviceConfig *ProxyDeviceConfig) []*sdk.ConnectLocation {
	proxyDeviceState := proxyDeviceConfig.InitialDeviceState
	if proxyDeviceState == nil {
		return []*sdk.ConnectLocation{nil}
	}
	places := agentKeyProxyPlaces(
		&ProxyConfig{InitialDeviceState: &ExtendedProxyDeviceState{ProxyDeviceState: *proxyDeviceState}},
		proxyDeviceState.Location,
	)
	if !proxyDeviceConfig.UniqueExit {
		return places
	}
	clientId := proxyDeviceConfig.ClientId
	uniqueExitConfig := loadProxyUniqueExitConfigs(ctx, []server.Id{clientId})[clientId]
	if uniqueExitConfig == nil || len(uniqueExitConfig.Specs) == 0 {
		return []*sdk.ConnectLocation{nil}
	}
	places = places[1:]
	for _, spec := range uniqueExitConfig.Specs {
		places = append(places, providerSpecPlace(spec))
	}
	return places
}

func providerSpecPlace(spec *ProviderSpec) *sdk.ConnectLocation {
	placeId := &sdk.ConnectLocationId{BestAvailable: spec.BestAvailable}
	if spec.LocationId != nil {
		placeId.LocationId = server.ToSdkId(*spec.LocationId)
	}
	if spec.LocationGroupId != nil {
		placeId.LocationGroupId = server.ToSdkId(*spec.LocationGroupId)
	}
	if spec.ClientId != nil {
		placeId.ClientId = server.ToSdkId(*spec.ClientId)
	}
	return &sdk.ConnectLocation{ConnectLocationId: placeId}
}

// Marks a proxy GetAgentKeyProxyLocations found to mark. False, with nothing
// written, when its config changed since, as a unique exit's move changes it:
// the next read decides again. The mirror is written before the commit, so a
// proxy whose mirror was not written is not marked and is found again. A move
// of the exit that starts later waits for this row, so its mirror follows this
// one; the mirror of one that committed before may follow it too, and the next
// read finds it.
func MarkAgentKeyProxyLocation(ctx context.Context, proxy *AgentKeyProxyLocation) (marked bool) {
	proxyDeviceConfig := &ProxyDeviceConfig{}
	server.Raise(json.Unmarshal([]byte(proxy.ConfigJson), proxyDeviceConfig))
	proxyDeviceConfig.LocationFixed = true
	configJson, err := json.Marshal(proxyDeviceConfig)
	server.Raise(err)
	server.Tx(ctx, func(tx server.PgTx) {
		readTime := server.NowUtc()
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE proxy_device_config SET config_json = $3 WHERE proxy_id = $1 AND config_json = $2`,
			proxy.ProxyId,
			proxy.ConfigJson,
			string(configJson),
		))
		marked = tag.RowsAffected() == 1
		if marked && !setProxyDeviceConfigMirror(ctx, proxy.ProxyId, configJson, readTime) {
			server.Raise(errProxyDeviceConfigMirrorNotWritten)
		}
	})
	return
}
