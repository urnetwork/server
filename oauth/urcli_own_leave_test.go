//go:build sidecar_pending

package oauth

// The one command that ends the person's own membership of a team (urcli_own_leave.go): what the role gate's recognizers
// admit, and what the admin token of it reaches: its scope is its own, it names the command and the member, it lives for
// minutes, and no permission but the person's own opens to it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The route is controller's, which registers it as this does: with a check that takes the three fields alone.
func registerTestLeaveRoute() {
	session.RegisterAdminCommandRouteWithBodyCheck("POST", "/network/member-leave", func(body []byte) error {
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		return decoder.Decode(&struct {
			NetworkId   server.Id `json:"network_id"`
			NetworkName string    `json:"network_name"`
			MemberId    server.Id `json:"member_id"`
		}{})
	})
}

func testLeaveCommand(networkId server.Id, memberId server.Id) *sidecar.AdminCommand {
	return &sidecar.AdminCommand{
		Method: "POST",
		Path:   "/network/member-leave",
		Body:   []byte(fmt.Sprintf(`{"network_id":"%s","network_name":"a-team","member_id":"%s"}`, networkId, memberId)),
	}
}

func newTestUrcliLeave(t testing.TB, command *sidecar.AdminCommand) *testUrcliLogin {
	t.Helper()
	login := newTestUrcliLogin(t, command)
	login.request.Scopes = []string{UrcliScopeMemberLeave}
	return login
}

// Only ur-cli, only its scope alone, only this command with its own three fields, and only for the member and the team
// the sign-in names.
func TestUrcliOwnLeaveRequestIsOnlyTheCallersOwn(t *testing.T) {
	registerTestLeaveRoute()
	networkId, memberId := server.NewId(), server.NewId()
	own := testLeaveCommand(networkId, memberId)
	if !isUrcliOwnLeaveRequest(newTestUrcliLeave(t, own).request, networkId, memberId) {
		t.Fatal("the person's own leaving is not recognized")
	}
	for name, command := range map[string]*sidecar.AdminCommand{
		"another member": testLeaveCommand(networkId, server.NewId()),
		"another team":   testLeaveCommand(server.NewId(), memberId),
		"no body":        {Method: "POST", Path: "/network/member-leave"},
		"a field more": {Method: "POST", Path: "/network/member-leave", Body: []byte(fmt.Sprintf(
			`{"network_id":"%s","network_name":"a-team","member_id":"%s","also":"%s"}`, networkId, memberId, server.NewId()))},
		"a removal": {Method: "POST", Path: "/network/member-remove", Body: own.Body},
		"an invite": {Method: "POST", Path: "/network/member-invite", Body: own.Body},
	} {
		if isUrcliOwnLeaveRequest(newTestUrcliLeave(t, command).request, networkId, memberId) {
			t.Errorf("%s is recognized", name)
		}
	}
	for i, alter := range []func(login *testUrcliLogin){
		func(login *testUrcliLogin) { login.request.ClientId = "another-client" },
		func(login *testUrcliLogin) { login.request.Scopes = []string{UrcliScopeAll} },
		func(login *testUrcliLogin) { login.request.Scopes = []string{UrcliScopeMemberLeave, UrcliScopeAll} },
		func(login *testUrcliLogin) { login.request.Scopes = nil },
		func(login *testUrcliLogin) { login.request.AuthorizationDetails = "" },
	} {
		login := newTestUrcliLeave(t, own)
		alter(login)
		if isUrcliOwnLeaveRequest(login.request, networkId, memberId) {
			t.Errorf("alteration %d is recognized", i)
		}
	}
	// it is no way in for ur login's key, nor the other way round
	if isUrcliOwnKeyRequest(newTestUrcliLeave(t, own).request) {
		t.Error("a leaving is recognized as ur login's key")
	}
	if isUrcliOwnLeaveRequest(newTestUrcliLogin(t, testUrcliCommand()).request, networkId, memberId) {
		t.Error("ur login's key is recognized as a leaving")
	}

	body := testUrcliConsentBody(t, newTestUrcliLeave(t, own).request)
	r := httptest.NewRequest(http.MethodPost, "/oauth/consent", bytes.NewReader(body))
	if !IsUrcliOwnLeaveRequest(r, networkId, memberId) {
		t.Fatal("the consent page's body is not recognized")
	}
	if IsUrcliOwnLeaveRequest(httptest.NewRequest(http.MethodPost, "/oauth/consent", bytes.NewReader(body)), networkId, server.NewId()) {
		t.Fatal("the consent page's body is recognized for another member")
	}
}

// The scope and the command name each other: neither is asked with another.
func TestUrcliAsksTheLeavesScopeForTheLeaveAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		installUrcliTest(t)
		registerTestLeaveRoute()
		session.RegisterAdminCommandRoute("POST", "/network/member-remove")
		leave := testLeaveCommand(server.NewId(), server.NewId())
		if _, err := ValidateUrcliRequest(newTestUrcliLeave(t, leave).request); err != nil {
			t.Fatalf("the leaving: %v", err)
		}
		wide := newTestUrcliLeave(t, leave)
		wide.request.Scopes = []string{UrcliScopeAll}
		if _, err := ValidateUrcliRequest(wide.request); !errors.Is(err, ErrUrcliCommandRefused) {
			t.Errorf("the leaving under all: %v", err)
		}
		other := newTestUrcliLeave(t, &sidecar.AdminCommand{Method: "POST", Path: "/network/member-remove", Body: []byte(`{}`)})
		if _, err := ValidateUrcliRequest(other.request); !errors.Is(err, ErrUrcliCommandRefused) {
			t.Errorf("a removal under the leaving's scope: %v", err)
		}
	})
}

// A Member's token of the leaving names that member, that team and that command, lives five minutes, and of all
// permissions opens the person's own alone.
func TestDeviceGrantOfALeaveOpensNothingElse(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		installUrcliTest(t)
		registerTestLeaveRoute()
		SetDeviceAuthorizationStore(NewRedisDeviceAuthorizationStore(DefaultDeviceGrantSettings()))
		defer SetDeviceAuthorizationStore(nil)
		ctx := context.Background()
		teamId, ownerOfRecordId, userId := server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, teamId, "leave-"+strings.ToLower(teamId.String()[24:]), ownerOfRecordId)
		model.Testing_CreateNetwork(ctx, server.NewId(), "person-"+strings.ToLower(userId.String()[24:]), userId)
		var member *model.NetworkMember
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, teamId))
			var err error
			member, err = model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: teamId, UserId: userId, Role: model.NetworkMemberRoleMember})
			server.Raise(err)
		})
		command := testLeaveCommand(teamId, member.MemberId)
		cmd, err := command.Digest()
		if err != nil {
			t.Fatal(err)
		}
		now := server.NowUtc()
		device := startTestDeviceLogin(t, ctx, command, now)
		deviceRequest := func(memberId server.Id) bool {
			body, err := json.Marshal(&DeviceConsentRequest{UserCode: device.response.UserCode})
			if err != nil {
				t.Fatal(err)
			}
			return IsUrcliOwnLeaveDeviceRequest(httptest.NewRequest(http.MethodPost, "/oauth/device_consent", bytes.NewReader(body)), teamId, memberId)
		}
		if !deviceRequest(member.MemberId) || deviceRequest(server.NewId()) {
			t.Error("the device grant's consent is not the named member's alone")
		}
		user := &AuthorizingUser{UserId: userId, NetworkId: teamId, AuthTime: server.NowUtc()}
		if err := device.approve(ctx, user, DefaultDeviceGrantSettings()); err != nil {
			t.Fatal(err)
		}
		response, err := device.poll(ctx, now.Add(time.Minute), device.proof())
		if err != nil {
			t.Fatal(err)
		}
		claims, err := VerifyAdminToken(response.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		if claims.NetworkId != teamId || claims.MemberId != member.MemberId || claims.Cmd != cmd || claims.Scope != UrcliScopeMemberLeave {
			t.Errorf("the token says %+v", claims)
		}
		if lifetime := claims.ExpiresAt.Sub(claims.IssuedAt.Time); lifetime != 5*time.Minute {
			t.Errorf("the token lives %s", lifetime)
		}
		// whatever the role: an Owner's token of it opens no more
		for _, permission := range []model.RolePermission{
			model.RolePermissionAccount, model.RolePermissionOwner, model.RolePermissionMembers, model.RolePermissionPeople,
			model.RolePermissionAdmin, model.RolePermissionDevices, model.RolePermissionPolicy, model.RolePermissionKeys,
			model.RolePermissionOwnedTagKeys, model.RolePermissionOwnDevices, model.RolePermissionBilling,
			model.RolePermissionTeamCharges, model.RolePermissionRead,
		} {
			if model.ScopesPermit(ParseScope(claims.Scope), permission) {
				t.Errorf("the token's scope opens %s", permission)
			}
		}
		if !model.ScopesPermit(ParseScope(claims.Scope), model.RolePermissionSelf) {
			t.Error("the token's scope does not open the leaving itself")
		}
	})
}
