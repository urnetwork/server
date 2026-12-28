//go:build sidecar_pending

package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The routes that a sign-in of a team's IdP is refused, written out: what the
// person's own account is asked for.
var teamSignInRefusedRouteList = []string{
	// what the person's own account and their other Teams hold, before its deletion
	"GET /account/removal-teams",
	"GET /auth/email-change",
	"GET /oauth/applications",
	"GET /oauth/charge-grants",
	"POST /auth/add-auth",
	"POST /auth/email-change",
	"POST /auth/email-change/cancel",
	"POST /auth/email-change/confirm",
	"POST /auth/generate-seedphrase",
	"POST /auth/network-delete",
	"POST /auth/network-switch",
	"POST /auth/regenerate-seedphrase",
	"POST /auth/remove-auth",
	"POST /network/member-invite-accept",
	"POST /network/team-create",
	"POST /oauth/application-revoke",
	"POST /oauth/charge-grant-revoke",
}

// The team's IdP answers for its people in that team alone: its sign-in, called
// on every route through all of its gates, is refused the person's own account
// with 403 own_sign_in, and a client made from it is too, while the person's own
// sign-in to the same team is not.
func TestATeamsProviderSignsInToTheTeamAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		personal, team := newRouteAccessDbFixture(t, ctx), newRouteAccessDbFixture(t, ctx)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, team.networkId))
			_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{
				NetworkId: team.networkId, UserId: personal.userId, Role: model.NetworkMemberRoleOwner,
			})
			server.Raise(err)
		})
		sign := func(viaIdp bool) string {
			signed, signIn, err := model.MintNetworkSignIn(ctx, personal.userId, team.networkId, session.NetworkSsoSessionKind, viaIdp)
			if err != nil || signIn == nil {
				t.Fatalf("mint: %v %v", signIn, err)
			}
			return signed
		}
		viaIdp, own := sign(true), sign(false)
		refusedKeys := []string{}
		for _, route := range Routes() {
			key := routeAccessKey(route)
			refused := slices.Contains(teamSignInRefusedRouteList, key)
			if teamSignInRefused(key) != refused || route.RefusesTeamSignIns() != refused {
				t.Errorf("%s: refused to a team's IdP = %t, gate = %t, listed = %t", key, teamSignInRefused(key), route.RefusesTeamSignIns(), refused)
			}
			if !refused {
				continue
			}
			refusedKeys = append(refusedKeys, key)
			w, reached := serveStubbed(route, "Bearer "+viaIdp, nil)
			var body struct {
				Code string `json:"code"`
			}
			if reached || w.Code != http.StatusForbidden || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Code != session.OwnSignInCode {
				t.Errorf("%s: a team's IdP reached the handler = %t: %d %s", key, reached, w.Code, w.Body.String())
			}
			// the route as the api serves it, with its own handler, which the gate answers before
			var served struct {
				Code string `json:"code"`
			}
			w = team.serve(route.Method(), routeAccessTestPath(route.Pattern()), "Bearer "+viaIdp, map[string]any{})
			if w.Code != http.StatusForbidden || json.Unmarshal(w.Body.Bytes(), &served) != nil || served.Code != session.OwnSignInCode {
				t.Errorf("%s: the api answers a team's IdP %d %s", key, w.Code, w.Body.String())
			}
			if w, reached := serveStubbed(route, "Bearer "+own, nil); !reached {
				t.Errorf("%s: the person's own sign-in is refused: %d %s", key, w.Code, w.Body.String())
			}
		}
		if len(refusedKeys) != len(teamSignInRefusedRouteList) {
			t.Errorf("%d of %d listed routes are served", len(refusedKeys), len(teamSignInRefusedRouteList))
		}

		// the renewal keeps the mark, and the switcher shows that team alone
		var renewed struct {
			ByJwt string `json:"by_jwt"`
		}
		team.call(t, http.MethodPost, "/auth/network-refresh", "Bearer "+viaIdp, nil, http.StatusOK, &renewed)
		if byJwt, err := session.ParseByJwt(ctx, renewed.ByJwt); err != nil || !byJwt.TeamSso {
			t.Fatalf("a renewal lost the mark of the team's IdP: %v", err)
		}

		// a code of it signs in to the team alone as well, and so does that sign-in's own code
		inTeam := viaIdp
		for range 2 {
			var made model.AuthCodeCreateResult
			team.call(t, http.MethodPost, "/auth/code-create", "Bearer "+inTeam, map[string]any{"uses": 1, "duration_minutes": 1}, http.StatusOK, &made)
			var signedIn model.AuthCodeLoginResult
			team.call(t, http.MethodPost, "/auth/code-login", "", map[string]any{"auth_code": made.AuthCode}, http.StatusOK, &signedIn)
			byJwt, err := session.ParseByJwt(ctx, signedIn.ByJwt)
			if err != nil || !byJwt.TeamSso || byJwt.NetworkId != team.networkId || byJwt.MemberId == nil {
				t.Fatalf("a code of a team's IdP signs in as %+v: %v, %+v", byJwt, err, signedIn.Error)
			}
			inTeam = signedIn.ByJwt
			for _, key := range []string{"/auth/network-switch", "/auth/generate-seedphrase"} {
				if w := team.serve(http.MethodPost, key, "Bearer "+inTeam, map[string]any{}); w.Code != http.StatusForbidden {
					t.Errorf("%s: the sign-in by such a code is answered %d %s", key, w.Code, w.Body.String())
				}
			}
		}
		var made model.AuthCodeCreateResult
		team.call(t, http.MethodPost, "/auth/code-create", "Bearer "+own, map[string]any{}, http.StatusOK, &made)
		var signedIn model.AuthCodeLoginResult
		team.call(t, http.MethodPost, "/auth/code-login", "", map[string]any{"auth_code": made.AuthCode}, http.StatusOK, &signedIn)
		if byJwt, err := session.ParseByJwt(ctx, signedIn.ByJwt); err != nil || byJwt.TeamSso {
			t.Fatalf("a code of the person's own sign-in signs in as a team's IdP: %v, %+v", err, signedIn.Error)
		}

		var networks model.GetAccountNetworksResult
		team.call(t, http.MethodGet, "/account/networks", "Bearer "+viaIdp, nil, http.StatusOK, &networks)
		if len(networks.Networks) != 1 || networks.Networks[0].NetworkId != team.networkId {
			t.Fatalf("a team's IdP is shown the person's networks: %+v", networks.Networks)
		}
		team.call(t, http.MethodGet, "/account/networks", "Bearer "+own, nil, http.StatusOK, &networks)
		if len(networks.Networks) < 2 {
			t.Fatalf("the person's own sign-in is shown %+v", networks.Networks)
		}
	})
}
