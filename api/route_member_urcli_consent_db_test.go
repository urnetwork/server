//go:build sidecar_pending

package api

// `ur login` for a team Member at the role gate (§7.5's Member: own devices; §5.6, §7.8), on Postgres with MG6 and the
// device grant's store on Redis. The consent page's four routes ask the keys permission, which a Member lacks, and admit
// it only to `ur login`'s one command, a single-use key for its own devices; each route's handler is replaced, since
// the gate alone decides here (oauth's own tests run the grant and the token).

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// A team Member's signed-in credential reaches POST /oauth/consent and POST /oauth/authorize for `ur login`'s command,
// and POST /oauth/device_consent and POST /oauth/device_approve for a waiting device authorization of it; it is refused
// 403 RolePermissionRefused, the handler never reached, for an all command such as an invite, for the key command under
// the all scope, and for a device authorization of the invite. An Admin, who holds the keys permission, reaches the
// invite's consent as before. The acceptance of an invitation is the person's own act, so a Member's own sign-in reaches
// its consent too (DESIGN §7.5), and one that the team's IdP gave does not.
func TestTeamMemberConsentsToUrLoginsOwnKeyAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Setenv("WARP_DOMAIN", "urcli-gate.example")
		defer oauth.Testing_SetIssuer("https://auth.urcli-gate.example")()
		apiOrigin, err := session.DpopApiOrigin()
		if err != nil {
			t.Fatal(err)
		}
		teamId, ownerOfRecordId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, teamId, "team-"+teamId.String(), ownerOfRecordId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, teamId))
		})
		tokenOf := func(role model.NetworkMemberRole, teamSso bool) string {
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, server.NewId(), "member-"+userId.String(), userId)
			server.Tx(ctx, func(tx server.PgTx) {
				_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: teamId, UserId: userId, Role: role})
				server.Raise(err)
			})
			signIn := model.ResolveNetworkSignIn(ctx, userId, teamId, server.NowUtc())
			if signIn == nil || signIn.MemberId == nil {
				t.Fatalf("no sign-in for the %s", role)
			}
			byJwt := model.NewNetworkSignInByJwt(signIn, false)
			byJwt.TeamSso = teamSso
			return byJwt.Testing_Sign()
		}
		memberToken := tokenOf(model.NetworkMemberRoleMember, false)
		memberSsoToken := tokenOf(model.NetworkMemberRoleMember, true)
		adminToken := tokenOf(model.NetworkMemberRoleAdmin, false)

		publicKey, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		jkt := session.DpopKeyThumbprint(publicKey)
		detailsOf := func(command *sidecar.AdminCommand) string {
			consentCode, err := sidecar.NewAdminConsentCode(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			details, err := sidecar.FormatAdminCommandDetails(command, consentCode)
			if err != nil {
				t.Fatal(err)
			}
			return details
		}
		ownKey := &sidecar.AdminCommand{Method: "POST", Path: "/network/auth-keys", Body: []byte(`{"duration_seconds":300,"max_uses":1}`)}
		invite := &sidecar.AdminCommand{Method: "POST", Path: "/network/member-invite", Body: []byte(`{"email":"invitee@example.com","role":"admin","expire_days":7}`)}
		consentBody := func(command *sidecar.AdminCommand, scope string) string {
			body, err := json.Marshal(&oauth.ConsentRequest{
				ClientId:             oauth.UrcliClientId,
				RedirectUri:          "http://127.0.0.1:49152/callback",
				ResponseType:         "code",
				Scope:                scope,
				State:                "synthetic-state",
				CodeChallenge:        "synthetic-challenge",
				CodeChallengeMethod:  oauth.PkceMethodS256,
				Resource:             apiOrigin,
				DpopJkt:              jkt,
				AuthorizationDetails: detailsOf(command),
			})
			if err != nil {
				t.Fatal(err)
			}
			return string(body)
		}

		defer oauth.SetDeviceAuthorizationStore(nil)
		oauth.SetDeviceAuthorizationStore(oauth.NewRedisDeviceAuthorizationStore(oauth.DefaultDeviceGrantSettings()))
		userCodeOf := func(command *sidecar.AdminCommand, scope string) string {
			response, err := oauth.AuthorizeDevice(ctx, &oauth.DeviceAuthorizationArgs{
				ClientId:             oauth.UrcliClientId,
				Scopes:               []string{scope},
				Resource:             apiOrigin,
				DpopJkt:              jkt,
				AuthorizationDetails: detailsOf(command),
			})
			if err != nil {
				t.Fatal(err)
			}
			return response.UserCode
		}
		deviceBody := func(userCode string) string {
			body, err := json.Marshal(&oauth.DeviceConsentRequest{UserCode: userCode, ConsentReceipt: "synthetic-receipt", Approve: true})
			if err != nil {
				t.Fatal(err)
			}
			return string(body)
		}
		// a terminal's sign-in, which every role may allow (oauth/urcli_sign_in.go)
		signIn := &sidecar.AdminCommand{Method: "POST", Path: "/auth/terminal-sign-in", Body: []byte(`{"minutes":15}`)}
		signInUserCode := userCodeOf(signIn, oauth.UrcliScopeSignIn)
		ownKeyUserCode := userCodeOf(ownKey, oauth.UrcliScopeAuthKeys)
		inviteUserCode := userCodeOf(invite, oauth.UrcliScopeAll)
		// what ur login --invite runs, for the invitation that the person was sent
		accept := &sidecar.AdminCommand{Method: "POST", Path: "/network/member-invite-accept",
			Body: []byte(fmt.Sprintf(`{"bearer_sha256":%q,"invite_id":%q}`, strings.Repeat("5a", 32), server.NewId()))}
		acceptUserCode := userCodeOf(accept, oauth.UrcliScopeAll)

		serve := func(routeKey string, token string, body string) (bool, *httptest.ResponseRecorder) {
			reached := false
			route := testRoleGatedRoute(t, routeKey, &reached)
			method, path, _ := strings.Cut(routeKey, " ")
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.RemoteAddr = "198.51.100.45:4000"
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			routerCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			router.NewRouter(routerCtx, []*router.Route{route}).ServeHTTP(w, r)
			return reached, w
		}
		cases := []struct {
			name     string
			routeKey string
			token    string
			body     string
			reached  bool
		}{
			{"the Member's consent to ur login", "POST /oauth/consent", memberToken, consentBody(ownKey, oauth.UrcliScopeAuthKeys), true},
			{"the Member's authorization of ur login", "POST /oauth/authorize", memberToken, consentBody(ownKey, oauth.UrcliScopeAuthKeys), true},
			{"the Member's device consent to ur login", "POST /oauth/device_consent", memberToken, deviceBody(ownKeyUserCode), true},
			{"the Member's device approval of ur login", "POST /oauth/device_approve", memberToken, deviceBody(ownKeyUserCode), true},
			{"the Member's consent to a terminal's sign-in", "POST /oauth/consent", memberToken, consentBody(signIn, oauth.UrcliScopeSignIn), true},
			{"the Member's authorization of a terminal's sign-in", "POST /oauth/authorize", memberToken, consentBody(signIn, oauth.UrcliScopeSignIn), true},
			{"the Member's device consent to a terminal's sign-in", "POST /oauth/device_consent", memberToken, deviceBody(signInUserCode), true},
			{"the Member's device approval of a terminal's sign-in", "POST /oauth/device_approve", memberToken, deviceBody(signInUserCode), true},
			{"the Member's consent to a terminal's sign-in under all", "POST /oauth/consent", memberToken, consentBody(signIn, oauth.UrcliScopeAll), false},
			{"the Member's consent to an invite", "POST /oauth/consent", memberToken, consentBody(invite, oauth.UrcliScopeAll), false},
			{"the Member's authorization of an invite", "POST /oauth/authorize", memberToken, consentBody(invite, oauth.UrcliScopeAll), false},
			{"the Member's consent to the key under all", "POST /oauth/consent", memberToken, consentBody(ownKey, oauth.UrcliScopeAll), false},
			{"the Member's device consent to an invite", "POST /oauth/device_consent", memberToken, deviceBody(inviteUserCode), false},
			{"the Member's device approval of an invite", "POST /oauth/device_approve", memberToken, deviceBody(inviteUserCode), false},
			{"the Admin's consent to an invite", "POST /oauth/consent", adminToken, consentBody(invite, oauth.UrcliScopeAll), true},
			{"the Member's consent to accept an invitation", "POST /oauth/consent", memberToken, consentBody(accept, oauth.UrcliScopeAll), true},
			{"the Member's authorization to accept an invitation", "POST /oauth/authorize", memberToken, consentBody(accept, oauth.UrcliScopeAll), true},
			{"the Member's device consent to accept an invitation", "POST /oauth/device_consent", memberToken, deviceBody(acceptUserCode), true},
			{"the Member's device approval to accept an invitation", "POST /oauth/device_approve", memberToken, deviceBody(acceptUserCode), true},
			{"the consent to accept an invitation by the sign-in of the Member's team", "POST /oauth/consent", memberSsoToken, consentBody(accept, oauth.UrcliScopeAll), false},
			{"the device approval to accept an invitation by the sign-in of the Member's team", "POST /oauth/device_approve", memberSsoToken, deviceBody(acceptUserCode), false},
		}
		for _, c := range cases {
			reached, w := serve(c.routeKey, c.token, c.body)
			if reached != c.reached {
				t.Errorf("%s: reached %t, want %t (%d %s)", c.name, reached, c.reached, w.Code, w.Body.String())
				continue
			}
			if !c.reached && (w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), router.RolePermissionRefusedMessage)) {
				t.Errorf("%s: %d %s, not the role gate's refusal", c.name, w.Code, w.Body.String())
			}
		}
	})
}

// Every role reaches the consent page for the one command that ends its own membership of the team it is signed in to
// (owner decision 1431), by the code grant and by the device grant, and a Member nothing else by it: not another
// member's leaving, nor another team's, nor its own under another scope, nor a removal under the leaving's scope.
func TestTeamMemberConsentsToTheirOwnLeavingAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Setenv("WARP_DOMAIN", "urcli-gate.example")
		defer oauth.Testing_SetIssuer("https://auth.urcli-gate.example")()
		apiOrigin, err := session.DpopApiOrigin()
		if err != nil {
			t.Fatal(err)
		}
		teamId := server.NewId()
		teamName := "team-" + teamId.String()
		model.Testing_CreateNetwork(ctx, teamId, teamName, server.NewId())
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, teamId))
		})
		join := func(role model.NetworkMemberRole) (string, server.Id) {
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, server.NewId(), "member-"+userId.String(), userId)
			server.Tx(ctx, func(tx server.PgTx) {
				_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: teamId, UserId: userId, Role: role})
				server.Raise(err)
			})
			signIn := model.ResolveNetworkSignIn(ctx, userId, teamId, server.NowUtc())
			if signIn == nil || signIn.MemberId == nil {
				t.Fatalf("no sign-in for the %s", role)
			}
			return model.NewNetworkSignInByJwt(signIn, false).Testing_Sign(), *signIn.MemberId
		}
		memberToken, memberId := join(model.NetworkMemberRoleMember)
		auditorToken, auditorId := join(model.NetworkMemberRoleAuditor)

		publicKey, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		jkt := session.DpopKeyThumbprint(publicKey)
		detailsOf := func(command *sidecar.AdminCommand) string {
			consentCode, err := sidecar.NewAdminConsentCode(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			details, err := sidecar.FormatAdminCommandDetails(command, consentCode)
			if err != nil {
				t.Fatal(err)
			}
			return details
		}
		commandOf := func(path string, networkId server.Id, memberId server.Id) *sidecar.AdminCommand {
			body, err := json.Marshal(map[string]any{"network_id": networkId, "network_name": teamName, "member_id": memberId})
			if err != nil {
				t.Fatal(err)
			}
			return &sidecar.AdminCommand{Method: "POST", Path: path, Body: body}
		}
		leave := func(networkId server.Id, memberId server.Id) *sidecar.AdminCommand {
			return commandOf("/network/member-leave", networkId, memberId)
		}
		consentBody := func(command *sidecar.AdminCommand, scope string) string {
			body, err := json.Marshal(&oauth.ConsentRequest{
				ClientId:             oauth.UrcliClientId,
				RedirectUri:          "http://127.0.0.1:49152/callback",
				ResponseType:         "code",
				Scope:                scope,
				State:                "synthetic-state",
				CodeChallenge:        "synthetic-challenge",
				CodeChallengeMethod:  oauth.PkceMethodS256,
				Resource:             apiOrigin,
				DpopJkt:              jkt,
				AuthorizationDetails: detailsOf(command),
			})
			if err != nil {
				t.Fatal(err)
			}
			return string(body)
		}
		defer oauth.SetDeviceAuthorizationStore(nil)
		oauth.SetDeviceAuthorizationStore(oauth.NewRedisDeviceAuthorizationStore(oauth.DefaultDeviceGrantSettings()))
		deviceBody := func(command *sidecar.AdminCommand) string {
			response, err := oauth.AuthorizeDevice(ctx, &oauth.DeviceAuthorizationArgs{
				ClientId:             oauth.UrcliClientId,
				Scopes:               []string{oauth.UrcliScopeMemberLeave},
				Resource:             apiOrigin,
				DpopJkt:              jkt,
				AuthorizationDetails: detailsOf(command),
			})
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(&oauth.DeviceConsentRequest{UserCode: response.UserCode, ConsentReceipt: "synthetic-receipt", Approve: true})
			if err != nil {
				t.Fatal(err)
			}
			return string(body)
		}

		serve := func(routeKey string, token string, body string) (bool, *httptest.ResponseRecorder) {
			reached := false
			route := testRoleGatedRoute(t, routeKey, &reached)
			method, path, _ := strings.Cut(routeKey, " ")
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.RemoteAddr = "198.51.100.46:4000"
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			routerCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			router.NewRouter(routerCtx, []*router.Route{route}).ServeHTTP(w, r)
			return reached, w
		}
		own := leave(teamId, memberId)
		for _, c := range []struct {
			name     string
			routeKey string
			token    string
			body     string
			reached  bool
		}{
			{"the Member's consent", "POST /oauth/consent", memberToken, consentBody(own, oauth.UrcliScopeMemberLeave), true},
			{"the Member's authorization", "POST /oauth/authorize", memberToken, consentBody(own, oauth.UrcliScopeMemberLeave), true},
			{"the Member's device consent", "POST /oauth/device_consent", memberToken, deviceBody(own), true},
			{"the Member's device approval", "POST /oauth/device_approve", memberToken, deviceBody(own), true},
			{"the Auditor's consent", "POST /oauth/consent", auditorToken, consentBody(leave(teamId, auditorId), oauth.UrcliScopeMemberLeave), true},
			{"the Auditor's leaving by the Member", "POST /oauth/consent", memberToken, consentBody(leave(teamId, auditorId), oauth.UrcliScopeMemberLeave), false},
			{"the Auditor's leaving by the Member's device consent", "POST /oauth/device_approve", memberToken, deviceBody(leave(teamId, auditorId)), false},
			{"another team's", "POST /oauth/consent", memberToken, consentBody(leave(server.NewId(), memberId), oauth.UrcliScopeMemberLeave), false},
			{"under all", "POST /oauth/consent", memberToken, consentBody(own, oauth.UrcliScopeAll), false},
			{"a removal", "POST /oauth/consent", memberToken, consentBody(commandOf("/network/member-remove", teamId, memberId), oauth.UrcliScopeMemberLeave), false},
			{"the leaving itself", "POST /network/member-leave", memberToken, string(own.Body), true},
		} {
			reached, w := serve(c.routeKey, c.token, c.body)
			if reached != c.reached {
				t.Errorf("%s: reached %t, want %t (%d %s)", c.name, reached, c.reached, w.Code, w.Body.String())
				continue
			}
			if !c.reached && (w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), router.RolePermissionRefusedMessage)) {
				t.Errorf("%s: %d %s, not the role gate's refusal", c.name, w.Code, w.Body.String())
			}
		}
	})
}
