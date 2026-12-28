package mcp

// Listing-safe mode (owner 2026-12-18): a store's OAuth client never sees
// x402 terms, a price or a payment field; every other client does. No
// database: tools/list reads none, and the tokens are minted here.

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"net/http"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/oauth"
)

const listingSafeTestStoreClient = "https://store.example/oauth/client.json"
const listingSafeTestOpenClient = "https://agent.example/oauth/client.json"

// The words a listing-safe client must never be shown.
var listingSafeTestForbidden = []string{"x402", "accepts", "payment_required", "USDC", "$"}

// The same in the tools' listing, where "accepts" is a verb too and $ ends a schema's pattern: the field of a payment's
// terms and a price.
var listingSafeTestForbiddenInTools = regexp.MustCompile(`x402|payment_required|USDC|"accepts"|\$ ?[0-9]`)

func listingSafeTestTools(t *testing.T, ctx context.Context, serverUrl string, clientId string) (string, string) {
	t.Helper()
	accessToken, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
		UserId:    server.NewId(),
		NetworkId: server.NewId(),
		ClientId:  clientId,
		Audience:  McpResource,
		Scopes:    []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch},
	})
	if err != nil {
		t.Fatal(err)
	}
	session := connectTestClientWithToken(t, ctx, serverUrl, accessToken)
	defer session.Close()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(tools)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded), session.InitializeResult().Instructions
}

func TestListingSafeClientSeesNoX402InTheToolsItIsServed(t *testing.T) {
	restoreSigner, err := oauth.Testing_InstallSigner()
	if err != nil {
		t.Fatal(err)
	}
	defer restoreSigner()
	defer oauth.Testing_SetListingSafeClients(listingSafeTestStoreClient)()

	settings := testStandingApplicationSettings()
	httpServer := httptest.NewServer(newMcpHandlerFuncFor(newMcpServerFor(settings, false), newMcpServerFor(settings, true), settings))
	defer httpServer.Close()
	previousResource := McpResource
	McpResource = httpServer.URL
	defer func() { McpResource = previousResource }()
	ctx := context.Background()

	storeTools, storeInstructions := listingSafeTestTools(t, ctx, httpServer.URL, listingSafeTestStoreClient)
	if word := listingSafeTestForbiddenInTools.FindString(storeTools); word != "" {
		t.Fatalf("a store client's tools/list shows %q: %s", word, storeTools)
	}
	for _, word := range listingSafeTestForbidden {
		if strings.Contains(storeInstructions, word) {
			t.Fatalf("a store client's instructions show %q", word)
		}
	}
	if strings.Contains(storeTools, `"payment"`) {
		t.Fatal("a store client's fetch takes a payment")
	}
	if !strings.Contains(storeTools, `"openWorldHint":true`) {
		t.Fatal("fetch's openWorldHint is not true for a store client")
	}
	if !strings.Contains(storeTools, "ur.io") {
		t.Fatal("a store client is not told where to add balance")
	}

	openTools, openInstructions := listingSafeTestTools(t, ctx, httpServer.URL, listingSafeTestOpenClient)
	if !strings.Contains(openTools, `"payment"`) || !strings.Contains(openTools, "x402") {
		t.Fatal("an open client's fetch lost its x402 payment")
	}
	if !strings.Contains(openInstructions, "payment_required") {
		t.Fatal("an open client's instructions lost the payment step")
	}
}

// fetch's plan-limit answer: plain words for a store client, the x402 terms
// for everyone else.
func TestListingSafeFetchShortResultCarriesNoTerms(t *testing.T) {
	terms := controller.Testing_NewX402Terms(&controller.X402PaymentRequired{
		X402Version: controller.X402VersionV1,
		Error:       "payment required",
		Accepts:     []controller.X402Accept{{Scheme: "exact", Network: "base", MaxAmountRequired: "5000000", PayTo: "0x" + strings.Repeat("b1", 20)}},
	}, &controller.X402PaymentRequiredV2{
		X402Version: controller.X402VersionV2,
		Error:       "payment required",
		Resource:    controller.X402ResourceInfo{Url: "https://mcp.example/"},
		Accepts:     []controller.X402AcceptV2{{Scheme: "exact", Network: "eip155:8453", Amount: "5000000", PayTo: "0x" + strings.Repeat("b1", 20)}},
	}, "UR Pro, 1 month", 5)
	upgrade := &upgradeRequired{message: MsgFetchUpgradeRequired, terms: terms}

	result, out, err := listingSafeFetchShortResult(upgrade)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(result)
	for _, word := range listingSafeTestForbidden {
		if strings.Contains(string(encoded), word) {
			t.Fatalf("a store client's result shows %q: %s", word, encoded)
		}
	}
	if out.X402Version != 0 || out.Accepts != nil || out.PaymentRequired != nil || !result.IsError {
		t.Fatal("a store client's result carries terms")
	}

	result, out, err = fetchUpgradeResult(upgrade)
	if err != nil {
		t.Fatal(err)
	}
	if out.X402Version == 0 || out.Accepts == nil {
		t.Fatal("an open client's result lost its terms")
	}
	// the open client's PaymentRequired declares the Bazaar's discovery of
	// the tool, with a PNG icon
	encoded, _ = json.Marshal(result)
	for _, want := range []string{`"bazaar"`, `"toolName":"fetch"`, `"type":"mcp"`, `.png`} {
		if !strings.Contains(string(encoded), strings.ReplaceAll(want, `"`, `\"`)) && !strings.Contains(string(encoded), want) {
			t.Fatalf("an open client's 402 lacks %s: %s", want, encoded)
		}
	}
}

// The token's client decides, through the allowlist: exact ids and
// prefixes, never every client; a request with no token is not listing-safe.
func TestListingSafeContext(t *testing.T) {
	restoreSigner, err := oauth.Testing_InstallSigner()
	if err != nil {
		t.Fatal(err)
	}
	defer restoreSigner()
	defer oauth.Testing_SetListingSafeClients(listingSafeTestStoreClient, "https://other-store.example/*", "*", "")()

	var seen bool
	handler := requireAccessToken(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = listingSafeContext(r.Context())
	}), testStandingApplicationSettings())
	for clientId, want := range map[string]bool{
		listingSafeTestStoreClient:                     true,
		"https://other-store.example/a/client.json":    true,
		listingSafeTestOpenClient:                      false,
		"https://store.example/oauth/client.json.evil": false,
	} {
		accessToken, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
			UserId:    server.NewId(),
			NetworkId: server.NewId(),
			ClientId:  clientId,
			Audience:  McpResource,
			Scopes:    []string{oauth.ScopeMcpRead},
		})
		if err != nil {
			t.Fatal(err)
		}
		seen = !want
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
		request.Header.Set("Authorization", "Bearer "+accessToken)
		handler.ServeHTTP(httptest.NewRecorder(), request)
		if seen != want {
			t.Fatalf("client %q listing-safe %t, want %t", clientId, seen, want)
		}
	}
	if listingSafeContext(context.Background()) {
		t.Fatal("a request with no token is listing-safe")
	}
}
