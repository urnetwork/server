package model

// The clients and proxies an agent key opens (sidecar DESIGN-MCP.md §51.5;
// AGENTS-HANDOFF.md item 3; D-AG-3): refused at a location the key does not
// allow, past its transfer caps, or once it is revoked or expired; recorded,
// so its revoke removes them and the usage drain counts their bytes to it. A
// key with no policy row, a plain API key, is neither checked nor recorded.
//
// A proxy's location is checked as it is created: every place it may leave
// from (agentKeyProxyPlaces), once a country code is resolved to its location.
// A client with no proxy (a device the egress packages or ur sign in) picks its
// providers on the device, so only its key's revoke, expiry and transfer caps
// hold it here.

import (
	"context"

	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// What an agent key's admission settles for the client it opens.
type agentKeyAdmission struct {
	// the key that holds the client, nil for none
	agentKeyId *server.Id
	// the location its proxy was checked at, which is the one it is opened at;
	// nil when the request opens no proxy or names no location
	proxyLocation *sdk.ConnectLocation
	// whether its proxy keeps that location: the key has locations
	proxyLocationFixed bool
}

// The agent key that holds the client a session asks for, and the refusal of
// one the key may not open. The key is the session's own; for the client token
// of a client an agent key opened, it is that key, which holds the proxies the
// token opens too: a proxy is a new exit, at a location of its own. The window
// clients of a client or a proxy carry its traffic, and are not checked again.
//
// A key names only clients it opened. The token of another client of the
// network is not reissued to it, and it opens no child of one: either would
// be a token the key's limits do not follow. Another's client answers as one
// that does not exist. A key without a policy is no agent key: nil.
//
// The zero admission is a session no agent key holds.
func agentKeyClientAdmission(authClient *AuthNetworkClientArgs, clientSession *session.ClientSession) (admission agentKeyAdmission, refused *AuthNetworkClientResult) {
	if clientSession == nil || clientSession.ByJwt == nil || authClient == nil {
		return agentKeyAdmission{}, nil
	}
	var agentKeyId *server.Id
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	if clientSession.ApiKeyId != nil {
		if GetAgentKeyPolicy(ctx, *clientSession.ApiKeyId) == nil {
			return agentKeyAdmission{}, nil
		}
		agentKeyId = clientSession.ApiKeyId
		for _, namedClientId := range []*server.Id{authClient.ClientId, authClient.SourceClientId} {
			if namedClientId == nil {
				continue
			}
			if openedBy := agentKeyOfClient(ctx, *namedClientId); openedBy == nil || *openedBy != *agentKeyId {
				return agentKeyAdmission{}, &AuthNetworkClientResult{
					Error: &AuthNetworkClientError{
						Message: "Client does not exist.",
					},
				}
			}
		}
	} else if clientSession.ByJwt.ClientId != nil && authClient.ClientId == nil && authClient.ProxyConfig != nil {
		agentKeyId = agentKeyOfClient(ctx, *clientSession.ByJwt.ClientId)
	}
	if agentKeyId == nil {
		return agentKeyAdmission{}, nil
	}
	policy := GetAgentKeyPolicy(ctx, *agentKeyId)
	proxyLocation := agentKeyProxyLocation(ctx, policy, authClient.ProxyConfig)
	if refused = agentKeyClientRefused(ctx, authClient, proxyLocation, *agentKeyId, networkId); refused != nil {
		return agentKeyAdmission{}, refused
	}
	return agentKeyAdmission{
		agentKeyId:         agentKeyId,
		proxyLocation:      proxyLocation,
		proxyLocationFixed: policy != nil && 0 < len(policy.Locations),
	}, nil
}

// The location a key's proxy is opened at: the one the request names, or when
// it names none the key's only location. A country code or a location whose
// place is not found is not replaced: it stays without a location, which is
// refused.
func agentKeyProxyLocation(ctx context.Context, policy *AgentKeyPolicy, proxyConfig *ProxyConfig) *sdk.ConnectLocation {
	if proxyConfig == nil {
		return nil
	}
	if location := proxyConfigLocation(ctx, proxyConfig); location != nil {
		return location
	}
	if initialDeviceState := proxyConfig.InitialDeviceState; initialDeviceState != nil {
		_, named := proxyLocationPlace(ctx, initialDeviceState.Location)
		if named || initialDeviceState.CountryCode != "" {
			return nil
		}
	}
	return agentKeyOnlyLocation(ctx, policy)
}

// The one location a key allows. nil for a key that allows any location, and
// for one that allows several: a proxy has one location, so the caller names
// it.
func agentKeyOnlyLocation(ctx context.Context, policy *AgentKeyPolicy) *sdk.ConnectLocation {
	if policy == nil || len(policy.Locations) != 1 {
		return nil
	}
	allowed := policy.Locations[0]
	locationId, err := server.ParseId(allowed)
	if err != nil {
		return GetConnectLocationForCountryCode(ctx, allowed)
	}
	location := GetLocation(ctx, locationId)
	if location == nil {
		return nil
	}
	return connectLocationOfLocation(location)
}

// The location a session's agent key opens a proxy at when the call names
// none: the key's only location. nil for every other session and key.
func AgentKeyDefaultLocation(clientSession *session.ClientSession) *sdk.ConnectLocation {
	if !agentKeySession(clientSession) {
		return nil
	}
	return agentKeyOnlyLocation(clientSession.Ctx, GetAgentKeyPolicy(clientSession.Ctx, *clientSession.ApiKeyId))
}

// Every place a proxy opened at location may leave from: the location, the
// locations a unique exit is drawn from, and the backup of a fixed IP.
func agentKeyProxyPlaces(proxyConfig *ProxyConfig, location *sdk.ConnectLocation) []*sdk.ConnectLocation {
	places := []*sdk.ConnectLocation{location}
	for _, exitLocationId := range proxyConfig.ExitLocationIds {
		places = append(places, &sdk.ConnectLocation{
			ConnectLocationId: &sdk.ConnectLocationId{LocationId: server.ToSdkId(exitLocationId)},
		})
	}
	if initialDeviceState := proxyConfig.InitialDeviceState; initialDeviceState != nil &&
		initialDeviceState.PerformanceProfile != nil && initialDeviceState.PerformanceProfile.FixedIpBackup != nil {
		places = append(places, fixedIpBackupPlace(initialDeviceState.PerformanceProfile.FixedIpBackup))
	}
	return places
}

// The place a fixed IP's backup names. An id that does not parse names none.
func fixedIpBackupPlace(backup *sdk.FixedIpBackupSpec) *sdk.ConnectLocation {
	placeId := &sdk.ConnectLocationId{}
	for _, named := range []struct {
		value string
		id    **sdk.Id
	}{
		{backup.ClientId, &placeId.ClientId},
		{backup.LocationId, &placeId.LocationId},
		{backup.LocationGroupId, &placeId.LocationGroupId},
	} {
		if named.value == "" {
			continue
		}
		id, err := sdk.ParseId(named.value)
		if err != nil {
			return nil
		}
		*named.id = id
	}
	return &sdk.ConnectLocation{ConnectLocationId: placeId}
}

// The refusal of a client the agent key may not open, or nil. A proxy is
// opened at proxyLocation.
func agentKeyClientRefused(ctx context.Context, authClient *AuthNetworkClientArgs, proxyLocation *sdk.ConnectLocation, apiKeyId server.Id, networkId server.Id) *AuthNetworkClientResult {
	refusal := AgentKeyRefusalNone
	if proxyConfig := authClient.ProxyConfig; proxyConfig == nil {
		// a client with no proxy has no location here to check
		refusal = checkAgentKeyClientCreateNoLocation(ctx, apiKeyId, networkId)
	} else {
		for _, place := range agentKeyProxyPlaces(proxyConfig, proxyLocation) {
			if refusal = CheckAgentKeyClientCreate(ctx, networkId, apiKeyId, place); refusal != AgentKeyRefusalNone {
				break
			}
		}
	}
	if refusal == AgentKeyRefusalNone {
		return nil
	}
	return &AuthNetworkClientResult{
		Error: &AuthNetworkClientError{
			AgentKeyRefused: refusal,
			Message:         AgentKeyRefusalMessage(ctx, apiKeyId, refusal),
		},
	}
}

// A client with no proxy: the key's revoke, expiry and transfer caps.
func checkAgentKeyClientCreateNoLocation(ctx context.Context, apiKeyId server.Id, networkId server.Id) AgentKeyRefusal {
	policy := GetAgentKeyPolicy(ctx, apiKeyId)
	if policy == nil {
		return AgentKeyRefusalNone
	}
	withoutLocations := *policy
	withoutLocations.Locations = nil
	now := server.NowUtc()
	if !withoutLocations.UsableAt(now) {
		return AgentKeyRefusalRevoked
	}
	if policy.ByteCapDay != nil || policy.ByteCapMonth != nil {
		if !agentKeyBytesWithin(policy, getAgentKeySpent(ctx, networkId, apiKeyId, now)) {
			return AgentKeyRefusalByteCap
		}
	}
	return AgentKeyRefusalNone
}

// Whether a session may be handed a proxy that is already open at the location,
// rather than open one, and the agent key whose proxies it is limited to: an
// agent key reuses only its own, and only where it could open one now. nil and
// true for every other session, which reuses any of its network's.
func AgentKeyProxyReuse(clientSession *session.ClientSession, location *sdk.ConnectLocation) (agentKeyId *server.Id, allowed bool) {
	if !agentKeySession(clientSession) {
		return nil, true
	}
	agentKeyId = clientSession.ApiKeyId
	refusal := CheckAgentKeyClientCreate(clientSession.Ctx, clientSession.ByJwt.NetworkId, *agentKeyId, location)
	return agentKeyId, refusal == AgentKeyRefusalNone
}

// ----- the clients of an agent key, by client -----

// The most clients agentKeyOfClient's verdicts are kept for in this process.
const agentKeyOfClientMaxCount = 64 * 1024

// Which agent key opened a client never changes once the client exists: the
// record commits with the client (mintNetworkClient). So a verdict of a client
// that exists, a nil one included, is kept without an expiry, and it is the
// client's alone: whoever names the client reads the same one.
var agentKeyOfClientVerdicts = newBoundedClientMap[*server.Id](agentKeyOfClientMaxCount)

// The agent key that opened the client, or a client it descends from, or nil:
// whatever a client's token opens is still the key's.
func agentKeyOfClient(ctx context.Context, clientId server.Id) (apiKeyId *server.Id) {
	if verdict, ok := agentKeyOfClientVerdicts.Load(clientId); ok {
		return verdict
	}
	exists := false
	server.Db(ctx, func(conn server.PgConn) {
		// reset in case the read is retried on a transient error
		apiKeyId = nil
		server.Raise(conn.QueryRow(
			ctx,
			`
				WITH RECURSIVE chain AS (
					SELECT client_id, source_client_id, 1 AS depth
					FROM network_client
					WHERE client_id = $1
					UNION ALL
					SELECT parent.client_id, parent.source_client_id, chain.depth + 1
					FROM chain
					INNER JOIN network_client parent ON parent.client_id = chain.source_client_id
					WHERE chain.depth < $2
				)
				SELECT
					EXISTS (SELECT 1 FROM chain),
					(
						SELECT account_api_key_client.api_key_id
						FROM chain
						INNER JOIN account_api_key_client ON account_api_key_client.client_id = chain.client_id
						ORDER BY chain.depth
						LIMIT 1
					)
			`,
			clientId,
			session.ClientAncestryDepthLimit,
		).Scan(&exists, &apiKeyId))
	})
	if exists {
		agentKeyOfClientVerdicts.Store(clientId, apiKeyId)
	}
	return
}

// AgentKeyOfSession is the key whose caps hold what the session buys, and whose
// usage counts it: the API key the caller signed in with, or for the token of a
// client an agent key opened, that key. nil for any other credential.
func AgentKeyOfSession(clientSession *session.ClientSession) *server.Id {
	if clientSession.ApiKeyId != nil {
		return clientSession.ApiKeyId
	}
	if clientSession.ByJwt == nil || clientSession.ByJwt.ClientId == nil {
		return nil
	}
	return agentKeyOfClient(clientSession.Ctx, *clientSession.ByJwt.ClientId)
}

// ClientOpenedByAgentKey reports whether the client token is of a client an
// agent key opened, or of one that descends from it. The key administers
// nothing (api/route_authz.go agentKeyRoutes), so neither do the tokens it
// mints (ClientCredentialRefusesAdmin). False for a network credential.
func ClientOpenedByAgentKey(ctx context.Context, byJwt *session.ByJwt) bool {
	return byJwt.ClientId != nil && agentKeyOfClient(ctx, *byJwt.ClientId) != nil
}
