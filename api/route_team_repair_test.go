//go:build sidecar_pending

package api

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar/sidecartest"
)

// An Owner whom the team's IdP keeps out is given a repair in place of a sign-in,
// and it is a credential nowhere: on every route the server has, as a bearer,
// it signs nobody in, every route that asks for a credential refuses it as it
// refuses any other word, and the one route that takes it reads it in its body.
func TestATeamsRepairIsACredentialOnNoRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		// api's own log, in which the team's has not begun
		blobs := sidecartest.NewFakeBlobs(sidecartest.NewFakeClock(server.NowUtc()), sidecartest.NewFaultQueue(), nil, sidecartest.DefaultFakeBlobsSettings())
		cluster, err := blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		model.SetConfigLogSequencer(model.NewConfigLogSequencer(cluster, model.DefaultConfigLogSettings(), nil))
		defer model.SetConfigLogSequencer(nil)
		owner, admin, team := newRouteAccessDbFixture(t, ctx), newRouteAccessDbFixture(t, ctx), newRouteAccessDbFixture(t, ctx)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id, sso_required) VALUES($1, true)`, team.networkId))
			for userId, role := range map[server.Id]model.NetworkMemberRole{
				owner.userId: model.NetworkMemberRoleOwner,
				admin.userId: model.NetworkMemberRoleAdmin,
			} {
				_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: team.networkId, UserId: userId, Role: role})
				server.Raise(err)
			}
		})
		change := func(caller *routeAccessDbFixture, repair bool) (result controller.NetworkSwitchResult) {
			t.Helper()
			body := map[string]any{"network_id": team.networkId, "repair": repair}
			caller.call(t, http.MethodPost, "/auth/network-switch", caller.root(), body, http.StatusOK, &result)
			if result.ByJwt != "" || result.Error == nil && result.Repair == nil {
				t.Fatalf("the switch to a team that takes its IdP alone: %+v", result)
			}
			return
		}
		if asked := change(owner, false); asked.Repair != nil || asked.Error == nil || !asked.Error.CanRepair || asked.Error.Code != session.TeamSsoRequiredCode {
			t.Fatalf("the Owner's switch: %+v", asked)
		}
		for _, repair := range []bool{false, true} {
			if asked := change(admin, repair); asked.Repair != nil || asked.Error == nil || asked.Error.CanRepair {
				t.Fatalf("an Admin's switch, repair = %t: %+v", repair, asked)
			}
		}
		given := change(owner, true).Repair
		if given == nil || given.NetworkId != team.networkId {
			t.Fatalf("the Owner's repair: %+v", given)
		}

		// the same length and alphabet, and nothing's
		const stranger = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		if len(given.Token) != len(stranger) {
			t.Fatalf("a repair of %d characters", len(given.Token))
		}
		if _, err := session.ParseByJwt(ctx, given.Token); err == nil {
			t.Fatal("a repair reads as a token")
		}
		if _, err := session.ParseByJwtUnverified(ctx, given.Token); err == nil {
			t.Fatal("a repair reads as a token's claims")
		}
		closeParts := openRouteParts(t, ctx)
		walked, asking := 0, 0
		for _, route := range Routes() {
			key := routeAccessKey(route)
			walked += 1
			// what a handler that asks who calls is told, behind the route's own gates
			stubbed := router.Testing_WithHandler(route, func(w http.ResponseWriter, r *http.Request) {
				clientSession, err := session.NewClientSessionFromRequest(r)
				if err != nil {
					t.Errorf("%s: %v", key, err)
					return
				}
				defer clientSession.Cancel()
				if err := clientSession.Auth(r); err == nil || clientSession.ByJwt != nil {
					t.Errorf("%s: a repair signs somebody in: %v", key, err)
				}
				w.WriteHeader(http.StatusUnauthorized)
			})
			for _, scheme := range []string{"Bearer ", "DPoP "} {
				w := serveRouteAccess(router.NewRouter(ctx, []*router.Route{stubbed}), route.Method(), routeAccessTestPath(route.Pattern()), scheme+given.Token)
				if w.Code/100 != 4 {
					t.Errorf("%s: %sa repair is answered %d", key, scheme, w.Code)
				}
			}
			if routeAccessFor(route) == routeAccessPublic {
				continue
			}
			// the real handler of every route that asks for a credential
			asking += 1
			serve := func(word string) *httptest.ResponseRecorder {
				return serveRouteAccess(router.NewRouter(ctx, []*router.Route{route}), route.Method(), routeAccessTestPath(route.Pattern()), "Bearer "+word)
			}
			if got, want := serve(given.Token), serve(stranger); got.Code != want.Code || got.Code/100 != 4 || got.Body.String() != want.Body.String() {
				t.Errorf("%s: a repair is answered %d %q, another word %d %q", key, got.Code, got.Body.String(), want.Code, want.Body.String())
			}
		}
		closeParts()
		if walked != len(Routes()) || asking < 100 {
			t.Fatalf("%d routes walked, %d of them asking for a credential", walked, asking)
		}

		// the one route that takes it, in its body, whoever's bearer stands beside it
		read := func(token string, authorization string) (result model.NetworkTeamRepairResult) {
			t.Helper()
			team.call(t, http.MethodPost, "/auth/team-repair", authorization, map[string]any{"token": token, "action": model.NetworkTeamRepairRead}, http.StatusOK, &result)
			return
		}
		if result := read(given.Token, ""); result.Error != nil || result.Idp == nil || !result.Idp.SsoRequired {
			t.Fatalf("the repair in its body: %+v", result)
		}
		for what, result := range map[string]model.NetworkTeamRepairResult{
			"another word":                  read(stranger, ""),
			"the Owner's own token":         read(owner.rootToken, owner.root()),
			"no word, the repair as bearer": read("", "Bearer "+given.Token),
		} {
			if result.Idp != nil || result.Error == nil || result.Error.Code != model.NetworkTeamRepairErrorExpired {
				t.Errorf("%s: %+v", what, result)
			}
		}
		var ended model.NetworkTeamRepairResult
		team.call(t, http.MethodPost, "/auth/team-repair", "", map[string]any{"token": given.Token, "action": model.NetworkTeamRepairNotRequire}, http.StatusOK, &ended)
		if ended.Error != nil || !slices.Equal(ended.Done, []string{model.NetworkTeamRepairNotRequire}) || model.GetNetworkTeam(ctx, team.networkId).SsoRequired {
			t.Fatalf("the requirement's end: %+v", ended)
		}
		var switched controller.NetworkSwitchResult
		owner.call(t, http.MethodPost, "/auth/network-switch", owner.root(), map[string]any{"network_id": team.networkId}, http.StatusOK, &switched)
		if switched.Error != nil || switched.ByJwt == "" {
			t.Fatalf("the Owner's sign-in after the repair: %+v", switched.Error)
		}
	})
}

// A person's list of networks names the teams they belong to and do not sign in
// to now, each with its reason; a sign-in through a team's IdP reads none.
func TestAccountNetworksNamesTheClosedTeams(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		person := newRouteAccessDbFixture(t, ctx)
		open, due, waiting := newRouteAccessDbFixture(t, ctx), newRouteAccessDbFixture(t, ctx), newRouteAccessDbFixture(t, ctx)
		server.Tx(ctx, func(tx server.PgTx) {
			for _, team := range []*routeAccessDbFixture{open, due, waiting} {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, team.networkId))
				_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{
					NetworkId: team.networkId, UserId: person.userId, Role: model.NetworkMemberRoleMember, Pending: team == waiting,
				})
				server.Raise(err)
			}
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET reauth_deadline = $2 WHERE network_id = $1`, due.networkId, server.NowUtc().Add(-time.Hour)))
		})
		var networks model.GetAccountNetworksResult
		person.call(t, http.MethodGet, "/account/networks", person.root(), nil, http.StatusOK, &networks)
		closed := map[server.Id]string{}
		for _, team := range networks.Closed {
			closed[team.NetworkId] = team.Reason
		}
		if len(closed) != 2 || closed[due.networkId] != model.ClosedNetworkSignInDue || closed[waiting.networkId] != model.ClosedNetworkAwaitsAdmin {
			t.Fatalf("the closed teams: %+v", networks.Closed)
		}
		viaIdp, _, err := model.MintNetworkSignIn(ctx, person.userId, open.networkId, session.NetworkSsoSessionKind, true)
		if err != nil {
			t.Fatal(err)
		}
		networks = model.GetAccountNetworksResult{}
		person.call(t, http.MethodGet, "/account/networks", "Bearer "+viaIdp, nil, http.StatusOK, &networks)
		if len(networks.Networks) != 1 || len(networks.Closed) != 0 {
			t.Fatalf("a team's IdP is shown the person's teams: %+v", networks)
		}
	})
}
