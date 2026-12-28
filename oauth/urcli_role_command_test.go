//go:build sidecar_pending

package oauth

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The gate is told the route of the one command alone, and of nothing that has a scope of its own or that ur-cli can't run.
func TestUrcliRoleCommandRoute(t *testing.T) {
	registerTestLeaveRoute()
	session.RegisterAdminCommandRoute("POST", "/network/member-invite")
	invite := &sidecar.AdminCommand{Method: "POST", Path: "/network/member-invite", Body: []byte(`{"user_auth":"someone@example.com","role":"member"}`)}
	asks := func(command *sidecar.AdminCommand) *AuthorizationRequest {
		request := newTestUrcliLogin(t, command).request
		request.Scopes = []string{UrcliScopeAll}
		return request
	}
	if route := urcliRoleCommandRoute(asks(invite)); route != "POST /network/member-invite" {
		t.Fatalf("the invitation's route is %q", route)
	}
	for name, command := range map[string]*sidecar.AdminCommand{
		"ur login's key":   testUrcliCommand(),
		"a leaving":        testLeaveCommand(server.NewId(), server.NewId()),
		"no admin command": {Method: "POST", Path: "/network/no-such-command", Body: []byte(`{}`)},
		"another method":   {Method: "GET", Path: "/network/member-invite"},
	} {
		if route := urcliRoleCommandRoute(asks(command)); route != "" {
			t.Errorf("%s has the route %q", name, route)
		}
	}
	for i, alter := range []func(request *AuthorizationRequest){
		func(request *AuthorizationRequest) { request.ClientId = "another-client" },
		func(request *AuthorizationRequest) { request.Scopes = []string{UrcliScopeAuthKeys} },
		func(request *AuthorizationRequest) { request.Scopes = []string{UrcliScopeAll, UrcliScopeAuthKeys} },
		func(request *AuthorizationRequest) { request.AuthorizationDetails = "" },
	} {
		request := asks(invite)
		alter(request)
		if route := urcliRoleCommandRoute(request); route != "" {
			t.Errorf("alteration %d has the route %q", i, route)
		}
	}
	body := testUrcliConsentBody(t, asks(invite))
	if route := UrcliRoleCommandRoute(httptest.NewRequest(http.MethodPost, "/oauth/consent", bytes.NewReader(body))); route != "POST /network/member-invite" {
		t.Fatalf("the consent page's body has the route %q", route)
	}
}
