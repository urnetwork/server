package oauth

// An exchange whose answer is lost is sent again by the client, with the code
// and verifier it still holds. The redemption had spent the code, so the
// resend was refused with invalid_grant, and the tokens in the lost answer
// were left live with nobody holding them (code_replay.go). These tests post
// to the token endpoint, so they also run against a server without the
// replay, where each fails; each refusal they check is paired with the
// client's exact resend, which the replay answers.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// An answer with an access token, an id token and a refresh token.
func testCodeExchangeScopes() []string {
	return []string{ScopeOpenid, ScopeOfflineAccess, ScopeMcpRead}
}

// A user and the public client they approved for scopes, and the form of the
// code's exchange as the client posts it.
func testCodeExchangeGrant(t testing.TB, ctx context.Context, scopes []string) (*Client, *AuthorizingUser, url.Values) {
	t.Helper()
	client := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
	user := testAuthorizingUser(t, ctx)
	request := testAuthorizationRequest(client, scopes)
	code, err := Authorize(ctx, request, user)
	connect.AssertEqual(t, err, nil)
	return client, user, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {client.ClientId},
		"redirect_uri":  {request.RedirectUri},
		"code_verifier": {testCodeVerifier},
		"resource":      {testResource},
	}
}

// Posts a code exchange to the token endpoint from remoteAddr, as a client
// does.
func testPostCode(ctx context.Context, form url.Values, remoteAddr string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode())).WithContext(ctx)
	r.RemoteAddr = remoteAddr
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	TokenHandler(w, r)
	return w
}

func testExchangeAnswer(t testing.TB, w *httptest.ResponseRecorder) *TokenResponse {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("the exchange was answered %d: %s", w.Code, w.Body.String())
	}
	response := &TokenResponse{}
	if err := json.Unmarshal(w.Body.Bytes(), response); err != nil {
		t.Fatal(err)
	}
	return response
}

// The client's resend is answered, with the tokens of the exchange's answer.
func requireTestResendAnswered(t testing.TB, w *httptest.ResponseRecorder, first *TokenResponse) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("the client's resend of the exchange was answered %d: %s", w.Code, w.Body.String())
	}
	resent := testExchangeAnswer(t, w)
	connect.AssertEqual(t, resent.AccessToken, first.AccessToken)
	connect.AssertEqual(t, resent.IdToken, first.IdToken)
	connect.AssertEqual(t, resent.RefreshToken, first.RefreshToken)
}

func requireTestInvalidGrant(t testing.TB, w *httptest.ResponseRecorder, presentation string) {
	t.Helper()
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"invalid_grant"`) {
		t.Fatalf("%s was answered %d: %s", presentation, w.Code, w.Body.String())
	}
}

// The refresh tokens issued to the client, used or not.
func testClientRefreshTokenCount(t testing.TB, ctx context.Context, clientId string) int {
	t.Helper()
	count := 0
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM oauth_refresh_token WHERE client_id = $1`,
			clientId,
		).Scan(&count))
	})
	return count
}

// The replay the token endpoint makes for the exchange the form posts from
// remoteAddr.
func testCodeReplayFor(ctx context.Context, form url.Values, remoteAddr string) *codeReplay {
	return newCodeReplay(ctx, &ExchangeCodeArgs{
		Code:          form.Get("code"),
		ClientId:      form.Get("client_id"),
		RedirectUri:   form.Get("redirect_uri"),
		CodeVerifier:  form.Get("code_verifier"),
		Resource:      form.Get("resource"),
		ClientAddress: remoteAddr,
	})
}

// A signer whose key is not the P-256 key ES256 signs with, so every token
// fails to sign. Restored when the test ends.
func installTestUnusableOauthSigner(t testing.TB) {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	config := &oauthConfig{
		Issuer:                "https://oauth.example",
		AuthorizationEndpoint: "https://oauth.example/authorize",
		SignerKeys:            []*signerKeyConfig{{Kid: "unusable", Alg: signerAlgEs256}},
	}
	keys := []*SignerKey{{Kid: "unusable", Alg: signerAlgEs256, PrivateKey: privateKey}}
	previousConfig, previousSignerKeys := Config, signerKeys
	Config = func() *oauthConfig { return config }
	signerKeys = func() []*SignerKey { return keys }
	t.Cleanup(func() {
		Config, signerKeys = previousConfig, previousSignerKeys
	})
}

// The root cause: an exchange resent by its client after its answer was lost
// is answered with that answer, the same access, id and refresh tokens, from
// an address of the same /29, and the resend issues nothing: the grant is the
// one the lost answer holds, and it lives on. Before, the resend was refused
// with invalid_grant, and the lost answer's tokens were left with nobody
// holding them.
func TestCodeExchangeResentAfterALostAnswerGetsItsTokens(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())

		// redeemed; the answer is lost on the way back
		lost := testPostCode(ctx, form, "203.0.113.10:40000")
		// the client's resend: the same request, from its network
		resent := testPostCode(ctx, form, "203.0.113.11:40001")

		lostAnswer := testExchangeAnswer(t, lost)
		connect.AssertEqual(t, lostAnswer.IdToken != "", true)
		connect.AssertEqual(t, lostAnswer.RefreshToken != "", true)
		requireTestResendAnswered(t, resent, lostAnswer)
		connect.AssertEqual(t, testClientRefreshTokenCount(t, ctx, client.ClientId), 1)

		// the grant lives: its refresh token rotates
		testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, lostAnswer.RefreshToken, "", "203.0.113.10:40002"))
	})
}

// A presentation of a redeemed code that differs from the redeeming request
// is not its resend: another verifier, another registered client, another
// redirect uri, the resource named otherwise or not at all, another network,
// or an unknown address. Each is refused with invalid_grant. One that proves
// less than the redeeming request did changes nothing, and the client's exact
// resend after it is still answered; one that proves as much is a second use
// of the code, which revokes its grant (code_reuse_db_test.go), so the resend
// after it is refused too.
func TestCodeExchangeReplayNeedsTheSameRequest(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		otherClient := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		for _, c := range []struct {
			presentation string
			change       func(form url.Values)
			remoteAddr   string
			// the same client, redirect uri and resource, with the verifier
			provesAsMuch bool
		}{
			{
				presentation: "another verifier",
				change:       func(form url.Values) { form.Set("code_verifier", "other-verifier-other-verifier-other-verifier") },
				remoteAddr:   "203.0.113.10:40001",
			},
			{
				presentation: "another registered client",
				change:       func(form url.Values) { form.Set("client_id", otherClient.ClientId) },
				remoteAddr:   "203.0.113.10:40001",
			},
			{
				presentation: "another redirect uri",
				change:       func(form url.Values) { form.Set("redirect_uri", "https://client.example/other-callback") },
				remoteAddr:   "203.0.113.10:40001",
			},
			{
				presentation: "the resource named otherwise",
				change:       func(form url.Values) { form.Set("resource", testResource+"/") },
				remoteAddr:   "203.0.113.10:40001",
				provesAsMuch: true,
			},
			{
				presentation: "no resource",
				change:       func(form url.Values) { form.Del("resource") },
				remoteAddr:   "203.0.113.10:40001",
				provesAsMuch: true,
			},
			{
				presentation: "another ipv4 network",
				change:       func(form url.Values) {},
				remoteAddr:   "203.0.113.20:40001",
				provesAsMuch: true,
			},
			{
				presentation: "an ipv6 network",
				change:       func(form url.Values) {},
				remoteAddr:   "[2001:db8::10]:40001",
				provesAsMuch: true,
			},
			{
				presentation: "an unknown address",
				change:       func(form url.Values) {},
				remoteAddr:   "unknown",
				provesAsMuch: true,
			},
		} {
			_, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())
			first := testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))

			other := maps.Clone(form)
			c.change(other)
			requireTestInvalidGrant(t, testPostCode(ctx, other, c.remoteAddr), "a presentation with "+c.presentation)

			resent := testPostCode(ctx, form, "203.0.113.10:40002")
			if c.provesAsMuch {
				requireTestInvalidGrant(t, resent, "the client's resend after a presentation with "+c.presentation)
			} else {
				requireTestResendAnswered(t, resent, first)
			}
		}
	})
}

// The replay ends with its window: a resend after it is refused, as before.
// The same resend within the window was answered.
func TestCodeExchangeReplayEndsWithItsWindow(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		_, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())
		first := testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))
		requireTestResendAnswered(t, testPostCode(ctx, form, "203.0.113.10:40001"), first)

		// the redemption is now a window old
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE oauth_authorization_code SET redeem_time = redeem_time - $2 * interval '1 second' WHERE code_hash = $1`,
				tokenHash(form.Get("code")),
				DefaultCodeReplaySettings().ReplayWindow.Seconds(),
			))
		})

		requireTestInvalidGrant(t, testPostCode(ctx, form, "203.0.113.10:40002"), "a resend past the window")
	})
}

// Two copies of one exchange sent at once both get the one answer: the copy
// that redeems the code issues the tokens, and the other, which finds the code
// redeemed before the answer is kept, waits for it and gets it. One grant is
// issued. Before, the second copy was refused with invalid_grant. The copy
// that redeems is held after its commit until the other finds the answer not
// kept yet, so the order is fixed whichever copy redeems.
func TestCodeExchangeCopiesSentTogetherGetOneAnswer(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())
		settings := DefaultCodeReplaySettings()
		// bounds, not timings: the copy that redeems is released when the
		// other waits
		settings.PendingWaitTimeout = time.Minute

		releaseC := make(chan struct{})
		release := sync.OnceFunc(func() { close(releaseC) })
		defer release()
		copyCtx := Testing_WithCodeReplay(ctx, settings, release, func() {
			select {
			case <-releaseC:
			case <-time.After(time.Minute):
			}
		})
		answers := make(chan *httptest.ResponseRecorder, 2)
		for _, remoteAddr := range []string{"203.0.113.10:40000", "203.0.113.10:40001"} {
			go func() {
				answers <- testPostCode(copyCtx, form, remoteAddr)
			}()
		}
		one, other := <-answers, <-answers

		for _, w := range []*httptest.ResponseRecorder{one, other} {
			if w.Code != http.StatusOK {
				t.Fatalf("a copy of the exchange was answered %d: %s", w.Code, w.Body.String())
			}
		}
		requireTestResendAnswered(t, other, testExchangeAnswer(t, one))
		connect.AssertEqual(t, testClientRefreshTokenCount(t, ctx, client.ClientId), 1)
	})
}

// Once the grant has moved past the answer, the code is never answered again:
// the client has used its refresh token, so it holds the answer, or revoked
// it, or a credential rotation has ended the grant, with a refresh token or
// without one. The same resend before was answered.
func TestCodeExchangeReplayEndsWithTheGrant(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		for _, c := range []struct {
			after  string
			scopes []string
			end    func(client *Client, user *AuthorizingUser, answer *TokenResponse)
		}{
			{
				after:  "its refresh token was used",
				scopes: testCodeExchangeScopes(),
				end: func(client *Client, user *AuthorizingUser, answer *TokenResponse) {
					testRefreshAnswer(t, testPostRefresh(ctx, client.ClientId, answer.RefreshToken, "", "203.0.113.10:40003"))
				},
			},
			{
				after:  "its refresh token was revoked",
				scopes: testCodeExchangeScopes(),
				end: func(client *Client, user *AuthorizingUser, answer *TokenResponse) {
					RevokeRefreshToken(ctx, answer.RefreshToken)
				},
			},
			{
				after:  "a credential rotation",
				scopes: testCodeExchangeScopes(),
				end: func(client *Client, user *AuthorizingUser, answer *TokenResponse) {
					testMoveCredentialCutoff(t, ctx, user.UserId, server.NowUtc().Add(time.Second))
				},
			},
			{
				after:  "a credential rotation, of a grant without a refresh token",
				scopes: []string{ScopeOpenid, ScopeMcpRead},
				end: func(client *Client, user *AuthorizingUser, answer *TokenResponse) {
					testMoveCredentialCutoff(t, ctx, user.UserId, server.NowUtc().Add(time.Second))
				},
			},
		} {
			client, user, form := testCodeExchangeGrant(t, ctx, c.scopes)
			first := testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))
			requireTestResendAnswered(t, testPostCode(ctx, form, "203.0.113.10:40001"), first)

			c.end(client, user, first)
			requireTestInvalidGrant(t, testPostCode(ctx, form, "203.0.113.10:40002"), "a resend after "+c.after)
		}
	})
}

// The kept answer holds no code, verifier or token in the clear, lives no
// longer than the window, and opens only for the redeeming request: not with
// the code alone, nor with another verifier, nor from another network.
func TestCodeExchangeReplayKeepsNoSecretInTheClear(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		_, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())
		first := testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))

		replay := testCodeReplayFor(ctx, form, "203.0.113.10:40001")
		var (
			kept []byte
			ttl  time.Duration
		)
		server.Redis(ctx, func(r server.RedisClient) {
			var err error
			kept, err = r.Get(ctx, replay.redisKey()).Bytes()
			if errors.Is(err, redis.Nil) {
				kept = nil
				return
			}
			server.Raise(err)
			ttl, err = r.TTL(ctx, replay.redisKey()).Result()
			server.Raise(err)
		})
		if kept == nil {
			t.Fatal("no answer was kept for the exchange's resend")
		}
		for _, secret := range []string{form.Get("code"), testCodeVerifier, first.AccessToken, first.IdToken, first.RefreshToken} {
			if strings.Contains(string(kept), secret) {
				t.Fatal("the kept answer holds a secret in the clear")
			}
		}
		if ttl <= 0 || DefaultCodeReplaySettings().ReplayWindow < ttl {
			t.Fatalf("the kept answer lives %s", ttl)
		}
		answer, _, err := replay.read(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, answer != nil, true)

		withoutVerifier := maps.Clone(form)
		withoutVerifier.Del("code_verifier")
		withOtherVerifier := maps.Clone(form)
		withOtherVerifier.Set("code_verifier", "other-verifier-other-verifier-other-verifier")
		for _, other := range []*codeReplay{
			testCodeReplayFor(ctx, withoutVerifier, "203.0.113.10:40001"),
			testCodeReplayFor(ctx, withOtherVerifier, "203.0.113.10:40001"),
			testCodeReplayFor(ctx, form, "203.0.113.20:40001"),
		} {
			connect.AssertEqual(t, other.redisKey(), replay.redisKey())
			answer, kept, err := other.read(ctx)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, answer == nil, true)
			connect.AssertEqual(t, kept, true)
		}
	})
}

// A code minted without a pkce challenge, which only a confidential client
// gets, has no verifier to bind its answer to: its resend is refused, as
// before, whether or not the client sends a verifier anyway. The same
// client's code minted with a challenge is answered.
func TestCodeExchangeWithoutPkceIsNeverReplayed(t *testing.T) {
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
		authorize := func(codeChallenge string) url.Values {
			request := &AuthorizationRequest{
				ClientId:      client.ClientId,
				RedirectUri:   testZapierRedirectUri,
				ResponseType:  "code",
				Scopes:        testCodeExchangeScopes(),
				CodeChallenge: codeChallenge,
				Resource:      testResource,
			}
			if codeChallenge != "" {
				request.CodeChallengeMethod = PkceMethodS256
			}
			code, err := Authorize(ctx, request, user)
			connect.AssertEqual(t, err, nil)
			return url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"client_id":     {client.ClientId},
				"client_secret": {secret},
				"redirect_uri":  {testZapierRedirectUri},
				"resource":      {testResource},
			}
		}

		form := authorize(testCodeChallenge())
		form.Set("code_verifier", testCodeVerifier)
		first := testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))
		requireTestResendAnswered(t, testPostCode(ctx, form, "203.0.113.10:40001"), first)

		for _, codeVerifier := range []string{"", testCodeVerifier} {
			form := authorize("")
			if codeVerifier != "" {
				form.Set("code_verifier", codeVerifier)
			}
			testExchangeAnswer(t, testPostCode(ctx, form, "203.0.113.10:40000"))
			requireTestInvalidGrant(t, testPostCode(ctx, form, "203.0.113.10:40001"), "the resend of an exchange of a code without pkce")
		}
	})
}

// A client that gives up on its exchange once the redemption has committed,
// and hangs up, finds the answer when it resends: the answer is kept on a
// context its request's end does not cancel. Before, the resend was refused.
func TestCodeExchangeAnswerOutlivesItsCanceledRequest(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		_, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())

		requestCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		// the client hangs up after the commit, before the answer is kept
		lost := testPostCode(Testing_WithCodeReplay(requestCtx, nil, nil, cancel), form, "203.0.113.10:40000")
		resent := testPostCode(ctx, form, "203.0.113.10:40001")

		requireTestResendAnswered(t, resent, testExchangeAnswer(t, lost))
		connect.AssertEqual(t, errors.Is(requestCtx.Err(), context.Canceled), true)
	})
}

// An exchange that fails to issue its tokens leaves its code redeemable, and
// the client's retry is answered: the tokens are issued in the transaction
// that redeems the code, so the code is spent with its grant or not at all.
// Before, the code was spent before the tokens were issued, and the retry was
// refused with invalid_grant.
func TestCodeExchangeThatFailsToIssueLeavesItsCodeRedeemable(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client, _, form := testCodeExchangeGrant(t, ctx, testCodeExchangeScopes())

		installTestUnusableOauthSigner(t)
		failed := testPostCode(ctx, form, "203.0.113.10:40000")
		connect.AssertEqual(t, failed.Code, http.StatusInternalServerError)
		connect.AssertEqual(t, testClientRefreshTokenCount(t, ctx, client.ClientId), 0)

		installTestOauthSigner(t)
		retried := testPostCode(ctx, form, "203.0.113.10:40001")
		if retried.Code != http.StatusOK {
			t.Fatalf("the retry of an exchange that failed to issue was answered %d: %s", retried.Code, retried.Body.String())
		}
		testExchangeAnswer(t, retried)
		connect.AssertEqual(t, testClientRefreshTokenCount(t, ctx, client.ClientId), 1)
	})
}
