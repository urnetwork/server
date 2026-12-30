package oauth

// Coverage for the retirement of mcp:fetch at the Bot launch (mcp_scopes.go;
// Q-OB-23, QD-1498). With the setting on, mcp:fetch is listed and granted as
// before; with it off, it is listed nowhere, granted to no request, and dropped
// from every token issued, an earlier grant's included, while every other scope
// is untouched.

import (
	"context"
	"errors"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
)

func TestMcpScopeSettingsRetireOnlyFetch(t *testing.T) {
	allScopes := []string{ScopeOpenid, ScopeOfflineAccess, ScopeMcpRead, ScopeMcpFetch}

	defaults := DefaultMcpScopeSettings()
	connect.AssertEqual(t, defaults.FetchEnabled, true)
	connect.AssertEqual(t, defaults.LiveScopes(allScopes), allScopes)
	for _, scope := range allScopes {
		connect.AssertEqual(t, defaults.Retired(scope), false)
	}

	retired := &McpScopeSettings{FetchEnabled: false}
	connect.AssertEqual(t, retired.Retired(ScopeMcpFetch), true)
	for _, scope := range []string{ScopeOpenid, ScopeOfflineAccess, ScopeMcpRead} {
		connect.AssertEqual(t, retired.Retired(scope), false)
	}
	connect.AssertEqual(t, retired.LiveScopes(allScopes), []string{ScopeOpenid, ScopeOfflineAccess, ScopeMcpRead})
	// a new slice: the caller's is left as it was
	connect.AssertEqual(t, allScopes, []string{ScopeOpenid, ScopeOfflineAccess, ScopeMcpRead, ScopeMcpFetch})
}

// What is installed is what every reader gets, as a copy, until it is put back;
// nil installs the defaults.
func TestMcpScopeSettingsInstallAndRestore(t *testing.T) {
	connect.AssertEqual(t, CurrentMcpScopeSettings(), DefaultMcpScopeSettings())

	settings := &McpScopeSettings{FetchEnabled: false}
	restore := SetMcpScopeSettings(settings)
	defer restore()
	connect.AssertEqual(t, CurrentMcpScopeSettings().FetchEnabled, false)
	// neither the installer's value nor a reader's copy changes what is
	// installed
	settings.FetchEnabled = true
	CurrentMcpScopeSettings().FetchEnabled = true
	connect.AssertEqual(t, CurrentMcpScopeSettings().FetchEnabled, false)

	restoreRetired := SetMcpScopeSettings(nil)
	connect.AssertEqual(t, CurrentMcpScopeSettings(), DefaultMcpScopeSettings())
	restoreRetired()
	connect.AssertEqual(t, CurrentMcpScopeSettings().FetchEnabled, false)

	restore()
	connect.AssertEqual(t, CurrentMcpScopeSettings(), DefaultMcpScopeSettings())
}

// The scope lists and both metadata documents name mcp:fetch while it is live,
// and leave it, and only it, out once it is retired, with the catalog listed or
// not; a request's mcp:fetch is then dropped as an unknown scope is.
func TestRetiredFetchScopeIsListedNowhere(t *testing.T) {
	defer Testing_SetIssuer("https://issuer.scopes.example")()

	for listed, catalogScopes := range map[bool][]string{false: {}, true: {ScopeMcpEnclave}} {
		restoreCatalog := Testing_SetMcpCatalogListed(listed)
		live := append([]string{ScopeMcpRead, ScopeMcpFetch}, catalogScopes...)
		connect.AssertEqual(t, SupportedScopes(), []string{ScopeOpenid, ScopeOfflineAccess, ScopeMcpRead, ScopeMcpFetch, ScopeMcpEnclave})
		connect.AssertEqual(t, McpResourceScopes(), live)
		connect.AssertEqual(t, ServerMetadata().ScopesSupported, []string{ScopeOpenid, ScopeOfflineAccess, ScopeMcpRead, ScopeMcpFetch, ScopeMcpEnclave})
		connect.AssertEqual(t, McpProtectedResourceMetadata(testResource).ScopesSupported, live)
		connect.AssertEqual(t, FilterSupportedScopes([]string{ScopeMcpRead, ScopeMcpFetch}), []string{ScopeMcpRead, ScopeMcpFetch})

		restoreFetch := SetMcpScopeSettings(&McpScopeSettings{FetchEnabled: false})
		retired := append([]string{ScopeMcpRead}, catalogScopes...)
		connect.AssertEqual(t, SupportedScopes(), []string{ScopeOpenid, ScopeOfflineAccess, ScopeMcpRead, ScopeMcpEnclave})
		connect.AssertEqual(t, McpResourceScopes(), retired)
		connect.AssertEqual(t, ServerMetadata().ScopesSupported, []string{ScopeOpenid, ScopeOfflineAccess, ScopeMcpRead, ScopeMcpEnclave})
		connect.AssertEqual(t, McpProtectedResourceMetadata(testResource).ScopesSupported, retired)
		connect.AssertEqual(t, FilterSupportedScopes([]string{ScopeMcpRead, ScopeMcpFetch, "mcp:unknown"}), []string{ScopeMcpRead})
		connect.AssertEqual(t, FilterSupportedScopes([]string{ScopeMcpFetch}), []string{})
		restoreFetch()
		restoreCatalog()
	}
}

// With fetch retired, an approval that asks for mcp:fetch is granted the rest
// and no mcp:fetch: not in its remembered consent, its access token, its
// refresh token or what that refresh token mints. A request for mcp:fetch alone
// names no supported scope and is refused.
func TestRetiredFetchScopeIsNotGranted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetIssuer(testIssuer)()
		defer Testing_SetSignerKeys(newTestSignerKey(t, SignerKeySetMcp))()
		defer SetMcpScopeSettings(&McpScopeSettings{FetchEnabled: false})()
		ctx := context.Background()

		client := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		user := testAuthorizingUser(t, ctx)
		request := testAuthorizationRequest(client, []string{ScopeOfflineAccess, ScopeMcpRead, ScopeMcpFetch})
		grantedScope := FormatScope([]string{ScopeOfflineAccess, ScopeMcpRead})

		code, err := Authorize(ctx, request, user)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ConsentSatisfies(ctx, user.UserId, client.ClientId, []string{ScopeOfflineAccess, ScopeMcpRead}), true)
		connect.AssertEqual(t, ConsentSatisfies(ctx, user.UserId, client.ClientId, []string{ScopeMcpFetch}), false)

		response, err := ExchangeCode(ctx, &ExchangeCodeArgs{
			Code:         code,
			ClientId:     client.ClientId,
			RedirectUri:  request.RedirectUri,
			CodeVerifier: testCodeVerifier,
			Resource:     testResource,
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, response.Scope, grantedScope)
		claims, err := VerifyAccessToken(response.AccessToken, testResource)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, claims.Scope, grantedScope)

		// the refresh token recorded no mcp:fetch: refreshing to it is a
		// widening, refused, and a plain refresh mints the rest
		_, err = Refresh(ctx, &RefreshArgs{
			RefreshToken: response.RefreshToken,
			ClientId:     client.ClientId,
			Scopes:       []string{ScopeMcpFetch},
		})
		connect.AssertEqual(t, err != nil, true)
		refreshed, err := Refresh(ctx, &RefreshArgs{
			RefreshToken: response.RefreshToken,
			ClientId:     client.ClientId,
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refreshed.Scope, grantedScope)

		_, err = Authorize(ctx, testAuthorizationRequest(client, []string{ScopeMcpFetch}), user)
		connect.AssertEqual(t, errors.Is(err, ErrInvalidRequest), true)
	})
}

// A code approved, and a refresh token granted, while fetch was live carry
// mcp:fetch as before. Once fetch is retired the tokens either one mints lack
// it; the grant keeps its record, so the scope comes back only with the
// setting.
func TestRetiredFetchScopeIsDroppedFromEarlierGrants(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetIssuer(testIssuer)()
		defer Testing_SetSignerKeys(newTestSignerKey(t, SignerKeySetMcp))()
		ctx := context.Background()

		client := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		user := testAuthorizingUser(t, ctx)
		request := testAuthorizationRequest(client, []string{ScopeOfflineAccess, ScopeMcpRead, ScopeMcpFetch})
		liveScope := FormatScope([]string{ScopeOfflineAccess, ScopeMcpRead, ScopeMcpFetch})
		retiredScope := FormatScope([]string{ScopeOfflineAccess, ScopeMcpRead})
		exchangeCode := func(code string) (*TokenResponse, error) {
			return ExchangeCode(ctx, &ExchangeCodeArgs{
				Code:         code,
				ClientId:     client.ClientId,
				RedirectUri:  request.RedirectUri,
				CodeVerifier: testCodeVerifier,
				Resource:     testResource,
			})
		}
		accessTokenScope := func(response *TokenResponse) string {
			claims, err := VerifyAccessToken(response.AccessToken, testResource)
			connect.AssertEqual(t, err, nil)
			return claims.Scope
		}

		// approved while fetch is live: granted as today
		firstCode, err := Authorize(ctx, request, user)
		connect.AssertEqual(t, err, nil)
		pendingCode, err := Authorize(ctx, request, user)
		connect.AssertEqual(t, err, nil)
		live, err := exchangeCode(firstCode)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, live.Scope, liveScope)
		connect.AssertEqual(t, accessTokenScope(live), liveScope)

		restore := SetMcpScopeSettings(&McpScopeSettings{FetchEnabled: false})
		defer restore()

		fromPendingCode, err := exchangeCode(pendingCode)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, fromPendingCode.Scope, retiredScope)
		connect.AssertEqual(t, accessTokenScope(fromPendingCode), retiredScope)

		fromRefresh, err := Refresh(ctx, &RefreshArgs{
			RefreshToken: live.RefreshToken,
			ClientId:     client.ClientId,
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, fromRefresh.Scope, retiredScope)
		connect.AssertEqual(t, accessTokenScope(fromRefresh), retiredScope)

		restore()
		liveAgain, err := Refresh(ctx, &RefreshArgs{
			RefreshToken: fromRefresh.RefreshToken,
			ClientId:     client.ClientId,
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, liveAgain.Scope, liveScope)
		connect.AssertEqual(t, accessTokenScope(liveAgain), liveScope)
	})
}
