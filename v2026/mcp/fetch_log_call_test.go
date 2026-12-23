package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/oauth"
)

// A context that carries tokenInfo as a verified access token, set by the
// sdk's own bearer middleware. The token is not minted: that needs the oauth
// signer keys of a full vault, and the identity is what the fetch reads.
func fetchTestTokenContext(t testing.TB, ctx context.Context, tokenInfo *auth.TokenInfo) context.Context {
	var tokenCtx context.Context
	handler := auth.RequireBearerToken(
		func(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
			return tokenInfo, nil
		},
		nil,
	)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCtx = r.Context()
	}))
	r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer synthetic-token")
	handler.ServeHTTP(httptest.NewRecorder(), r)
	if tokenCtx == nil {
		t.Fatal("the bearer middleware refused the synthetic token")
	}
	return tokenCtx
}

// The fetch tool's failure path logs the failure's kind and nothing of where:
// a page fetch that times out through connect writes one "[mcp]fetch error =
// timeout" line, and no "[mcp]fetch" line names the page's host, path or
// query. The line named the host and printed the error, whose text holds the
// url (2026-12-09 review). The call goes to the tool's registered handler as
// the sdk calls it once the token is verified.
func TestFetchToolFailureLogNamesNoDestination(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		stack := setupFetchTestStackWithOptions(t, &fetchTestStackOptions{})
		defer stack.close()
		defer useFetchTestStack(stack)()

		originalFetchCallBudget := fetchCallBudget
		fetchCallBudget = 1 * time.Second
		defer func() {
			fetchCallBudget = originalFetchCallBudget
		}()

		tokenCtx := fetchTestTokenContext(t, stack.ctx, &auth.TokenInfo{
			Scopes:     []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch},
			Expiration: time.Now().Add(time.Hour),
			UserID:     stack.pdUserId.String(),
			Extra: map[string]any{
				"network_id": stack.pdNetworkId,
				"principal":  "",
				"roles":      []string{},
				"client_id":  fetchTestOAuthClientId,
			},
		})
		pageUrl, err := url.Parse(stack.webUrl + "/synthetic-page-path?synthetic-key=synthetic-value")
		if err != nil {
			t.Fatal(err)
		}
		var result *mcpsdk.CallToolResult
		output := captureFetchStderr(t, func() {
			result, _, err = fetchTool(
				tokenCtx,
				&mcpsdk.CallToolRequest{
					Extra: &mcpsdk.RequestExtra{
						Header: http.Header{"X-Ur-Remote-Addr": []string{"192.0.2.1:1234"}},
					},
				},
				FetchArgs{
					Url:              pageUrl.String(),
					SignedProxyId:    stack.mcpSignedProxyId,
					IncludeResources: includeResourcesNone,
				},
			)
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.IsError, true)

		errorLines := 0
		for _, line := range strings.Split(output, "\n") {
			if !strings.Contains(line, "[mcp]fetch") {
				continue
			}
			for _, part := range []string{pageUrl.Host, pageUrl.Hostname(), "synthetic-page-path", "synthetic-key", "synthetic-value"} {
				if strings.Contains(line, part) {
					t.Fatalf("a fetch log line names the destination (%q): %q", part, line)
				}
			}
			if strings.HasSuffix(line, "[mcp]fetch error = timeout") {
				errorLines += 1
			}
		}
		if errorLines != 1 {
			t.Fatalf("the fetch logged %d timeout lines, want 1: %q", errorLines, output)
		}
	})
}
