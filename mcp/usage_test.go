package mcp

// AGENT-20 on the hosted MCP (sidecar DESIGN-MCP.md §51.12): each agent key's
// usage returns its own key's days, the network signed in sees every key's,
// and nothing returned holds a site, a destination, content, a DNS query or
// an address; a store client's definition names no payment, and its answer
// counts the purchases and says nothing else of them.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
)

// An MCP server that serves the usage row as the catalog will.
func usageTestServer(listingSafe bool) *mcpsdk.Server {
	mcpServer := newMcpServerFor(DefaultMcpServerSettings(), listingSafe)
	mcpServer.AddTool(usageToolDefinition(listingSafe), UsageToolHandler)
	return mcpServer
}

func usageTestCall(t testing.TB, ctx context.Context, serverUrl string, accessToken string, args map[string]any) (*mcpsdk.CallToolResult, *UsageResult) {
	t.Helper()
	session := connectTestClientWithToken(t, ctx, serverUrl, accessToken)
	defer session.Close()
	result, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "usage", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		return result, nil
	}
	encoded, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	out := &UsageResult{}
	if err := json.Unmarshal(encoded, out); err != nil {
		t.Fatal(err)
	}
	return result, out
}

// The field names a counts-only answer may hold.
var usageTestAllowedFields = map[string]bool{
	"from": true, "to": true, "days": true, "key": true, "day": true, "byte_count": true, "enclave_hours": true,
	"model_calls": true, "charge_usd": true, "searches": true, "purchase_count": true, "purchase_usd": true,
	"purchases": true, "transaction_id": true, "sku_id": true, "amount_usd": true,
}

func usageTestFieldNames(value any, names map[string]bool) {
	switch v := value.(type) {
	case map[string]any:
		for name, field := range v {
			names[name] = true
			usageTestFieldNames(field, names)
		}
	case []any:
		for _, field := range v {
			usageTestFieldNames(field, names)
		}
	}
}

func TestUsageToolCountsOnlyPerKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		restoreSigner, err := oauth.Testing_InstallSigner()
		if err != nil {
			t.Fatal(err)
		}
		defer restoreSigner()

		httpServer := httptest.NewServer(newMcpHandlerFuncFor(usageTestServer(false), usageTestServer(true), DefaultMcpServerSettings()))
		defer httpServer.Close()
		previousResource := McpResource
		McpResource = httpServer.URL
		defer func() { McpResource = previousResource }()

		networkId := server.NewId()
		userId := server.NewId()
		networkName := fmt.Sprintf("usage-mcp-%s", strings.ToLower(networkId.String()[:8]))
		model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
		keyA, _, err := model.CreateAgentKeyForNetwork(ctx, networkId, "agent-a", nil)
		connect.AssertEqual(t, err, nil)
		keyB, _, err := model.CreateAgentKeyForNetwork(ctx, networkId, "agent-b", nil)
		connect.AssertEqual(t, err, nil)

		now := server.NowUtc()
		model.AddApiKeyUsage(ctx, networkId, keyA, now, &model.ApiKeyUsageDelta{
			ByteCount: 3 * model.Mib, EnclaveSeconds: 7200, ModelCalls: 4, ChargeNanoUsd: model.UsdToNanoCents(0.5), Searches: 2,
		})
		model.AddApiKeyUsage(ctx, networkId, keyB, now, &model.ApiKeyUsageDelta{ByteCount: 5 * model.Mib, ModelCalls: 1})

		// a purchase counts to its key's day
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, model.AddX402PurchaseInTx(ctx, tx, &model.X402PurchaseRecord{
				TransactionId: "0xsyntheticsettlement", NetworkId: networkId, ApiKeyId: &keyA, SkuId: "data_synthetic",
				AmountNanoUsd: model.UsdToNanoCents(7.25), Chain: "base", PurchaseTime: now,
			}), true)
		})

		mintFor := func(clientId string, apiKeyId *server.Id) string {
			accessToken, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
				UserId:    userId,
				NetworkId: networkId,
				ClientId:  clientId,
				Audience:  McpResource,
				Scopes:    []string{oauth.ScopeMcpRead},
				ApiKeyId:  apiKeyId,
			})
			if err != nil {
				t.Fatal(err)
			}
			return accessToken
		}
		mint := func(apiKeyId *server.Id) string {
			return mintFor("urn_agent_test", apiKeyId)
		}

		// an agent sees its own key's day alone
		_, out := usageTestCall(t, ctx, httpServer.URL, mint(&keyA), nil)
		if out == nil || len(out.Days) != 1 {
			t.Fatalf("key a's usage: %+v", out)
		}
		day := out.Days[0]
		connect.AssertEqual(t, day.Key, keyA.String())
		connect.AssertEqual(t, day.ByteCount, int64(3*model.Mib))
		connect.AssertEqual(t, day.EnclaveHours, float64(2))
		connect.AssertEqual(t, day.ModelCalls, int64(4))
		connect.AssertEqual(t, day.Searches, int64(2))
		connect.AssertEqual(t, day.PurchaseCount, int64(1))
		if day.PurchaseUsd == nil || *day.PurchaseUsd != 7.25 || len(day.Purchases) != 1 ||
			*day.Purchases[0] != (UsagePurchase{TransactionId: "0xsyntheticsettlement", SkuId: "data_synthetic", AmountUsd: 7.25}) {
			t.Fatalf("key a's purchase: %+v", day)
		}
		// and never another key's
		refused, _ := usageTestCall(t, ctx, httpServer.URL, mint(&keyA), map[string]any{"key": keyB.String()})
		connect.AssertEqual(t, refused.IsError, true)

		// the network signed in sees both keys'
		result, out := usageTestCall(t, ctx, httpServer.URL, mint(nil), nil)
		if out == nil || len(out.Days) != 2 {
			t.Fatalf("the network's usage: %+v", out)
		}
		// counts only: no field but the counts', in the structure and its text
		names := map[string]bool{}
		var structured any
		encoded, _ := json.Marshal(result.StructuredContent)
		json.Unmarshal(encoded, &structured)
		usageTestFieldNames(structured, names)
		for name := range names {
			if !usageTestAllowedFields[name] {
				t.Errorf("usage answers a field %q", name)
			}
		}

		// a store's client sees the same counts, and of the purchase that there was one (R-AG-22), in the structure and
		// in its text
		restoreStore := oauth.Testing_SetListingSafeClients(listingSafeTestStoreClient)
		defer restoreStore()
		stored, storeOut := usageTestCall(t, ctx, httpServer.URL, mintFor(listingSafeTestStoreClient, &keyA), nil)
		if storeOut == nil || len(storeOut.Days) != 1 {
			t.Fatalf("a store client's usage: %+v", storeOut)
		}
		storeDay := storeOut.Days[0]
		connect.AssertEqual(t, storeDay.ByteCount, day.ByteCount)
		connect.AssertEqual(t, storeDay.ModelCalls, day.ModelCalls)
		connect.AssertEqual(t, storeDay.ChargeUsd, day.ChargeUsd)
		connect.AssertEqual(t, storeDay.PurchaseCount, int64(1))
		encoded, _ = json.Marshal(stored)
		requireNoPurchaseDetails(t, string(encoded))

		// another network named is refused
		other, _ := usageTestCall(t, ctx, httpServer.URL, mint(nil), map[string]any{"network": "another-network"})
		connect.AssertEqual(t, other.IsError, true)
		own, ownOut := usageTestCall(t, ctx, httpServer.URL, mint(nil), map[string]any{"network": networkName})
		connect.AssertEqual(t, own.IsError, false)
		connect.AssertEqual(t, len(ownOut.Days), 2)
	})
}

// Fails where a store client's answer says more of a purchase than that there was one.
func requireNoPurchaseDetails(t testing.TB, answer string) {
	t.Helper()
	for _, word := range append([]string{"settlement", "data_synthetic", "7.25", "transaction_id", "sku_id", "amount_usd", "purchase_usd", "purchases"}, listingSafeTestForbidden...) {
		if strings.Contains(answer, word) {
			t.Errorf("a store client's usage shows %q: %s", word, answer)
		}
	}
}

// What a store client is answered of a day with a purchase, and what every other client is.
func TestUsageAnswerForAStoreClientOnlyCountsPurchases(t *testing.T) {
	result := &model.GetApiKeyUsageResult{From: "2026-12-01", To: "2026-12-02", Days: []*model.ApiKeyUsageDay{
		{ApiKeyId: server.NewId(), Day: "2026-12-01", ByteCount: 3, ModelCalls: 4, ChargeUsd: 0.5, Searches: 2, PurchaseCount: 1, PurchaseUsd: 7.25,
			Purchases: []*model.ApiKeyUsagePurchase{{TransactionId: "0xsyntheticsettlement", SkuId: "data_synthetic", AmountUsd: 7.25}}},
		{ApiKeyId: server.NewId(), Day: "2026-12-02", ByteCount: 5},
	}}
	store, err := json.Marshal(usageResultOf(result, true))
	if err != nil {
		t.Fatal(err)
	}
	requireNoPurchaseDetails(t, string(store))
	for _, want := range []string{`"byte_count":3`, `"model_calls":4`, `"charge_usd":0.5`, `"searches":2`, `"purchase_count":1`, `"byte_count":5`} {
		if !strings.Contains(string(store), want) {
			t.Errorf("a store client's usage lost %s: %s", want, store)
		}
	}
	open, err := json.Marshal(usageResultOf(result, false))
	if err != nil {
		t.Fatal(err)
	}
	// a day with no purchase says so to an open client, as before
	for _, want := range []string{`"transaction_id":"0xsyntheticsettlement"`, `"sku_id":"data_synthetic"`, `"amount_usd":7.25`, `"purchase_usd":7.25`, `"purchase_usd":0`} {
		if !strings.Contains(string(open), want) {
			t.Errorf("an open client's usage lost %s: %s", want, open)
		}
	}
}

// A store client's usage definition names no payment.
func TestUsageToolListingSafeDefinition(t *testing.T) {
	encoded, err := json.Marshal(usageToolDefinition(true))
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range listingSafeTestForbidden {
		if strings.Contains(string(encoded), word) {
			t.Fatalf("a store client's usage definition shows %q: %s", word, encoded)
		}
	}
	open, err := json.Marshal(usageToolDefinition(false))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(open), "x402 settlement ids") {
		t.Fatal("the open definition lost the catalog's description")
	}
}
