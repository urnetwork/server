//go:build sidecar_pending

package oauth

// A terminal's sign-in (urcli_sign_in.go): what the role gate's recognizers admit, and what its admin token reaches: one
// scope, one command, five minutes, and only the server says that a team's IdP signed the person in.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The route is controller's, which registers it with a check of the minutes.
func registerTestSignInRoute() {
	session.RegisterAdminCommandRouteWithBodyCheck("POST", urcliSignInPath, func(body []byte) error {
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		return decoder.Decode(&struct {
			Minutes int `json:"minutes"`
		}{})
	})
}

func testSignInCommand() *sidecar.AdminCommand {
	return &sidecar.AdminCommand{Method: "POST", Path: urcliSignInPath, Body: []byte(`{"minutes":15}`)}
}

func newTestUrcliSignIn(t testing.TB, command *sidecar.AdminCommand) *testUrcliLogin {
	t.Helper()
	login := newTestUrcliLogin(t, command)
	login.request.Scopes = []string{UrcliScopeSignIn}
	return login
}

func TestOnlyATerminalsSignInIsRecognizedAsOne(t *testing.T) {
	registerTestSignInRoute()
	if !isUrcliSignInRequest(newTestUrcliSignIn(t, testSignInCommand()).request) {
		t.Fatal("a terminal's sign-in is not recognized")
	}
	for name, command := range map[string]*sidecar.AdminCommand{
		"a field more": {Method: "POST", Path: urcliSignInPath, Body: []byte(`{"minutes":15,"for":"somebody"}`)},
		"an invite":    {Method: "POST", Path: "/network/member-invite", Body: []byte(`{"minutes":15}`)},
	} {
		if isUrcliSignInRequest(newTestUrcliSignIn(t, command).request) {
			t.Errorf("%s is recognized", name)
		}
	}
	for i, alter := range []func(login *testUrcliLogin){
		func(login *testUrcliLogin) { login.request.ClientId = "another-client" },
		func(login *testUrcliLogin) { login.request.Scopes = []string{UrcliScopeAll} },
		func(login *testUrcliLogin) { login.request.Scopes = []string{UrcliScopeSignIn, UrcliScopeAll} },
		func(login *testUrcliLogin) { login.request.Scopes = []string{model.AdminTokenScopeSignInTeam} },
		func(login *testUrcliLogin) { login.request.AuthorizationDetails = "" },
	} {
		login := newTestUrcliSignIn(t, testSignInCommand())
		alter(login)
		if isUrcliSignInRequest(login.request) {
			t.Errorf("alteration %d is recognized", i)
		}
	}
	body := testUrcliConsentBody(t, newTestUrcliSignIn(t, testSignInCommand()).request)
	if !IsUrcliSignInRequest(httptest.NewRequest(http.MethodPost, "/oauth/consent", bytes.NewReader(body))) {
		t.Fatal("the consent page's body is not recognized")
	}
	if isUrcliOwnKeyRequest(newTestUrcliSignIn(t, testSignInCommand()).request) {
		t.Error("a sign-in is recognized as ur login's key")
	}
}

// No request may name the scope that says "through the team's IdP", nor the sign-in under another command's scope.
func TestUrcliAsksTheSignInsScopeForTheSignInAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		installUrcliTest(t)
		registerTestSignInRoute()
		if _, err := ValidateUrcliRequest(newTestUrcliSignIn(t, testSignInCommand()).request); err != nil {
			t.Fatalf("the sign-in: %v", err)
		}
		for _, scope := range []string{UrcliScopeAll, UrcliScopeAuthKeys} {
			wide := newTestUrcliSignIn(t, testSignInCommand())
			wide.request.Scopes = []string{scope}
			if _, err := ValidateUrcliRequest(wide.request); !errors.Is(err, ErrUrcliCommandRefused) {
				t.Errorf("the sign-in under %s: %v", scope, err)
			}
		}
		claimed := newTestUrcliSignIn(t, testSignInCommand())
		claimed.request.Scopes = []string{model.AdminTokenScopeSignInTeam}
		if _, err := ValidateUrcliRequest(claimed.request); err == nil {
			t.Error("a request says itself that a team's IdP signed the person in")
		}
	})
}

// Both grants, approved by the person's own sign-in and by one of the team's IdP: the token says which, reaches the
// person's own permission alone and lives five minutes.
func TestATerminalsSignInTokenSaysHowThePersonSignedIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		installUrcliTest(t)
		registerTestSignInRoute()
		SetDeviceAuthorizationStore(NewRedisDeviceAuthorizationStore(DefaultDeviceGrantSettings()))
		defer SetDeviceAuthorizationStore(nil)
		ctx := context.Background()
		for _, teamIdp := range []bool{false, true} {
			user := newTestUrcliUser(t, ctx)
			user.TeamIdp = teamIdp
			scope := UrcliScopeSignIn
			if teamIdp {
				scope = model.AdminTokenScopeSignInTeam
			}
			check := func(grant string, token string) {
				claims, err := VerifyAdminToken(token)
				if err != nil {
					t.Fatalf("%s: %v", grant, err)
				}
				if claims.Scope != scope {
					t.Errorf("%s, through the IdP %t: the token's scope is %s", grant, teamIdp, claims.Scope)
				}
				if lifetime := claims.ExpiresAt.Sub(claims.IssuedAt.Time); lifetime != 5*time.Minute {
					t.Errorf("%s: the token lives %s", grant, lifetime)
				}
				if since := claims.SignInTime.Sub(user.AuthTime); since < -time.Millisecond || time.Millisecond < since {
					t.Errorf("%s: the token is from a sign-in at %s, not %s", grant, claims.SignInTime, user.AuthTime)
				}
				for _, permission := range []model.RolePermission{
					model.RolePermissionAccount, model.RolePermissionOwner, model.RolePermissionKeys, model.RolePermissionRead,
					model.RolePermissionOwnDevices, model.RolePermissionBilling,
				} {
					if model.ScopesPermit(ParseScope(claims.Scope), permission) {
						t.Errorf("%s: the token opens %s", grant, permission)
					}
				}
			}
			login := newTestUrcliSignIn(t, testSignInCommand())
			code := login.authorize(t, ctx, user)
			response, err := login.exchange(ctx, code, []string{login.tokenProof(code)})
			if err != nil {
				t.Fatal(err)
			}
			check("this computer's browser", response.AccessToken)

			now := server.NowUtc()
			device := startTestDeviceLogin(t, ctx, testSignInCommand(), now)
			if err := device.approve(ctx, user, DefaultDeviceGrantSettings()); err != nil {
				t.Fatal(err)
			}
			response, err = device.poll(ctx, now.Add(time.Minute), device.proof())
			if err != nil {
				t.Fatal(err)
			}
			check("another device", response.AccessToken)
		}
	})
}
