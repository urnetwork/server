package oauth

// A code used twice revokes what it issued (code_replay.go): a presentation of
// a redeemed code that proves what the redeeming exchange proved, but is not
// an exact resend of it, revokes the refresh family the exchange issued, as
// rfc 6749 4.1.2 asks. One that proves less revokes nothing, and an exact
// resend is replayed, never revoked. These tests post to the token endpoint,
// so they also run against a server without the revocation, where a code's
// second use revoked nothing and each fails.

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// The refresh token is live: neither rotated nor revoked.
func testRefreshTokenLive(t testing.TB, ctx context.Context, refreshToken string) bool {
	t.Helper()
	live := false
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT EXISTS (
				SELECT 1
				FROM oauth_refresh_token
				WHERE token_hash = $1 AND rotate_time IS NULL AND revoke_time IS NULL
			)
			`,
			tokenHash(refreshToken),
		).Scan(&live))
	})
	return live
}

// The refresh tokens of the client that are live: neither rotated nor
// revoked.
func testClientLiveRefreshTokenCount(t testing.TB, ctx context.Context, clientId string) int {
	t.Helper()
	count := 0
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT COUNT(*)
			FROM oauth_refresh_token
			WHERE client_id = $1 AND rotate_time IS NULL AND revoke_time IS NULL
			`,
			clientId,
		).Scan(&count))
	})
	return count
}

// The grant a code issued is revoked: the refresh token its holder has now
// is refused at the token endpoint.
func requireTestCodeGrantRevoked(t testing.TB, ctx context.Context, clientId string, refreshToken string, reuse string) {
	t.Helper()
	if w := testPostRefresh(ctx, clientId, refreshToken, "", "203.0.113.10:40100"); w.Code == http.StatusOK {
		t.Fatalf("after a reuse of the code %s, its grant still refreshes: %s", reuse, w.Body.String())
	}
}

// A presentation of a redeemed code that proves what the redeeming exchange
// proved, the same client, redirect uri and verifier, but is not an exact
// resend revokes the grant the code issued: the refresh token the client then
// holds, the first answer's or its successor, stops refreshing. Before, the
// presentation was refused and the grant lived on.
func TestCodeReuseProvingTheVerifierRevokesTheGrant(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		for _, c := range []struct {
			reuse string
			// runs between the exchange and the reuse; returns the refresh
			// token the client then holds
			before     func(client *Client, form url.Values, first *TokenResponse) string
			change     func(form url.Values)
			remoteAddr string
		}{
			{reuse: "from another network", remoteAddr: "203.0.113.20:40001"},
			{reuse: "from an ipv6 network", remoteAddr: "[2001:db8::10]:40001"},
			{reuse: "from an unknown address", remoteAddr: "unknown"},
			{
				reuse:      "naming the resource otherwise",
				change:     func(form url.Values) { form.Set("resource", testResource+"/") },
				remoteAddr: "203.0.113.10:40001",
			},
			{
				reuse:      "naming no resource",
				change:     func(form url.Values) { form.Del("resource") },
				remoteAddr: "203.0.113.10:40001",
			},
			{
				reuse: "past the window",
				before: func(client *Client, form url.Values, first *TokenResponse) string {
					server.Tx(ctx, func(tx server.PgTx) {
						server.RaisePgResult(tx.Exec(
							ctx,
							`UPDATE oauth_authorization_code SET redeem_time = redeem_time - $2 * interval '1 second' WHERE code_hash = $1`,
							tokenHash(form.Get("code")),
							DefaultCodeReplaySettings().ReplayWindow.Seconds(),
						))
					})
					return first.RefreshToken
				},
				remoteAddr: "203.0.113.10:40001",
			},
			{
				reuse: "after its refresh token was used",
				before: func(client *Client, form url.Values, first *TokenResponse) string {
					return testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, first.RefreshToken, "", "203.0.113.10:40003")).RefreshToken
				},
				remoteAddr: "203.0.113.10:40001",
			},
		} {
			client, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())
			first := testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))
			held := first.RefreshToken
			if c.before != nil {
				held = c.before(client, form, first)
			}

			reuse := maps.Clone(form)
			if c.change != nil {
				c.change(reuse)
			}
			requireTestInvalidGrant(t, testPostCode(ctx, reuse, c.remoteAddr), "a reuse of the code "+c.reuse)
			requireTestCodeGrantRevoked(t, ctx, client.ClientId, held, c.reuse)
			connect.AssertEqual(t, testClientLiveRefreshTokenCount(t, ctx, client.ClientId), 0)
		}
	})
}

// A code minted without a pkce challenge, which only a confidential client
// gets, is proven by the client's secret: a presentation without it is refused
// at client authentication and revokes nothing, and the client's own
// authenticated second use, which is never replayed, revokes the grant.
// Before, the second use was refused and the grant lived on.
func TestCodeReuseByItsConfidentialClientRevokesTheGrant(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, secret, err := RegisterClient(ctx, &clientMetadataDocument{
			RedirectUris:            []string{testZapierRedirectUri},
			TokenEndpointAuthMethod: TokenEndpointAuthSecretPost,
		})
		connect.AssertEqual(t, err, nil)
		user := testAuthorizingUser(t, ctx)
		code, err := Authorize(ctx, &AuthorizationRequest{
			ClientId:     client.ClientId,
			RedirectUri:  testZapierRedirectUri,
			ResponseType: "code",
			Scopes:       []string{ScopeOfflineAccess, ScopeMcpRead},
			Resource:     testResource,
		}, user)
		connect.AssertEqual(t, err, nil)
		form := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"client_id":     {client.ClientId},
			"client_secret": {secret},
			"redirect_uri":  {testZapierRedirectUri},
			"resource":      {testResource},
		}
		first := testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))

		withoutTheSecret := maps.Clone(form)
		withoutTheSecret.Set("client_secret", "wrong-secret")
		if w := testPostCode(ctx, withoutTheSecret, "203.0.113.10:40001"); w.Code == http.StatusOK {
			t.Fatalf("a reuse without the client's secret was answered: %s", w.Body.String())
		}
		connect.AssertEqual(t, testRefreshTokenLive(t, ctx, first.RefreshToken), true)

		requireTestInvalidGrant(t, testPostCode(ctx, form, "203.0.113.10:40002"), "the confidential client's second use of its code")
		if testRefreshTokenLive(t, ctx, first.RefreshToken) {
			t.Fatal("after the confidential client's second use of its code, its grant's refresh token is live")
		}
	})
}

// A presentation of a redeemed code that proves less than the redeeming
// exchange did (another verifier, another registered client, another redirect
// uri, another resource) is refused and revokes nothing: the refresh token
// stays live, and the client's exact resend is still answered. A reuse that
// proves the verifier, from another network, then does revoke, so the
// refusals before it changed nothing because they proved less, not because
// nothing revokes.
func TestCodeReuseWithoutTheVerifierRevokesNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		otherClient := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		for _, c := range []struct {
			reuse  string
			change func(form url.Values)
		}{
			{reuse: "with another verifier", change: func(form url.Values) { form.Set("code_verifier", "other-verifier-other-verifier-other-verifier") }},
			{reuse: "by another registered client", change: func(form url.Values) { form.Set("client_id", otherClient.ClientId) }},
			{reuse: "to another redirect uri", change: func(form url.Values) { form.Set("redirect_uri", "https://client.example/other-callback") }},
			{reuse: "for another resource", change: func(form url.Values) { form.Set("resource", "https://resource.example") }},
		} {
			client, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())
			first := testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))

			reuse := maps.Clone(form)
			c.change(reuse)
			requireTestInvalidGrant(t, testPostCode(ctx, reuse, "203.0.113.20:40001"), "a reuse of the code "+c.reuse)
			if !testRefreshTokenLive(t, ctx, first.RefreshToken) {
				t.Fatalf("a reuse of the code %s revoked its grant", c.reuse)
			}
			requireTestResendAnswered(t, testPostCode(ctx, form, "203.0.113.10:40002"), first)

			requireTestInvalidGrant(t, testPostCode(ctx, form, "203.0.113.20:40003"), "a reuse of the code from another network")
			if testRefreshTokenLive(t, ctx, first.RefreshToken) {
				t.Fatalf("after a reuse %s, a reuse that proves the verifier revoked nothing", c.reuse)
			}
			connect.AssertEqual(t, testClientLiveRefreshTokenCount(t, ctx, client.ClientId), 0)
		}
	})
}

// An exact resend inside the window is replayed, never revoked: after the
// client's resends, the refresh token in the answer is still live. A reuse
// from another network then revokes it, so the resends kept the grant because
// they were exact, not because nothing revokes.
func TestCodeExactResendIsReplayedAndRevokesNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())
		first := testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))

		for _, remoteAddr := range []string{"203.0.113.10:40001", "203.0.113.11:40002"} {
			requireTestResendAnswered(t, testPostCode(ctx, form, remoteAddr), first)
		}
		if !testRefreshTokenLive(t, ctx, first.RefreshToken) {
			t.Fatal("the client's exact resends revoked its grant")
		}

		requireTestInvalidGrant(t, testPostCode(ctx, form, "203.0.113.20:40003"), "a reuse of the code from another network")
		requireTestCodeGrantRevoked(t, ctx, client.ClientId, first.RefreshToken, "from another network")
	})
}

// A replay and a revocation of one code that run at once end the same way
// whichever comes first: the grant revoked, and nothing the code issued live.
//   - The revocation lands while the client's exact resend has opened its
//     answer and not yet checked the answer's refresh token: the resend is
//     held there until the revocation answers, then finds the token revoked
//     and is refused, so it answers nothing over the revocation.
//   - The replay answers first: the revocation after it revokes the refresh
//     token it answered.
//
// Before, the reuse revoked nothing, and both grants stayed live.
func TestCodeReplayAndRevocationRacingEndConsistently(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)

		// the revocation lands while the replay checks
		client, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())
		first := testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))
		reachedC := make(chan struct{})
		reached := sync.OnceFunc(func() { close(reachedC) })
		releaseC := make(chan struct{})
		release := sync.OnceFunc(func() { close(releaseC) })
		defer release()
		heldCtx := Testing_WithCodeReplayLiveCheck(ctx, func() {
			reached()
			// a bound, not a timing: released once the revocation answers
			select {
			case <-releaseC:
			case <-time.After(time.Minute):
			}
		})
		resentC := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			resentC <- testPostCode(heldCtx, form, "203.0.113.10:40001")
		}()
		var resent *httptest.ResponseRecorder
		select {
		case <-reachedC:
		case resent = <-resentC:
			// the resend answered without stopping before its check
		case <-time.After(time.Minute):
			t.Fatal("the client's resend never opened its answer")
		}
		requireTestInvalidGrant(t, testPostCode(ctx, form, "203.0.113.20:40002"), "a reuse of the code from another network")
		release()
		if resent == nil {
			resent = <-resentC
		}
		requireTestInvalidGrant(t, resent, "the client's resend held across the revocation")
		connect.AssertEqual(t, testClientLiveRefreshTokenCount(t, ctx, client.ClientId), 0)

		// the replay answers first
		client, _, form = testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())
		first = testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))
		requireTestResendAnswered(t, testPostCode(ctx, form, "203.0.113.10:40001"), first)
		requireTestInvalidGrant(t, testPostCode(ctx, form, "203.0.113.20:40002"), "a reuse of the code from another network")
		requireTestCodeGrantRevoked(t, ctx, client.ClientId, first.RefreshToken, "from another network, after a replay")
		connect.AssertEqual(t, testClientLiveRefreshTokenCount(t, ctx, client.ClientId), 0)
	})
}

// Makes the store fail to read the code's kept answer, as every read fails
// while Redis is down or slow: the answer's key holds a list, so a read of it
// is answered with a Redis error (WRONGTYPE), which is not an answer about
// the key. A later keep of the answer replaces the list.
func testFailCodeReplayStore(t testing.TB, ctx context.Context, form url.Values) {
	t.Helper()
	key := testCodeReplayFor(ctx, form, "203.0.113.10:40000").redisKey()
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.Del(ctx, key).Err())
		server.Raise(r.RPush(ctx, key, "unreadable").Err())
		server.Raise(r.Expire(ctx, key, time.Minute).Err())
	})
}

// Settings whose wait for an answer not kept yet is short. A bound, not a
// timing: in these tests the answer cannot be kept or read within it.
func testShortCodeReplayWait() *CodeReplaySettings {
	settings := DefaultCodeReplaySettings()
	settings.PendingWaitTimeout = 200 * time.Millisecond
	return settings
}

// A reuse of the code that proves the verifier, from another network, while
// the store cannot be read is refused and revokes nothing: whether it is the
// client's exact resend is unknown (owner, 2026-12-12). The same reuse while
// the store is read revokes the grant. Before, the store's error read as no
// answer kept, and the reuse revoked the grant either way.
func TestCodeReuseWhileTheStoreFailsRevokesNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		for _, c := range []struct {
			store   string
			fail    bool
			revokes bool
		}{
			{store: "is read", fail: false, revokes: true},
			{store: "fails", fail: true, revokes: false},
		} {
			_, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())
			first := testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))
			if c.fail {
				testFailCodeReplayStore(t, ctx, form)
			}

			reuseCtx := Testing_WithCodeReplay(ctx, testShortCodeReplayWait(), nil, nil)
			requireTestInvalidGrant(t, testPostCode(reuseCtx, form, "203.0.113.20:40001"), "a reuse of the code while the store "+c.store)
			if live := testRefreshTokenLive(t, ctx, first.RefreshToken); live == c.revokes {
				t.Fatalf("a reuse of the code while the store %s left the grant live %t", c.store, live)
			}
		}
	})
}

// Two copies of one exchange at once, the copy that redeems held before it
// keeps its answer until the other has been answered: the other waits for the
// answer to its bound (PendingWaitTimeout, 5 s by default) and is refused.
// When the store answered its reads without the answer, the waiting copy is a
// second use, and revokes the grant the first copy holds; when the store could
// not be read, it revokes nothing, and the first copy's grant lives. Before,
// the waiting copy revoked the grant either way.
func TestCodeExchangeCopyThatOutwaitsItsAnswerRevokesOnlyWhenTheStoreIsRead(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		for _, c := range []struct {
			store   string
			fail    bool
			revokes bool
		}{
			{store: "is read", fail: false, revokes: true},
			{store: "fails", fail: true, revokes: false},
		} {
			_, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())
			redeemedC := make(chan struct{})
			redeemed := sync.OnceFunc(func() { close(redeemedC) })
			releaseC := make(chan struct{})
			release := sync.OnceFunc(func() { close(releaseC) })
			firstCtx := Testing_WithCodeReplay(ctx, testShortCodeReplayWait(), nil, func() {
				redeemed()
				// a bound, not a timing: released once the other copy is answered
				select {
				case <-releaseC:
				case <-time.After(time.Minute):
				}
			})
			firstC := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				firstC <- testPostCode(firstCtx, form, "203.0.113.10:40000")
			}()
			var answered *httptest.ResponseRecorder
			select {
			case <-redeemedC:
			case answered = <-firstC:
				// the first copy answered without stopping before its keep
			case <-time.After(time.Minute):
				release()
				t.Fatal("the first copy never redeemed the code")
			}
			if c.fail {
				testFailCodeReplayStore(t, ctx, form)
			}

			waited := testPostCode(Testing_WithCodeReplay(ctx, testShortCodeReplayWait(), nil, nil), form, "203.0.113.10:40001")
			release()
			if answered == nil {
				answered = <-firstC
			}
			first := testExchangeAnswer(t, answered)
			requireTestInvalidGrant(t, waited, "the copy that outwaited its answer while the store "+c.store)
			if live := testRefreshTokenLive(t, ctx, first.RefreshToken); live == c.revokes {
				t.Fatalf("after a copy outwaited its answer while the store %s, the first copy's grant is live %t", c.store, live)
			}
		}
	})
}
