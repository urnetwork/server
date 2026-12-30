package api

// A session store that cannot register a session, end to end through the
// router: every route that starts a session, registers the caller's again, or
// ends credentials in its transaction answers 503 with a retry hint, stores
// nothing of the request, and serves the same request once the store answers.
// The routes that raise in their transaction answered 500.

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

type sessionUnavailableRequest struct {
	name          string
	path          string
	authorization string
	body          any
}

// requireSessionUnavailable serves each request while the store is
// unavailable, then again once it answers. It reports a wrong answer and goes
// on to the next request.
func requireSessionUnavailable(t testing.TB, fixture *routeAccessDbFixture, unavailable func() (restore func()), requests []sessionUnavailableRequest) {
	t.Helper()
	// what the routes write, for the fixture's network and user. The proxies
	// are counted without their client's row, which a rollback removes.
	stored := func() (counts string) {
		server.Db(fixture.ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				fixture.ctx,
				`
					SELECT concat_ws(' ',
						'clients', (SELECT count(*) FROM network_client WHERE network_id = $1),
						'devices', (SELECT count(*) FROM device WHERE network_id = $1),
						'registrations', (SELECT count(*) FROM network_client_registration WHERE network_id = $1),
						'proxies', (SELECT count(*) FROM proxy_client),
						'adoptions', (SELECT count(*) FROM device_adopt WHERE owner_network_id = $1 AND confirmed),
						'codes', (SELECT count(*) FROM auth_code WHERE network_id = $1),
						'uses', (SELECT coalesce(sum(remaining_uses), 0) FROM auth_code WHERE network_id = $1),
						'verified', (SELECT count(*) FROM user_auth_verify WHERE user_id = $2 AND used),
						'providers', (SELECT count(*) FROM network_user_auth_sso WHERE user_id = $2),
						'active', (SELECT count(*) FROM network_client WHERE network_id = $1 AND active),
						'resets', (SELECT count(*) FROM user_auth_reset WHERE user_id = $2 AND used),
						'credentials', (SELECT credential_change_time FROM network_user WHERE user_id = $2),
						'removal slots', (SELECT count(*) FROM bulk_client_removal_quota WHERE network_id = $1)
					)
				`,
				fixture.networkId,
				fixture.userId,
			).Scan(&counts))
		})
		return
	}
	serve := func(request sessionUnavailableRequest) *httptest.ResponseRecorder {
		return fixture.serve(http.MethodPost, request.path, request.authorization, request.body)
	}

	for _, request := range requests {
		before := stored()
		restore := unavailable()
		w := serve(request)
		restore()
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "1" {
			t.Errorf("%s: answered %d with Retry-After %q, want 503 and 1: %s", request.name, w.Code, w.Header().Get("Retry-After"), w.Body.String())
		}
		if after := stored(); after != before {
			t.Errorf("%s: the unavailable request left %q, want %q", request.name, after, before)
		}

		w = serve(request)
		var answer struct {
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &answer); w.Code != http.StatusOK || err != nil || 0 < len(answer.Error) {
			t.Errorf("%s: the same request, once the store answers, is answered %d: %s", request.name, w.Code, w.Body.String())
		}
	}
}

// A clock disagreement past its bound keeps every session from being
// registered, a fresh one included, which a silent Redis leaves untagged.
func TestMintRoutesAnswerAnUnavailableSessionStoreWith503(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		defer model.Testing_SetEnforceFeatures(false)()
		defer model.Testing_LiftProxyClientLimits()()
		providerKey, err := rsa.GenerateKey(rand.Reader, 2048)
		server.Raise(err)
		defer session.Testing_SetSsoJwkKeys([]any{&providerKey.PublicKey})()
		defer session.Testing_SetSsoClientIds([]string{"synthetic-google-client"})()

		ctx := t.Context()
		fixture := newAgentKeyDbFixture(t, ctx, agentKeyDbTestCaps())
		signedIn, err := session.MintNetworkSession(ctx, session.NewByJwt(fixture.networkId, fixture.userId, "signed-in", false, false), "password")
		server.Raise(err)

		client := map[string]any{"description": "unavailable", "device_spec": "unavailable"}
		proxy := &model.AuthNetworkClientArgs{
			Description: "unavailable",
			DeviceSpec:  "unavailable",
			ProxyConfig: &model.ProxyConfig{InitialDeviceState: &model.ExtendedProxyDeviceState{
				ProxyDeviceState: model.ProxyDeviceState{
					Location: &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}},
				},
			}},
		}

		var adopt model.DeviceCreateAdoptCodeResult
		fixture.call(t, http.MethodPost, "/device/create-adopt-code", "", map[string]any{"device_name": "unavailable", "device_spec": "unavailable"}, http.StatusOK, &adopt)
		fixture.call(t, http.MethodPost, "/device/add", fixture.root(), map[string]any{"code": adopt.AdoptCode}, http.StatusOK, nil)
		var adoptStatus model.DeviceAdoptStatusResult
		fixture.call(t, http.MethodPost, "/device/adopt-status", "", map[string]any{"adopt_code": adopt.AdoptCode, "adopt_secret": adopt.AdoptSecret}, http.StatusOK, &adoptStatus)

		var code model.AuthCodeCreateResult
		fixture.call(t, http.MethodPost, "/auth/code-create", fixture.root(), map[string]any{"uses": 1}, http.StatusOK, &code)

		// a verify code as the send stores one, without the send's own limits
		verifyCode := func() string {
			id := strings.ReplaceAll(server.NewId().String(), "-", "")
			code := strings.ToLower(id[len(id)-10:])
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO user_auth_verify (user_auth_verify_id, user_id, verify_code) VALUES ($1, $2, $3)`, server.NewId(), fixture.userId, code))
			})
			return code
		}

		// the provider proves the email the account signs in with, and is
		// linked to the account by the sign-in
		providerToken, err := gojwt.NewWithClaims(gojwt.SigningMethodRS256, gojwt.MapClaims{
			"iss":            "https://accounts.google.com",
			"aud":            "synthetic-google-client",
			"sub":            "subject-" + fixture.userId.String(),
			"email":          fixture.userAuth,
			"email_verified": true,
			"iat":            time.Now().Add(-time.Minute).Unix(),
			"exp":            time.Now().Add(time.Hour).Unix(),
		}).SignedString(providerKey)
		server.Raise(err)

		requireSessionUnavailable(t, fixture.routeAccessDbFixture, func() func() {
			return session.Testing_ShiftSessionClock(2 * session.SessionClockDisagreementLimit)
		}, []sessionUnavailableRequest{
			{"a client of a sign-in", "/network/auth-client", "Bearer " + signedIn, client},
			{"a client of an API key", "/network/auth-client", fixture.key(), client},
			{"a client of an agent key", "/network/auth-client", fixture.agent(), client},
			{"a hosted proxy", "/network/auth-client", "Bearer " + signedIn, proxy},
			{"a client registration", "/network/register-client-v1", fixture.key(), &model.RegisterNetworkClientArgs{
				Schema: model.NetworkClientRegistrationSchema, RegistrationId: strings.Repeat("56", 32), ScopeSha256: strings.Repeat("78", 32), Description: "unavailable", DeviceSpec: "unavailable",
			}},
			{"an adopted device", "/device/confirm-adopt", "", map[string]any{"adopt_code": adopt.AdoptCode, "adopt_secret": adopt.AdoptSecret, "associated_network_name": adoptStatus.AssociatedNetworkName}},
			{"a password sign-in", "/auth/login-with-password", "", map[string]any{"user_auth": fixture.userAuth, "password": "password"}},
			{"a provider sign-in", "/auth/login", "", map[string]any{"auth_jwt": providerToken, "auth_jwt_type": "google"}},
			{"an auth code", "/auth/code-create", "Bearer " + signedIn, map[string]any{"uses": 1}},
			{"a code sign-in", "/auth/code-login", "", map[string]any{"auth_code": code.AuthCode, "request_id": server.NewId()}},
			{"a signed-out verify", "/auth/verify", "", map[string]any{"user_auth": fixture.userAuth, "verify_code": verifyCode()}},
			{"a signed-in verify", "/auth/verify", "Bearer " + signedIn, map[string]any{"user_auth": fixture.userAuth, "verify_code": verifyCode()}},
		})
	})
}

// The registrations with no fallback while Redis itself does not answer: a
// client whose presented token is past its expiry, an API key's client
// reissued on its own session, and an auth code, which derives from the
// caller's session.
func TestSessionRoutesAnswer503WhileRedisDialsTimeOut(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		defer session.Testing_SetRejectExpired(false)()
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		signedIn, err := session.MintNetworkSession(ctx, session.NewByJwt(fixture.networkId, fixture.userId, "signed-in", false, false), "password")
		server.Raise(err)
		expired, err := session.ParseByJwt(ctx, signedIn)
		server.Raise(err)
		expired.ExpiresAt = gojwt.NewNumericDate(server.NowUtc().Add(-time.Minute))
		keyClientId, _ := fixture.mintClient(t, fixture.key(), nil)

		requireSessionUnavailable(t, fixture, func() func() {
			_, pop := server.Testing_StallAuthRedisDials(48)
			return pop
		}, []sessionUnavailableRequest{
			{"a client of an expired sign-in", "/network/auth-client", "Bearer " + expired.Testing_Sign(), map[string]any{"description": "silent", "device_spec": "silent"}},
			{"an API key's client reissued", "/network/auth-client", fixture.key(), map[string]any{"client_id": keyClientId, "description": "silent", "device_spec": "silent"}},
			{"an auth code", "/auth/code-create", "Bearer " + signedIn, map[string]any{"uses": 1}},
		})
	})
}

// The routes that end credentials write the store before they commit: with
// Redis silent nothing is removed or reset, and the same request, with the
// same reset code, does it once Redis answers.
func TestCredentialEndingRoutesAnswer503WhileRedisDialsTimeOut(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		clientId, _ := fixture.mintClient(t, fixture.root(), nil)
		bulkClientId, _ := fixture.mintClient(t, fixture.root(), nil)
		ownClientId, ownToken := fixture.mintClient(t, fixture.root(), nil)
		clientSession := session.Testing_CreateClientSession(ctx, nil)
		defer clientSession.Cancel()
		reset, err := model.AuthPasswordResetCreateCode(model.AuthPasswordResetCreateCodeArgs{UserAuth: fixture.userAuth}, clientSession)
		server.Raise(err)

		requireSessionUnavailable(t, fixture, func() func() {
			_, pop := server.Testing_StallAuthRedisDials(48)
			return pop
		}, []sessionUnavailableRequest{
			{"a client removal", "/network/remove-client", fixture.root(), map[string]any{"client_id": clientId}},
			{"a bulk client removal", "/network/remove-clients", fixture.root(), map[string]any{"client_ids": []server.Id{bulkClientId}}},
			{"a client's own removal", "/network/remove-client", "Bearer " + ownToken, map[string]any{"client_id": ownClientId}},
			// last: it ends the network's credentials
			{"a password reset", "/auth/password-set", "", map[string]any{"reset_code": *reset.ResetCode, "password": "synthetic-password"}},
		})
		if active := sessionCapRouteCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1 AND active`, fixture.networkId); active != 0 {
			t.Errorf("the repeated removals left %d clients active, want 0", active)
		}
	})
}

// Signing out the other sessions is journaled before the store is written, so
// it can be unfinished when it is answered 503. The answer names the
// operation, and the same request finishes it.
func TestSignOutOfOtherSessionsFinishesAfterAnUnavailableStore(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		mint := func() string {
			signed, err := session.MintNetworkSession(ctx, session.NewByJwt(fixture.networkId, fixture.userId, "signed-in", false, false), "password")
			server.Raise(err)
			return "Bearer " + signed
		}
		kept, other := mint(), mint()
		operationId := server.NewId()
		signOutOthers := func() (*httptest.ResponseRecorder, *session.SessionOperationResult) {
			w := fixture.serve(http.MethodPost, "/network/revoke-other-sessions", kept, map[string]any{"operation_id": operationId})
			var result session.SessionOperationResult
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.OperationId != operationId {
				t.Fatalf("the sign-out answered %d without its operation: %s", w.Code, w.Body.String())
			}
			return w, &result
		}

		_, pop := server.Testing_StallAuthRedisDials(48)
		w, _ := signOutOthers()
		pop()
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "1" {
			t.Errorf("answered %d with Retry-After %q, want 503 and 1: %s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
		}

		w, result := signOutOthers()
		if w.Code != http.StatusOK || result.RevokedCount != 1 {
			t.Fatalf("the same request, once Redis answers, is answered %d: %s", w.Code, w.Body.String())
		}
		for _, c := range []struct {
			name          string
			authorization string
			status        int
		}{
			{"the kept session", kept, http.StatusOK},
			{"the other session", other, http.StatusUnauthorized},
		} {
			if w := fixture.serve(http.MethodGet, "/network/clients", c.authorization, nil); w.Code != c.status {
				t.Errorf("%s: answered %d, want %d: %s", c.name, w.Code, c.status, w.Body.String())
			}
		}
	})
}
