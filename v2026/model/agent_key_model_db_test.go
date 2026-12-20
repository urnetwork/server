package model

// Agent keys, their OAuth client and their usage on the database (sidecar
// DESIGN-MCP.md §51.5, §51.12; AGENT-2 and AGENT-20, the parts server main
// holds). Needs the test database (server.DefaultTestEnv).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/apikey"
	"github.com/urnetwork/server/v2026/oauth"
	"github.com/urnetwork/server/v2026/session"
)

func agentKeyDbTestFloat(value float64) *float64 {
	return &value
}

// A session signed in with the key, as the api's authenticate makes one.
func agentKeyDbTestKeySession(ctx context.Context, networkId server.Id, userId server.Id, apiKeyId server.Id) *session.ClientSession {
	keySession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "agentkeys", false, false))
	keySession.ApiKeyAuthenticated = true
	keySession.ApiKeyId = &apiKeyId
	return keySession
}

func TestAgentKeysOnTheDatabase(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "agentkeys", userId)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "agentkeys", false, false))

		// a payment cap above x402's $100 can't be set (AGENT-2 step 2)
		refused, err := CreateApiKey(&CreateApiKeyArgs{Name: "too much", Agent: &AgentKeyPolicyArgs{PaymentCapUsd: agentKeyDbTestFloat(101)}}, owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, refused.Error, nil)

		// an agent key: $10 a day, two locations, a day's expiry, a $20 payment cap
		expire := server.NowUtc().Add(24 * time.Hour)
		created, err := CreateApiKey(&CreateApiKeyArgs{Name: "agent", Agent: &AgentKeyPolicyArgs{
			SpendCapDayUsd: agentKeyDbTestFloat(10),
			Locations:      []string{"de", "us"},
			ExpireTime:     &expire,
			PaymentCapUsd:  agentKeyDbTestFloat(20),
		}}, owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, created.Error, (*CreateApiKeyError)(nil))
		connect.AssertEqual(t, created.Agent.Locations, []string{"de", "us"})
		keyId := created.Id
		other, err := CreateApiKey(&CreateApiKeyArgs{Name: "other"}, owner)
		connect.AssertEqual(t, err, nil)

		found := apikey.GetNetworkByApiKey(created.ApiKey, ctx)
		connect.AssertNotEqual(t, found, nil)
		connect.AssertEqual(t, found.ApiKeyId, keyId)
		connect.AssertEqual(t, found.NetworkId, networkId)

		// the listing shows the policy
		keys, err := GetAccountApiKeys(owner)
		connect.AssertEqual(t, err, nil)
		policies := map[server.Id]*AgentKeyPolicy{}
		for _, key := range keys {
			policies[key.Id] = key.Agent
		}
		connect.AssertEqual(t, *policies[keyId].PaymentCapNanoUsd, UsdToNanoCents(20))
		connect.AssertEqual(t, policies[other.Id] == nil, true)

		// an agent key mints no keys and sets no caps
		keySession := agentKeyDbTestKeySession(ctx, networkId, userId, keyId)
		_, err = CreateApiKey(&CreateApiKeyArgs{Name: "escape"}, keySession)
		connect.AssertNotEqual(t, err, nil)
		_, err = SetApiKeyPolicy(&SetApiKeyPolicyArgs{ApiKeyId: keyId, Policy: AgentKeyPolicyArgs{}}, keySession)
		connect.AssertNotEqual(t, err, nil)

		// the payment cap and the spend cap
		connect.AssertEqual(t, CheckAgentKeyPayment(ctx, networkId, keyId, 25), AgentKeyRefusalPaymentCap)
		connect.AssertEqual(t, CheckAgentKeyPayment(ctx, networkId, keyId, 5), AgentKeyRefusalNone)

		// usage: a purchase by its settlement id, and a compute charge
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			AddX402PurchaseInTx(ctx, tx, &X402PurchaseRecord{
				TransactionId: "0xagentkeysettle",
				NetworkId:     networkId,
				ApiKeyId:      &keyId,
				SkuId:         "compute_credit_5",
				AmountNanoUsd: UsdToNanoCents(5),
				Chain:         "base",
				PurchaseTime:  now,
			})
		})
		AddApiKeyUsage(ctx, networkId, keyId, now, &ApiKeyUsageDelta{ModelCalls: 3, ChargeNanoUsd: UsdToNanoCents(4), EnclaveSeconds: 7200, Searches: 2})
		AddApiKeyUsage(ctx, networkId, other.Id, now, &ApiKeyUsageDelta{ModelCalls: 1})
		// $9 spent today: $2 more is past the $10 cap
		connect.AssertEqual(t, CheckAgentKeySpend(ctx, networkId, keyId, UsdToNanoCents(1)), AgentKeyRefusalNone)
		connect.AssertEqual(t, CheckAgentKeySpend(ctx, networkId, keyId, UsdToNanoCents(2)), AgentKeyRefusalSpendCap)

		// the Owner sees both keys' days; the key its own (AGENT-20 steps 1, 3)
		ownerUsage, err := GetApiKeyUsage(&GetApiKeyUsageArgs{}, owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(ownerUsage.Days), 2)
		keyUsage, err := GetApiKeyUsage(&GetApiKeyUsageArgs{}, keySession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(keyUsage.Days), 1)
		day := keyUsage.Days[0]
		connect.AssertEqual(t, day.ApiKeyId, keyId)
		connect.AssertEqual(t, day.ModelCalls, int64(3))
		connect.AssertEqual(t, day.EnclaveHours, 2.0)
		connect.AssertEqual(t, day.Searches, int64(2))
		connect.AssertEqual(t, day.PurchaseCount, int64(1))
		connect.AssertEqual(t, day.PurchaseUsd, 5.0)
		connect.AssertEqual(t, len(day.Purchases), 1)
		connect.AssertEqual(t, day.Purchases[0].TransactionId, "0xagentkeysettle")
		otherKeyId := other.Id
		denied, err := GetApiKeyUsage(&GetApiKeyUsageArgs{ApiKeyId: &otherKeyId}, keySession)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, denied.Error, nil)
		connect.AssertEqual(t, len(denied.Days), 0)

		// counts only: no table behind the usage has a column for a site, a
		// destination, content, a DNS query or an address (AGENT-20 step 2)
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, `
				SELECT table_name, column_name FROM information_schema.columns
				WHERE table_name = ANY($1)
			`, []string{"account_api_key_usage_day", "x402_purchase", "account_api_key_client", "account_api_key_policy", "network_agent"})
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var table, column string
					server.Raise(rows.Scan(&table, &column))
					for _, word := range []string{"ip", "addr", "host", "site", "domain", "url", "dns", "dest", "content", "query"} {
						if column == word || strings.Contains(column, word+"_") || strings.HasSuffix(column, "_"+word) {
							t.Fatalf("%s.%s reads like a %s, which usage never holds", table, column, word)
						}
					}
				}
			})
		})

		// the key's OAuth client: client_credentials for the hosted MCP
		restoreSigner, err := oauth.Testing_InstallSigner()
		connect.AssertEqual(t, err, nil)
		defer restoreSigner()
		token := func(apiKey string) (int, map[string]any) {
			form := url.Values{
				"grant_type":    {oauth.GrantTypeClientCredentials},
				"client_id":     {oauth.AgentKeyClientId(keyId)},
				"client_secret": {apiKey},
				"scope":         {"mcp:read mcp:fetch offline_access"},
			}
			r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			oauth.TokenHandler(w, r)
			body := map[string]any{}
			json.Unmarshal(w.Body.Bytes(), &body)
			return w.Code, body
		}
		status, body := token(created.ApiKey)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, body["scope"], "mcp:read mcp:fetch")
		connect.AssertEqual(t, body["refresh_token"], nil)
		claims, err := oauth.VerifyAccessToken(body["access_token"].(string), oauth.DefaultResource)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *claims.ApiKeyId, keyId)
		connect.AssertEqual(t, claims.NetworkId, networkId)
		// never past the key's expiry
		connect.AssertEqual(t, !claims.ExpiresAt.Time.After(expire.Add(time.Second)), true)
		// another key is not this client's secret
		status, _ = token(other.ApiKey)
		connect.AssertEqual(t, status, http.StatusBadRequest)
		connect.AssertEqual(t, ApiKeyUsable(ctx, keyId), true)

		// a proxy where the key's locations can't be checked is refused, and
		// nothing is created (AGENT-2 step 1)
		refusedProxy, err := AuthNetworkClient(&AuthNetworkClientArgs{
			Description: "agent proxy",
			DeviceSpec:  "agent",
			ProxyConfig: &ProxyConfig{},
		}, keySession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refusedProxy.Error.AgentKeyRefused, AgentKeyRefusalLocation)
		connect.AssertEqual(t, strings.Contains(refusedProxy.Error.Message, "de, us"), true)
		// a client the key opens is the key's, and its revoke removes it
		client, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "agent client", DeviceSpec: "agent"}, keySession)
		connect.AssertEqual(t, err, nil)
		if client.Error != nil {
			t.Fatalf("the key's client was refused: %s", client.Error.Message)
		}
		connect.AssertNotEqual(t, client.ClientId, nil)

		// one-switch revoke (AGENT-2 step 3): no sign-in, no token, its
		// clients removed, a second revoke keeps the first time
		revoked, err := RevokeApiKey(&RevokeApiKeyArgs{ApiKeyId: keyId}, owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, revoked.RevokeTime, nil)
		connect.AssertEqual(t, revoked.RemovedClientCount, 1)
		server.Db(ctx, func(conn server.PgConn) {
			var active bool
			server.Raise(conn.QueryRow(ctx, `SELECT active FROM network_client WHERE client_id = $1`, *client.ClientId).Scan(&active))
			connect.AssertEqual(t, active, false)
		})
		connect.AssertEqual(t, apikey.GetNetworkByApiKey(created.ApiKey, ctx) == nil, true)
		connect.AssertEqual(t, ApiKeyUsable(ctx, keyId), false)
		status, _ = token(created.ApiKey)
		connect.AssertEqual(t, status, http.StatusBadRequest)
		again, err := RevokeApiKey(&RevokeApiKeyArgs{ApiKeyId: keyId}, owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.RevokeTime.Equal(*revoked.RevokeTime), true)
		connect.AssertEqual(t, CheckAgentKeySpend(ctx, networkId, keyId, 1), AgentKeyRefusalRevoked)
		// the revoked key's usage keeps its name
		ownerUsage, err = GetApiKeyUsage(&GetApiKeyUsageArgs{ApiKeyId: &keyId}, owner)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(ownerUsage.Days), 1)

		// past its expiry a key signs in nowhere
		server.Tx(ctx, func(tx server.PgTx) {
			setAgentKeyPolicyInTx(ctx, tx, &AgentKeyPolicy{ApiKeyId: other.Id, NetworkId: networkId, UpdateTime: now})
			server.RaisePgResult(tx.Exec(ctx, `UPDATE account_api_key_policy SET expire_time = $2 WHERE api_key_id = $1`, other.Id, now.Add(-time.Minute)))
		})
		connect.AssertEqual(t, apikey.GetNetworkByApiKey(other.ApiKey, ctx) == nil, true)

		// day rows are kept 400 days
		AddApiKeyUsage(ctx, networkId, other.Id, now.Add(-ApiKeyUsageRetention-24*time.Hour), &ApiKeyUsageDelta{ModelCalls: 1})
		connect.AssertEqual(t, ReapApiKeyUsage(ctx, now, 1000), int64(1))
		connect.AssertEqual(t, ReapApiKeyUsage(ctx, now, 1000), int64(0))

		// an agent's sign-up: agent_only until a person attaches
		AddNetworkAgent(ctx, networkId, true, now)
		connect.AssertEqual(t, IsAgentOnlyNetwork(ctx, networkId), true)
		connect.AssertEqual(t, CountPaidAgentSignupsDay(ctx, now), 1)
		connect.AssertEqual(t, MarkNetworkAgentPersonAttached(ctx, networkId, now), true)
		connect.AssertEqual(t, IsAgentOnlyNetwork(ctx, networkId), false)
		connect.AssertEqual(t, MarkNetworkAgentPersonAttached(ctx, networkId, now), false)
	})
}
