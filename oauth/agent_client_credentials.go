package oauth

// OAuth client_credentials for an agent key (sidecar DESIGN-MCP.md §51.5;
// AGENTS-HANDOFF.md item 3; D-AG-3; CO-148).
//
// An agent with no person signs in to the hosted MCP with the same key that
// signs it in to `ur` and the egress: the key's own confidential client, bound
// to it and registered nowhere. Its client id is "urn_agent_" and the key's
// id; its secret is the `urn_` key itself, presented as client_secret_basic or
// client_secret_post (rfc 6749 §2.3.1, §4.4). The key resolves through
// apikey.GetNetworkByApiKey, which refuses a revoked or expired key, and its
// id must be the one the client id names, so a key is one client only.
//
// The token is an access token for the resource named (rfc 8707; by default
// the hosted MCP), scoped to what was asked of SupportedScopes, carrying the
// key's id (AccessTokenClaims.ApiKeyId) and never living past the key's
// expiry. No refresh token: the agent asks again with its key (OAuth 2.1
// §4.2). A resource server checks the key on its token within a minute
// (model.ApiKeyUsable), so a revoke ends the token's sessions there too.
//
// No address is kept: the request's address reaches nothing here.

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/apikey"
)

const GrantTypeClientCredentials = "client_credentials"

// The client id prefix of an agent key's confidential client.
const AgentKeyClientIdPrefix = "urn_agent_"

// The client id of the key's confidential client.
func AgentKeyClientId(apiKeyId server.Id) string {
	return AgentKeyClientIdPrefix + apiKeyId.String()
}

// The key id an agent key client id names, its id with or without dashes. ok
// is false for any other client id.
func AgentKeyIdOfClientId(clientId string) (server.Id, bool) {
	idText, found := strings.CutPrefix(clientId, AgentKeyClientIdPrefix)
	if !found {
		return server.Id{}, false
	}
	apiKeyId, err := server.ParseId(idText)
	if err != nil {
		return server.Id{}, false
	}
	return apiKeyId, true
}

// The key's expiry, for the token's; a seam the tests replace. nil is none.
var agentKeyExpireTime = func(r *http.Request, apiKeyId server.Id) *time.Time {
	var expireTime *time.Time
	server.Db(r.Context(), func(conn server.PgConn) {
		result, err := conn.Query(
			r.Context(),
			`SELECT expire_time FROM account_api_key_policy WHERE api_key_id = $1`,
			apiKeyId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&expireTime))
			}
		})
	})
	if expireTime != nil {
		utc := expireTime.UTC()
		expireTime = &utc
	}
	return expireTime
}

// Whether two client ids are one, whatever the spelling of an agent key's id.
func sameAgentKeyClientId(a string, b string) bool {
	aKeyId, aOk := AgentKeyIdOfClientId(a)
	bKeyId, bOk := AgentKeyIdOfClientId(b)
	if aOk && bOk {
		return aKeyId == bKeyId
	}
	return a == b
}

// The credentials of an agent key's client: basic or the body, one only.
func agentKeyClientCredentials(r *http.Request) (clientId string, secret string, usedBasic bool, ok bool) {
	basicId, basicSecret, hasBasic := r.BasicAuth()
	formId := r.PostFormValue("client_id")
	formSecret := r.PostFormValue("client_secret")
	if hasBasic {
		if formSecret != "" {
			return "", "", true, false
		}
		var err error
		if clientId, err = url.QueryUnescape(basicId); err != nil {
			return "", "", true, false
		}
		if secret, err = url.QueryUnescape(basicSecret); err != nil {
			return "", "", true, false
		}
		if formId != "" && !sameAgentKeyClientId(formId, clientId) {
			return "", "", true, false
		}
		return clientId, secret, true, true
	}
	return formId, formSecret, false, formId != "" && formSecret != ""
}

// POST /oauth/token with grant_type=client_credentials.
func AgentClientCredentialsHandler(w http.ResponseWriter, r *http.Request) {
	clientId, secret, usedBasic, ok := agentKeyClientCredentials(r)
	refuseClient := func(description string) {
		if usedBasic {
			w.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
			writeOauthError(w, http.StatusUnauthorized, "invalid_client", description)
			return
		}
		writeOauthError(w, http.StatusBadRequest, "invalid_client", description)
	}
	if !ok {
		refuseClient("An agent key's client authenticates with its client id and its key, by one method.")
		return
	}
	apiKeyId, ok := AgentKeyIdOfClientId(clientId)
	if !ok {
		// a registered client has no client_credentials grant
		writeOauthError(w, http.StatusBadRequest, "unauthorized_client", "client_credentials is for an agent key's client (urn_agent_<key id>).")
		return
	}
	network := apikey.GetNetworkByApiKey(secret, r.Context())
	if network == nil || network.ApiKeyId != apiKeyId {
		// unknown, revoked, expired, or another key's
		refuseClient("The agent key does not authenticate this client.")
		return
	}

	resource := r.PostFormValue("resource")
	if resource == "" {
		resource = DefaultResource
	}
	canonical, err := CanonicalResource(resource)
	if err != nil {
		writeOauthError(w, http.StatusBadRequest, "invalid_target", "The resource is not one this server issues tokens for.")
		return
	}

	scopes := FilterSupportedScopes(ParseScope(r.PostFormValue("scope")))
	if len(scopes) == 0 {
		scopes = []string{ScopeMcpRead}
	}
	// no id token and no refresh token for a client_credentials grant
	scopes = slicesWithout(scopes, ScopeOpenid, ScopeOfflineAccess)
	if len(scopes) == 0 {
		writeOauthError(w, http.StatusBadRequest, "invalid_scope", "Ask for mcp:read and, to provision proxies, mcp:fetch.")
		return
	}

	keyId := network.ApiKeyId
	accessToken, expiry, err := MintAccessToken(&MintAccessTokenArgs{
		UserId:       network.UserId,
		NetworkId:    network.NetworkId,
		ClientId:     AgentKeyClientId(keyId),
		Audience:     canonical,
		Scopes:       scopes,
		ApiKeyId:     &keyId,
		NotAfterTime: agentKeyExpireTime(r, keyId),
	})
	if err != nil {
		glog.Errorf("[oauth]agent key token for %s: %s\n", keyId, err)
		writeOauthError(w, http.StatusInternalServerError, "server_error", "The token could not be issued.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJson(w, http.StatusOK, &TokenResponse{
		AccessToken: accessToken,
		TokenType:   "Bearer",
		ExpiresIn:   max(0, int(time.Until(expiry).Seconds())),
		Scope:       FormatScope(scopes),
	})
}

func slicesWithout(values []string, remove ...string) []string {
	kept := []string{}
	for _, value := range values {
		drop := false
		for _, r := range remove {
			if value == r {
				drop = true
				break
			}
		}
		if !drop {
			kept = append(kept, value)
		}
	}
	return kept
}
