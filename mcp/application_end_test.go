package mcp

// A person disconnects an application while its access token still lives (oauth's application.go).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
)

func applicationEndTestToken(t testing.TB) (string, *model.OauthApplicationsEnd) {
	t.Helper()
	t.Cleanup(oauth.Testing_SetIssuer("https://auth.mcp.example"))
	t.Cleanup(oauth.Testing_SetSignerKeys(oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetMcp)))
	args := &oauth.MintAccessTokenArgs{
		UserId:    server.NewId(),
		NetworkId: server.NewId(),
		ClientId:  "https://claude.ai/mcp",
		Audience:  McpResource,
		Scopes:    []string{oauth.ScopeMcpRead},
	}
	token, _, err := oauth.MintAccessToken(args)
	connect.AssertEqual(t, err, nil)
	return token, &model.OauthApplicationsEnd{NetworkId: args.NetworkId, UserId: args.UserId, ClientId: args.ClientId, EndTime: server.NowUtc()}
}

// What the endpoint answers a request with the token, whose handler here only says that the request reached it.
func applicationEndTestAnswer(token string, settings *McpServerSettings) *httptest.ResponseRecorder {
	handler := requireAccessToken(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), settings)
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

// The token works until the end, and is then refused with the challenge that sends the application back to the person.
func TestADisconnectedApplicationIsRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		token, end := applicationEndTestToken(t)
		settings := DefaultMcpServerSettings()
		connect.AssertEqual(t, applicationEndTestAnswer(token, settings).Code, http.StatusNoContent)
		connect.AssertEqual(t, model.SetOauthApplicationsEndMark(context.Background(), end), nil)
		refused := applicationEndTestAnswer(token, settings)
		connect.AssertEqual(t, refused.Code, http.StatusUnauthorized)
		connect.AssertEqual(t, strings.Contains(refused.Header().Get("WWW-Authenticate"), "resource_metadata="), true)
	})
}

// While the end can't be read the token is refused for now: a 503 with a time to try again, and no challenge, since the
// application may well stand.
func TestAnUnreadApplicationIsRefusedForNow(t *testing.T) {
	token, _ := applicationEndTestToken(t)
	settings := DefaultMcpServerSettings()
	settings.CheckApplicationStands = func(ctx context.Context, claims *oauth.AccessTokenClaims) error {
		return fmt.Errorf("%w: %w", oauth.ErrApplicationUnread, errors.New("no answer"))
	}
	refused := applicationEndTestAnswer(token, settings)
	connect.AssertEqual(t, refused.Code, http.StatusServiceUnavailable)
	connect.AssertEqual(t, refused.Header().Get("Retry-After"), "5")
	connect.AssertEqual(t, refused.Header().Get("WWW-Authenticate"), "")
}

// The mark outlives every token it stops, where a resource takes one past its expiry too.
func TestTheEndMarkOutlivesTheLongestToken(t *testing.T) {
	longest := oauth.DefaultGrantTokenSettings().AccessTokenDuration + DefaultMcpServerSettings().AccessTokenClockSkew
	lifetime := model.DefaultOauthApplicationSettings().MarkLifetime
	connect.AssertEqual(t, longest < lifetime, true)
	connect.AssertEqual(t, lifetime < longest+time.Hour, true)
}
