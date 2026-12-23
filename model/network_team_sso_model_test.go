//go:build sidecar_pending

package model

// §7.6's rule that a team signs in only through its IdP: who may set it, what it asks first, and what it writes.

import (
	"context"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// network_team.sso_required as the table holds it.
func testSsoRequiredColumn(ctx context.Context, networkId server.Id) (required bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT sso_required FROM network_team WHERE network_id = $1`, networkId).Scan(&required))
	})
	return
}

// The network's sign-in rule admin event actions, oldest first.
func testSsoRequiredEventActions(ctx context.Context, networkId server.Id) []string {
	actions := []string{}
	for _, action := range testAdminEventActions(ctx, networkId) {
		if action == AdminEventActionSsoRequiredSet || action == AdminEventActionSsoRequiredRemove {
			actions = append(actions, action)
		}
	}
	return actions
}

// Gives the team one IdP.
func testSsoRequiredIdp(ctx context.Context, networkId server.Id) (idpId server.Id) {
	idpId = server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth) VALUES ($1, $2, $3, $4, $5)`,
			idpId,
			networkId,
			"https://idp.example",
			"synthetic-client",
			NetworkIdpClientAuthPrivateKeyJwt,
		))
	})
	return
}

// The rule waits for an IdP, and for the Owner's own sign-in through it; an identity at another team's IdP is not
// one. Setting it changes the column every sign-in reads, once: a call that changes nothing writes no event and owes
// no notice. Ending it takes no condition.
func TestSsoRequiredWaitsForTheOwnersOwnIdpSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		otherNetworkId, _ := newTestDomainTeam(t, ctx)
		teams := testScimTokenTeams()
		link := func(idpId server.Id) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(LinkIdpIdentityInTx(ctx, tx, idpId, "synthetic-owner-subject", ownerSession.ByJwt.UserId))
			})
		}
		refuse := func(want string) {
			t.Helper()
			result, err := teams.setSsoRequired(&NetworkSsoRequiredArgs{Required: true}, ownerSession)
			if err != nil || result.Error == nil || result.Error.Message != want || result.SsoRequired || result.Changed {
				t.Fatalf("requiring the IdP: %v %+v, want %q", err, result, want)
			}
			if testSsoRequiredColumn(ctx, networkId) {
				t.Fatal("a refused call set the rule")
			}
		}

		refuse(networkSsoRequiredNoIdpMessage)
		idpId := testSsoRequiredIdp(ctx, networkId)
		refuse(networkSsoRequiredUnlinkedMessage)
		link(testSsoRequiredIdp(ctx, otherNetworkId))
		refuse(networkSsoRequiredUnlinkedMessage)

		link(idpId)
		for _, step := range []struct {
			required bool
			changed  bool
		}{
			{required: true, changed: true},
			{required: true, changed: false},
			{required: false, changed: true},
			{required: false, changed: false},
		} {
			result, err := teams.setSsoRequired(&NetworkSsoRequiredArgs{Required: step.required}, ownerSession)
			if err != nil || result.Error != nil || result.SsoRequired != step.required || result.Changed != step.changed {
				t.Fatalf("set the rule to %t: %v %+v, want changed %t", step.required, err, result, step.changed)
			}
			if testSsoRequiredColumn(ctx, networkId) != step.required {
				t.Fatalf("the column does not hold %t", step.required)
			}
		}
		connect.AssertEqual(t, testSsoRequiredEventActions(ctx, networkId), []string{
			AdminEventActionSsoRequiredSet,
			AdminEventActionSsoRequiredRemove,
		})
		noticed := []string{}
		for _, notice := range unsentTestNotices(t, ctx, networkId, SecurityNetworkAuthorityTemplateName) {
			for _, change := range notice.changes(t) {
				if action, ok := change["action"].(string); ok && (action == SecurityNetworkAuthoritySsoRequired || action == SecurityNetworkAuthoritySsoOptional) {
					noticed = append(noticed, action)
				}
			}
		}
		connect.AssertEqual(t, noticed, []string{SecurityNetworkAuthoritySsoRequired, SecurityNetworkAuthoritySsoOptional})
	})
}

// Only an Owner's own sign-in sets the rule: an Admin, a Member, a pending Owner, and the Owner's client token, API key
// and unsigned identity are refused, and a refused admin token keeps its use. An Owner's token runs it once.
func TestSsoRequiredIsTheOwnersAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestDomainTeam(t, ctx)
		teams := testScimTokenTeams()
		idpId := testSsoRequiredIdp(ctx, networkId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(LinkIdpIdentityInTx(ctx, tx, idpId, "synthetic-owner-subject", ownerSession.ByJwt.UserId))
		})

		ownerByJwt := ownerSession.ByJwt
		clientId := server.NewId()
		clientToken := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: ownerByJwt.UserId, MemberId: ownerByJwt.MemberId, ClientId: &clientId})
		apiKey := session.Testing_CreateClientSession(ctx, ownerByJwt)
		apiKey.ApiKeyAuthenticated = true
		unsigned := session.Testing_CreateClientSession(ctx, ownerByJwt)
		unsigned.UnsignedIdentity = true
		adminSession := newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleAdmin, false)
		for name, refusedSession := range map[string]*session.ClientSession{
			"an Admin":             adminSession,
			"a Member":             newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleMember, false),
			"a pending Owner":      newTestTeamMemberSession(t, ctx, networkId, NetworkMemberRoleOwner, true),
			"a client token":       clientToken,
			"an API key":           apiKey,
			"an unsigned identity": unsigned,
		} {
			if result, err := teams.setSsoRequired(&NetworkSsoRequiredArgs{Required: true}, refusedSession); err == nil {
				t.Errorf("%s set the rule: %+v", name, result)
			}
		}
		narrowJti, adminJti := server.NewId().String(), server.NewId().String()
		if _, err := teams.setSsoRequired(&NetworkSsoRequiredArgs{Required: true}, testAdminCommandSession(t, ctx, ownerSession, []string{"auth_keys"}, narrowJti)); err == nil {
			t.Error("a token without the all scope set the rule")
		}
		if _, err := teams.setSsoRequired(&NetworkSsoRequiredArgs{Required: true}, testAdminCommandSession(t, ctx, adminSession, []string{"all"}, adminJti)); err == nil {
			t.Error("an Admin's token set the rule")
		}
		for _, refusedJti := range []string{narrowJti, adminJti} {
			if _, found := testAdminTokenUseResult(ctx, refusedJti); found {
				t.Error("a refused token spent its use")
			}
		}
		if testSsoRequiredColumn(ctx, networkId) || len(testSsoRequiredEventActions(ctx, networkId)) != 0 {
			t.Fatal("a refused caller changed the rule")
		}

		jti := server.NewId().String()
		for range 2 {
			result, err := teams.setSsoRequired(&NetworkSsoRequiredArgs{Required: true}, testAdminCommandSession(t, ctx, ownerSession, []string{"all"}, jti))
			if err != nil || result.Error != nil || !result.SsoRequired || !result.Changed {
				t.Fatalf("the Owner's token: %v %+v", err, result)
			}
		}
		connect.AssertEqual(t, testSsoRequiredEventActions(ctx, networkId), []string{AdminEventActionSsoRequiredSet})
	})
}
