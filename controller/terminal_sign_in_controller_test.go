//go:build sidecar_pending

package controller

// POST /auth/terminal-sign-in (terminal_sign_in_controller.go): who gets one, that it ends, that it is given once, and a
// team that takes its IdP alone.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A session as `ur`'s admin token of scopes opens it for the person in networkId.
func terminalSignInSession(t testing.TB, person *lastOwnerRoutePerson, networkId server.Id, scopes ...string) *session.ClientSession {
	t.Helper()
	clientSession := session.Testing_CreateClientSession(t.Context(), session.NewByJwt(networkId, person.userId, "network", false, false))
	t.Cleanup(clientSession.Cancel)
	clientSession.AdminCommand = &session.AdminCommandUse{
		NetworkId: networkId, MemberId: person.userId, Jti: server.NewId().String(), Cmd: "synthetic", Scopes: scopes,
		SignInTime: clientSession.ByJwt.CreateTime, ExpireTime: server.NowUtc().Add(5 * time.Minute),
	}
	return clientSession
}

func TestATerminalSignsInOnceAndForMinutes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		_, restore := model.Testing_InMemoryNetworkNameSearch(t.Context())
		t.Cleanup(restore)
		person := newLastOwnerRoutePerson(t, t.Context(), "terminal")
		clientSession := terminalSignInSession(t, person, person.networkId, model.AdminTokenScopeSignIn)
		before := server.NowUtc()
		result, err := TerminalSignIn(&TerminalSignInArgs{Minutes: 15}, clientSession)
		if err != nil || result.Error != nil || result.ByJwt == "" {
			t.Fatalf("the sign-in answered %v %v", result, err)
		}
		if text := fmt.Sprintf("%v %+v %#v", result, result, result); strings.Contains(text, result.ByJwt) {
			t.Error("a log line of the answer holds the sign-in")
		}
		byJwt, err := session.ParseByJwt(t.Context(), result.ByJwt)
		if err != nil {
			t.Fatal(err)
		}
		if !byJwt.Terminal || byJwt.UserId != person.userId || byJwt.NetworkId != person.networkId || byJwt.ClientId != nil {
			t.Errorf("the sign-in is %+v", byJwt)
		}
		end := byJwt.TerminalEnd()
		if end == nil || end.Before(before.Add(15*time.Minute-time.Second)) || server.NowUtc().Add(15*time.Minute).Before(*end) || !end.Equal(*result.EndTime) {
			t.Errorf("it ends at %v, the answer says %v", end, result.EndTime)
		}

		// the same consent opens nothing again, and says nothing of the first answer
		again, err := TerminalSignIn(&TerminalSignInArgs{Minutes: 15}, clientSession)
		if err != nil || again.Error == nil || again.Error.Code != TerminalSignInErrorUsed || again.ByJwt != "" {
			t.Fatalf("a replay answered %v %v", again, err)
		}

		// it is not renewed, and what it switches to ends with it
		signedIn := session.Testing_CreateClientSession(t.Context(), byJwt)
		t.Cleanup(signedIn.Cancel)
		teamNetworkId, _ := person.createTeam(t, "terminal-team")
		signed, signIn, err := model.SwitchNetworkSignIn(signedIn, teamNetworkId, "network_switch")
		if err != nil || signIn == nil {
			t.Fatalf("the switch: %v %v", signIn, err)
		}
		switched, err := session.ParseByJwt(t.Context(), signed)
		if err != nil || switched.TerminalEnd() == nil || !switched.TerminalEnd().Equal(*end) {
			t.Errorf("the other network's sign-in ends at %v, %v", switched.TerminalEnd(), err)
		}
	})
}

// Whoever resets their password after they allowed it, or signs out everywhere, is asked anew: the sign-in is as old as
// the one that allowed it, and so is what it switches to.
func TestATerminalsSignInIsAsOldAsTheOneThatAllowedIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		_, restore := model.Testing_InMemoryNetworkNameSearch(t.Context())
		t.Cleanup(restore)
		person := newLastOwnerRoutePerson(t, t.Context(), "terminal")
		teamNetworkId, _ := person.createTeam(t, "terminal-age")
		clientSession := terminalSignInSession(t, person, person.networkId, model.AdminTokenScopeSignIn)
		allowed := clientSession.AdminCommand.SignInTime
		result, err := TerminalSignIn(&TerminalSignInArgs{Minutes: 15}, clientSession)
		if err != nil || result.Error != nil {
			t.Fatalf("the sign-in answered %v %v", result, err)
		}
		byJwt, err := session.ParseByJwt(t.Context(), result.ByJwt)
		if err != nil || !byJwt.CreateTime.Equal(allowed) {
			t.Fatalf("it is from %v, allowed by one from %v: %v", byJwt.CreateTime, allowed, err)
		}
		signedIn := session.Testing_CreateClientSession(t.Context(), byJwt)
		t.Cleanup(signedIn.Cancel)
		signed, _, err := model.SwitchNetworkSignIn(signedIn, teamNetworkId, "network_switch")
		if err != nil {
			t.Fatal(err)
		}
		if switched, err := session.ParseByJwt(t.Context(), signed); err != nil || !switched.CreateTime.Equal(allowed) {
			t.Errorf("the other network's is from %v, %v", switched.CreateTime, err)
		}

		late := terminalSignInSession(t, person, person.networkId, model.AdminTokenScopeSignIn)
		server.Tx(t.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(t.Context(), `UPDATE network_user SET credential_change_time = $2 WHERE user_id = $1`,
				person.userId, late.AdminCommand.SignInTime.Add(time.Millisecond)))
		})
		result, err = TerminalSignIn(&TerminalSignInArgs{Minutes: 15}, late)
		if err != nil || result.Error == nil || result.Error.Code != TerminalSignInErrorSignedOut || result.ByJwt != "" {
			t.Errorf("after a password reset it answered %v %v", result, err)
		}

		// a token that doesn't say when opens nothing
		unsaid := terminalSignInSession(t, person, person.networkId, model.AdminTokenScopeSignIn)
		unsaid.AdminCommand.SignInTime = time.Time{}
		if result, err := TerminalSignIn(&TerminalSignInArgs{Minutes: 15}, unsaid); err == nil || !strings.HasPrefix(err.Error(), "403") {
			t.Errorf("without the time it answered %v %v", result, err)
		}
	})
}

func TestOnlyTheConsentOfATerminalsSignInOpensOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		_, restore := model.Testing_InMemoryNetworkNameSearch(t.Context())
		t.Cleanup(restore)
		person := newLastOwnerRoutePerson(t, t.Context(), "terminal")
		refused := func(name string, args *TerminalSignInArgs, clientSession *session.ClientSession, status string) {
			result, err := TerminalSignIn(args, clientSession)
			if err == nil || result != nil || !strings.HasPrefix(err.Error(), status) {
				t.Errorf("%s: %v %v, want %s", name, result, err, status)
			}
		}
		own := terminalSignInSession(t, person, person.networkId)
		own.AdminCommand = nil
		refused("the person's own sign-in", &TerminalSignInArgs{Minutes: 15}, own, "403")
		for _, scopes := range [][]string{
			{model.ApiKeyScopeAll}, {model.AdminTokenScopeMemberLeave}, {model.AdminTokenScopeSignIn, model.ApiKeyScopeAll}, {},
		} {
			refused(fmt.Sprint(scopes), &TerminalSignInArgs{Minutes: 15}, terminalSignInSession(t, person, person.networkId, scopes...), "403")
		}
		for _, minutes := range []int{-1, 0, 61, 1 << 40} {
			clientSession := terminalSignInSession(t, person, person.networkId, model.AdminTokenScopeSignIn)
			refused(fmt.Sprintf("%d minutes", minutes), &TerminalSignInArgs{Minutes: minutes}, clientSession, "400")
			// a refused call spent nothing
			if result, err := TerminalSignIn(&TerminalSignInArgs{Minutes: 1}, clientSession); err != nil || result.Error != nil {
				t.Errorf("after %d minutes: %v %v", minutes, result, err)
			}
		}
		// a network the person has no sign-in to
		other := newLastOwnerRoutePerson(t, t.Context(), "other")
		result, err := TerminalSignIn(&TerminalSignInArgs{Minutes: 15}, terminalSignInSession(t, person, other.networkId, model.AdminTokenScopeSignIn))
		if err != nil || result.Error == nil || result.Error.Code != TerminalSignInErrorNoAccess {
			t.Errorf("another person's network answered %v %v", result, err)
		}
	})
}

// A team that takes its IdP alone gives a terminal's sign-in where the consent came through the IdP, and it is one of
// that team alone.
func TestATeamsProviderAloneOpensATerminalsSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		_, restore := model.Testing_InMemoryNetworkNameSearch(t.Context())
		t.Cleanup(restore)
		person := newLastOwnerRoutePerson(t, t.Context(), "terminal")
		teamNetworkId, _ := person.createTeam(t, "terminal-sso")
		server.Tx(t.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(t.Context(), `UPDATE network_team SET sso_required = true WHERE network_id = $1`, teamNetworkId))
		})
		result, err := TerminalSignIn(&TerminalSignInArgs{Minutes: 15}, terminalSignInSession(t, person, teamNetworkId, model.AdminTokenScopeSignIn))
		if err != nil || result.Error == nil || result.Error.Code != TerminalSignInErrorSsoRequired {
			t.Errorf("the person's own sign-in answered %v %v", result, err)
		}
		// nor one through an IdP that the team doesn't have, or has and doesn't know the person by
		throughNone := func(what string) {
			t.Helper()
			result, err := TerminalSignIn(&TerminalSignInArgs{Minutes: 15}, terminalSignInSession(t, person, teamNetworkId, model.AdminTokenScopeSignInTeam))
			if err == nil && (result.Error == nil || result.Error.Code != TerminalSignInErrorSsoRequired) || err != nil && !strings.Contains(err.Error(), TerminalSignInErrorSsoRequired) {
				t.Errorf("a team with %s answered %v %v", what, result, err)
			}
		}
		throughNone("no IdP")
		idpId := server.NewId()
		server.Tx(t.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(t.Context(), `INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth) VALUES ($1, $2, 'https://idp.example', 'synthetic-client', $3)`,
				idpId, teamNetworkId, model.NetworkIdpClientAuthPrivateKeyJwt))
		})
		throughNone("an IdP that never signed the person in")
		server.Tx(t.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(t.Context(), `INSERT INTO network_idp_identity (idp_id, sub, user_id) VALUES ($1, 'terminal', $2)`, idpId, person.userId))
		})
		result, err = TerminalSignIn(&TerminalSignInArgs{Minutes: 15}, terminalSignInSession(t, person, teamNetworkId, model.AdminTokenScopeSignInTeam))
		if err != nil || result.Error != nil {
			t.Fatalf("the IdP's sign-in answered %v %v", result, err)
		}
		if byJwt, err := session.ParseByJwt(t.Context(), result.ByJwt); err != nil || !byJwt.TeamSso || !byJwt.Terminal {
			t.Errorf("the sign-in is %+v %v", byJwt, err)
		}
	})
}
