package oauth

// Against the database and Redis: a person disconnects an application (application.go). What it holds ends, a code's
// exchange or a renewal that runs beside the end gets nothing out, and the mark goes only forwards. A team's rules are
// application_team_db_test.go's.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The person's own sign-in to the network, as the ur.io account page holds it.
func testApplicationSession(ctx context.Context, user *AuthorizingUser, memberId *server.Id) *session.ClientSession {
	return session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId:   user.NetworkId,
		UserId:      user.UserId,
		NetworkName: user.NetworkName,
		MemberId:    memberId,
	})
}

// Approves the client for the user and exchanges the code, as an application does.
func testConnectApplication(t testing.TB, ctx context.Context, client *Client, user *AuthorizingUser, scopes ...string) *TokenResponse {
	t.Helper()
	request := testAuthorizationRequest(client, append([]string{ScopeOfflineAccess, ScopeMcpRead}, scopes...))
	code, err := Authorize(ctx, request, user)
	connect.AssertEqual(t, err, nil)
	response, err := ExchangeCode(ctx, testExchangeArgs(client, request, code))
	connect.AssertEqual(t, err, nil)
	return response
}

func testExchangeArgs(client *Client, request *AuthorizationRequest, code string) *ExchangeCodeArgs {
	return &ExchangeCodeArgs{
		Code:         code,
		ClientId:     client.ClientId,
		RedirectUri:  request.RedirectUri,
		CodeVerifier: testCodeVerifier,
		Resource:     request.Resource,
	}
}

func testRenew(ctx context.Context, client *Client, refreshToken string) (*TokenResponse, error) {
	return Refresh(ctx, &RefreshArgs{RefreshToken: refreshToken, ClientId: client.ClientId})
}

// What the token's application is told at a resource that reads the mark.
func testStands(t testing.TB, ctx context.Context, accessToken string) error {
	t.Helper()
	claims, err := VerifyAccessToken(accessToken, testResource)
	connect.AssertEqual(t, err, nil)
	return CheckApplicationStands(ctx, claims)
}

// Waits until the next whole second: a token says when it was issued to the second.
func testNextSecond() {
	now := time.Now()
	time.Sleep(now.Truncate(time.Second).Add(time.Second + 10*time.Millisecond).Sub(now))
}

// Everything one application holds ends, and nothing of another application, or of the same one in another person's
// hands. It works again only after a new approval.
func TestRevokeApplicationEndsWhatItHolds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		otherClient := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		user, stranger := testAuthorizingUser(t, ctx), testAuthorizingUser(t, ctx)
		held := testConnectApplication(t, ctx, client, user)
		otherHeld := testConnectApplication(t, ctx, otherClient, user)
		strangerHeld := testConnectApplication(t, ctx, client, stranger)
		request := testAuthorizationRequest(client, []string{ScopeMcpRead})
		pendingCode, err := Authorize(ctx, request, user)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testStands(t, ctx, held.AccessToken), nil)

		mine := testApplicationSession(ctx, user, nil)
		listed, err := GetApplications(mine)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, listed.AllMembers, false)
		connect.AssertEqual(t, len(listed.Applications), 2)

		result, err := RevokeApplication(&RevokeApplicationArgs{ClientId: client.ClientId}, mine)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Error == nil, true)
		connect.AssertEqual(t, result.Ended, true)
		// the MCP server reads the mark, and it could start no enclave
		connect.AssertEqual(t, result.Remains == nil, true)

		connect.AssertEqual(t, testStands(t, ctx, held.AccessToken), ErrApplicationEnded)
		_, err = testRenew(ctx, client, held.RefreshToken)
		connect.AssertEqual(t, err != nil, true)
		_, err = ExchangeCode(ctx, testExchangeArgs(client, request, pendingCode))
		connect.AssertEqual(t, err != nil, true)
		connect.AssertEqual(t, ConsentSatisfies(ctx, user.UserId, client.ClientId, []string{ScopeMcpRead}), false)
		listed, err = GetApplications(mine)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(listed.Applications), 1)
		connect.AssertEqual(t, listed.Applications[0].ClientId, otherClient.ClientId)

		// the person's other application, and the same application in a stranger's network
		connect.AssertEqual(t, testStands(t, ctx, otherHeld.AccessToken), nil)
		connect.AssertEqual(t, testStands(t, ctx, strangerHeld.AccessToken), nil)
		_, err = testRenew(ctx, otherClient, otherHeld.RefreshToken)
		connect.AssertEqual(t, err, nil)
		_, err = testRenew(ctx, client, strangerHeld.RefreshToken)
		connect.AssertEqual(t, err, nil)

		// again is safe, and says that nothing was left
		result, err = RevokeApplication(&RevokeApplicationArgs{ClientId: client.ClientId}, mine)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Ended, false)

		testNextSecond()
		again := testConnectApplication(t, ctx, client, user)
		connect.AssertEqual(t, testStands(t, ctx, again.AccessToken), nil)
		connect.AssertEqual(t, testStands(t, ctx, held.AccessToken), ErrApplicationEnded)
		_, err = testRenew(ctx, client, again.RefreshToken)
		connect.AssertEqual(t, err, nil)
	})
}

// Runs the end beside a transaction that holds the application's row, and answers once the end waits for it.
func testEndBeside(t testing.TB, ctx context.Context, client *Client, clientSession *session.ClientSession) (ended chan error) {
	ended = make(chan error, 1)
	go func() {
		server.HandleError(func() {
			_, err := RevokeApplication(&RevokeApplicationArgs{ClientId: client.ClientId}, clientSession)
			ended <- err
		}, func(err error) {
			ended <- err
		})
	}()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		waiting := false
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%oauth_%'
				)`,
			).Scan(&waiting))
		})
		if waiting {
			return
		}
		select {
		case err := <-ended:
			t.Errorf("the end did not wait for the row: %v", err)
			ended <- err
			return
		default:
		}
	}
	t.Error("the end never waited for the row")
	return
}

// A renewal that has passed every check when the end begins still commits its successor. The end waits for it and ends
// the successor too, and the access token the renewal answered is refused.
func TestRevokeApplicationEndsTheRenewalBesideIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		user := testAuthorizingUser(t, ctx)
		held := testConnectApplication(t, ctx, client, user)
		mine := testApplicationSession(ctx, user, nil)

		var ended chan error
		accessToken := ""
		_, successor, err := rotateRefreshToken(ctx, held.RefreshToken, client.ClientId, nil, nil, func(tx server.PgTx, grant *RefreshToken) error {
			if ended == nil {
				ended = testEndBeside(t, ctx, client, mine)
				// signed after the end has read its clock
				testNextSecond()
			}
			response, err := mintTokens(&issueTokensArgs{
				ClientId: grant.ClientId, UserId: grant.UserId, NetworkId: grant.NetworkId, Resource: grant.Resource, Scopes: grant.Scopes, AuthTime: grant.AuthTime,
			}, func() string { return "" })
			if err == nil {
				accessToken = response.AccessToken
			}
			return err
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, <-ended, nil)

		connect.AssertEqual(t, testOpenRefreshTokenCount(t, ctx, client.ClientId), 0)
		_, err = testRenew(ctx, client, successor)
		connect.AssertEqual(t, err != nil, true)
		connect.AssertEqual(t, testStands(t, ctx, accessToken), ErrApplicationEnded)
	})
}

// The same for a code whose exchange has passed every check when the end begins.
func TestRevokeApplicationEndsTheExchangeBesideIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		user := testAuthorizingUser(t, ctx)
		mine := testApplicationSession(ctx, user, nil)
		request := testAuthorizationRequest(client, []string{ScopeOfflineAccess, ScopeMcpRead})
		codeStr, err := Authorize(ctx, request, user)
		connect.AssertEqual(t, err, nil)

		var ended chan error
		var response *TokenResponse
		server.Tx(ctx, func(tx server.PgTx) {
			_, _, err = redeemAuthorizationCodeInTx(ctx, tx, codeStr, client.ClientId, request.RedirectUri, testCodeVerifier, request.Resource, false, func(code *AuthorizationCode) (*server.Id, error) {
				if ended == nil {
					ended = testEndBeside(t, ctx, client, mine)
					testNextSecond()
				}
				var familyId *server.Id
				var err error
				response, familyId, err = issueTokensInTx(ctx, tx, &issueTokensArgs{
					ClientId: code.ClientId, UserId: code.UserId, NetworkId: code.NetworkId, Resource: code.Resource, Scopes: code.Scopes, AuthTime: code.AuthTime, NewRefresh: true,
				})
				return familyId, err
			})
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, <-ended, nil)

		connect.AssertEqual(t, testOpenRefreshTokenCount(t, ctx, client.ClientId), 0)
		_, err = testRenew(ctx, client, response.RefreshToken)
		connect.AssertEqual(t, err != nil, true)
		connect.AssertEqual(t, testStands(t, ctx, response.AccessToken), ErrApplicationEnded)
	})
}

// While Redis does not take the mark the call answers 503, with the renewals ended already, and the same call again
// finishes it. While the mark can't be read, the token is refused for now and not as ended.
func TestRevokeApplicationIsDoneOnlyWithItsMark(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		user := testAuthorizingUser(t, ctx)
		held := testConnectApplication(t, ctx, client, user, ScopeOpenid)
		mine := testApplicationSession(ctx, user, nil)

		// a mark that is no time, which neither the write nor the read can take
		key := model.Testing_OauthApplicationEndKey(user.NetworkId, user.UserId, client.ClientId)
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Set(ctx, key, "broken", time.Minute).Err())
		})
		_, err := RevokeApplication(&RevokeApplicationArgs{ClientId: client.ClientId}, mine)
		if err == nil || !strings.HasPrefix(err.Error(), "503 ") {
			t.Fatalf("the end without its mark answered %v", err)
		}
		_, err = testRenew(ctx, client, held.RefreshToken)
		connect.AssertEqual(t, err != nil, true)
		userinfo := func() *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodGet, "/oauth/userinfo", nil)
			r.Header.Set("Authorization", "Bearer "+held.AccessToken)
			w := httptest.NewRecorder()
			UserinfoHandler(w, r)
			return w
		}
		connect.AssertEqual(t, userinfo().Code, http.StatusServiceUnavailable)

		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, key).Err())
		})
		connect.AssertEqual(t, userinfo().Code, http.StatusOK)
		result, err := RevokeApplication(&RevokeApplicationArgs{ClientId: client.ClientId}, mine)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Ended, false)
		refused := userinfo()
		connect.AssertEqual(t, refused.Code, http.StatusUnauthorized)
		connect.AssertEqual(t, strings.Contains(refused.Header().Get("WWW-Authenticate"), "invalid_token"), true)
	})
}

// What the end does not reach is named: another resource's token until it expires, and an enclave the application
// could start.
func TestRevokeApplicationNamesWhatRemains(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		user := testAuthorizingUser(t, ctx)
		request := testAuthorizationRequest(client, []string{ScopeOfflineAccess, ScopeMcpRead, ScopeMcpEnclave})
		request.Resource = "https://mcp.example.user.example"
		code, err := Authorize(ctx, request, user)
		connect.AssertEqual(t, err, nil)
		_, err = ExchangeCode(ctx, testExchangeArgs(client, request, code))
		connect.AssertEqual(t, err, nil)

		result, err := RevokeApplication(&RevokeApplicationArgs{ClientId: client.ClientId}, testApplicationSession(ctx, user, nil))
		connect.AssertEqual(t, err, nil)
		if result.Remains == nil || len(result.Remains.Resources) != 1 {
			t.Fatalf("the answer names %+v", result.Remains)
		}
		connect.AssertEqual(t, result.Remains.McpEnclave, true)
		connect.AssertEqual(t, result.Remains.Resources[0].Resource, "https://mcp.example.user.example")
		left := time.Until(result.Remains.Resources[0].UntilTime)
		connect.AssertEqual(t, 50*time.Minute < left && left <= time.Hour, true)
	})
}

// Only a person's own network credential lists or ends, and only a client the server knows.
func TestApplicationRoutesTakeOnlyThePerson(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		user, stranger := testAuthorizingUser(t, ctx), testAuthorizingUser(t, ctx)
		client := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		clientId := server.NewId()
		withClient := testApplicationSession(ctx, user, nil)
		withClient.ByJwt.ClientId = &clientId
		withApiKey := testApplicationSession(ctx, user, nil)
		withApiKey.ApiKeyAuthenticated = true
		unsigned := testApplicationSession(ctx, user, nil)
		unsigned.UnsignedIdentity = true
		for _, refused := range []*session.ClientSession{withClient, withApiKey, unsigned} {
			_, err := GetApplications(refused)
			connect.AssertEqual(t, err != nil && strings.HasPrefix(err.Error(), "403 "), true)
			_, err = RevokeApplication(&RevokeApplicationArgs{ClientId: client.ClientId}, refused)
			connect.AssertEqual(t, err != nil && strings.HasPrefix(err.Error(), "403 "), true)
		}
		mine := testApplicationSession(ctx, user, nil)
		_, err := RevokeApplication(&RevokeApplicationArgs{ClientId: client.ClientId, UserId: &stranger.UserId}, mine)
		connect.AssertEqual(t, err != nil && strings.HasPrefix(err.Error(), "403 "), true)
		_, err = RevokeApplication(&RevokeApplicationArgs{}, mine)
		connect.AssertEqual(t, err != nil && strings.HasPrefix(err.Error(), "400 "), true)
		result, err := RevokeApplication(&RevokeApplicationArgs{ClientId: "urn_client_nobody"}, mine)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Error != nil && result.Error.Code == applicationUnknownError, true)
	})
}

// What the list shows can be ended: an application whose registration is gone, but that still holds something here.
func TestRevokeApplicationWithoutItsRegistration(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		client := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		user := testAuthorizingUser(t, ctx)
		held := testConnectApplication(t, ctx, client, user)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM oauth_client WHERE client_id = $1`, client.ClientId))
		})
		mine := testApplicationSession(ctx, user, nil)
		listed, err := GetApplications(mine)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(listed.Applications), 1)
		connect.AssertEqual(t, listed.Applications[0].ClientName, "")

		result, err := RevokeApplication(&RevokeApplicationArgs{ClientId: client.ClientId}, mine)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Error == nil && result.Ended, true)
		connect.AssertEqual(t, testStands(t, ctx, held.AccessToken), ErrApplicationEnded)
		listed, err = GetApplications(mine)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(listed.Applications), 0)
	})
}

// The mark goes only forwards: an end that a task marks late does not bring back what a later one ended.
func TestApplicationsEndMarkGoesOnlyForwards(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		now := server.NowUtc().Truncate(time.Second)
		ended := func(clientId string, issueTime time.Time) bool {
			ended, err := model.OauthApplicationEnded(ctx, networkId, userId, clientId, issueTime)
			connect.AssertEqual(t, err, nil)
			return ended
		}
		connect.AssertEqual(t, ended("a", now), false)
		end := &model.OauthApplicationsEnd{NetworkId: networkId, UserId: userId, ClientId: "a", EndTime: now.Add(500 * time.Millisecond)}
		connect.AssertEqual(t, model.SetOauthApplicationsEndMark(ctx, end), nil)
		connect.AssertEqual(t, ended("a", now), true)
		connect.AssertEqual(t, ended("a", now.Add(time.Second)), false)
		connect.AssertEqual(t, ended("b", now), false)
		connect.AssertEqual(t, model.SetOauthApplicationsEndMark(ctx, &model.OauthApplicationsEnd{NetworkId: networkId, UserId: userId, ClientId: "a", EndTime: now.Add(-time.Minute)}), nil)
		connect.AssertEqual(t, ended("a", now), true)
		// every application of the person in the network, and of nobody else
		connect.AssertEqual(t, model.SetOauthApplicationsEndMark(ctx, &model.OauthApplicationsEnd{NetworkId: networkId, UserId: userId, EndTime: now}), nil)
		connect.AssertEqual(t, ended("b", now), true)
		connect.AssertEqual(t, ended("b", now.Add(time.Second)), false)
		userId = server.NewId()
		connect.AssertEqual(t, ended("b", now), false)
		// one past what it could refuse sets none
		connect.AssertEqual(t, model.SetOauthApplicationsEndMark(ctx, &model.OauthApplicationsEnd{NetworkId: networkId, UserId: userId, EndTime: now.Add(-2 * time.Hour)}), nil)
		connect.AssertEqual(t, ended("b", now.Add(-3*time.Hour)), false)
	})
}
