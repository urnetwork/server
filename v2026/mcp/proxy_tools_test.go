package mcp

// proxy_create and proxy_release through the listed catalog (sidecar
// DESIGN-MCP.md §51.4): a proxy at a location with its urls, released by its
// id; another network's proxy, fetch's proxy, another network named in the
// arguments and a token without mcp:fetch are refused.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/oauth"
	"github.com/urnetwork/server/v2026/session"
)

func callStructured(t testing.TB, clientSession *mcpsdk.ClientSession, name string, arguments map[string]any, out any) *mcpsdk.CallToolResult {
	t.Helper()
	result, err := clientSession.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if out != nil && !result.IsError {
		data, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, out); err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func resultText(result *mcpsdk.CallToolResult) string {
	texts := []string{}
	for _, content := range result.Content {
		if text, ok := content.(*mcpsdk.TextContent); ok {
			texts = append(texts, text.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func TestProxyCreateAndRelease(t *testing.T) {
	defer Testing_SetMcpCatalogListed(true)()
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		// the fixture vault holds no auth.yml: a signer of the test's own mints
		// the tokens and the resource server verifies them
		restoreSigner, err := oauth.Testing_InstallSigner()
		connect.AssertEqual(t, err, nil)
		defer restoreSigner()
		serverUrl, cleanup := startTestServer(t)
		defer cleanup()
		ctx := context.Background()

		accessToken, networkId, userId := mintTestAccessToken(t, ctx, []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch})
		clientSession := connectTestClientWithToken(t, ctx, serverUrl, accessToken)
		defer clientSession.Close()
		modelSession := session.NewLocalClientSession(ctx, "", session.NewByJwt(networkId, userId, "", false, false))
		defer modelSession.Cancel()
		proxyCount := func() int {
			result, err := model.GetNetworkProxies(modelSession)
			connect.AssertEqual(t, err, nil)
			return len(result.Clients)
		}

		created := &ProxyCreateResult{}
		result := callStructured(t, clientSession, "proxy_create", map[string]any{}, created)
		if result.IsError {
			t.Fatalf("proxy_create: %s", resultText(result))
		}
		connect.AssertEqual(t, created.ProxyId != "", true)
		connect.AssertEqual(t, created.AuthToken != "", true)
		connect.AssertEqual(t, strings.HasPrefix(created.HttpsProxyUrl, "https://"), true)
		if created.Socks5ProxyUrl != "" && !strings.Contains(created.Socks5ProxyUrl, created.AuthToken+":x@") {
			t.Errorf("the socks5 url carries no credential: %s", created.Socks5ProxyUrl)
		}
		connect.AssertEqual(t, proxyCount(), 1)

		// another network named in the arguments is refused
		result = callStructured(t, clientSession, "proxy_create", map[string]any{"network": server.NewId().String()}, nil)
		connect.AssertEqual(t, result.IsError, true)
		connect.AssertEqual(t, resultText(result), MsgOtherNetwork)
		// the token's own network by id is not
		result = callStructured(t, clientSession, "proxy_release", map[string]any{"proxy_id": created.ProxyId, "network": networkId.String()}, nil)
		connect.AssertEqual(t, result.IsError, false)
		connect.AssertEqual(t, proxyCount(), 0)

		// released once; again it is no proxy of this tool's
		result = callStructured(t, clientSession, "proxy_release", map[string]any{"proxy_id": created.ProxyId}, nil)
		connect.AssertEqual(t, result.IsError, true)

		// fetch's proxy is not this tool's to release
		binding := identityStateBinding(userId.String(), networkId, "oauth-client", McpResource)
		fetchProxy, upgrade, err := acquireProxy(modelSession, binding, "", "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, upgrade == nil, true)
		result = callStructured(t, clientSession, "proxy_release", map[string]any{"proxy_id": fetchProxy.proxyClient.ProxyId.String()}, nil)
		connect.AssertEqual(t, result.IsError, true)
		connect.AssertEqual(t, resultText(result), MsgProxyNotFound)

		// another network's proxy answers as one that doesn't exist
		otherToken, _, _ := mintTestAccessToken(t, ctx, []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch})
		otherSession := connectTestClientWithToken(t, ctx, serverUrl, otherToken)
		defer otherSession.Close()
		otherCreated := &ProxyCreateResult{}
		result = callStructured(t, otherSession, "proxy_create", map[string]any{}, otherCreated)
		connect.AssertEqual(t, result.IsError, false)
		result = callStructured(t, clientSession, "proxy_release", map[string]any{"proxy_id": otherCreated.ProxyId}, nil)
		connect.AssertEqual(t, result.IsError, true)
		connect.AssertEqual(t, resultText(result), MsgProxyNotFound)

		// without mcp:fetch, neither runs
		readToken, _, _ := mintTestAccessToken(t, ctx, []string{oauth.ScopeMcpRead})
		readSession := connectTestClientWithToken(t, ctx, serverUrl, readToken)
		defer readSession.Close()
		result = callStructured(t, readSession, "proxy_create", map[string]any{}, nil)
		connect.AssertEqual(t, result.IsError, true)
		connect.AssertEqual(t, strings.Contains(resultText(result), fmt.Sprintf("%q", oauth.ScopeMcpFetch)), true)
	})
}
