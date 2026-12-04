//go:build sidecar_pending

package api

// The role gate before a token that names no member in a network converted into
// a team in place (owner decision 854; team-create-in-place), on Postgres with
// MG6: the request's authentication asks it of the first Owner's membership the
// state check adopts the token as, never a personal owner's reach.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The gated route of routeKey, its handler replaced by one that authenticates
// the request as every handler's wrapper does, and marks it was reached only
// once authenticated.
func testRoleGatedAuthRoute(t testing.TB, routeKey string, reached *bool) *router.Route {
	t.Helper()
	for _, route := range applyRouteAccess(Routes()) {
		if routeAccessKey(route) == routeKey {
			return router.Testing_WithHandler(route, func(w http.ResponseWriter, r *http.Request) {
				router.WrapRequireAuth(func(clientSession *session.ClientSession) (*struct{}, error) {
					*reached = true
					return &struct{}{}, nil
				}, w, r)
			})
		}
	}
	t.Fatalf("no route %s", routeKey)
	return nil
}

// A token minted before the conversion names no member: the gate in front
// passes it reading no store, and its authentication, adopting it as the first
// Owner's membership, asks the gate of that member. As the Owner it reaches the
// members route and its own account's sign-ins; once the membership's role
// falls to Member, as a signed AdminSet's mirror writes it, the members route
// refuses it 403, the handler never reached. A personal network's token is
// still not asked.
func TestRoleGateReadsAConvertedNetworksEarlierToken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		networkId, userId := server.NewId(), server.NewId()
		name := "converted-" + strings.ReplaceAll(networkId.String(), "-", "")[16:32]
		model.Testing_CreateNetwork(ctx, networkId, name, userId)
		signIn := model.ResolveNetworkSignIn(ctx, userId, networkId, server.NowUtc())
		if signIn == nil || signIn.MemberId != nil {
			t.Fatalf("the personal sign-in is %+v", signIn)
		}
		earlierToken := model.NewNetworkSignInByJwt(signIn, false).Testing_Sign()

		created, err := model.CreateNetworkTeam(&model.CreateNetworkTeamArgs{}, session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId:   networkId,
			UserId:      userId,
			NetworkName: name,
		}))
		if err != nil || created.Error != nil || created.MemberId == nil || *created.MemberId != userId {
			t.Fatalf("team-create: %v %v", err, created)
		}

		reached := false
		members := testRoleGatedAuthRoute(t, "GET /network/members", &reached)
		w := testRoleServe(members, http.MethodGet, "/network/members", earlierToken)
		if w.Code != http.StatusOK || !reached {
			t.Fatalf("the Owner's earlier token on the members route: %d %s", w.Code, w.Body.String())
		}
		// every person's own account is theirs in a team too (QD-1716)
		reached = false
		addAuth := testRoleGatedAuthRoute(t, "POST /auth/add-auth", &reached)
		w = testRoleServe(addAuth, http.MethodPost, "/auth/add-auth", earlierToken)
		if w.Code != http.StatusOK || !reached {
			t.Fatalf("the Owner's earlier token on its own account's sign-ins: %d %s, reached %t", w.Code, w.Body.String(), reached)
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = $2 WHERE member_id = $1`, userId, string(model.NetworkMemberRoleMember)))
		})
		reached = false
		w = testRoleServe(members, http.MethodGet, "/network/members", earlierToken)
		if w.Code != http.StatusForbidden || reached || !strings.Contains(w.Body.String(), router.RolePermissionRefusedMessage) {
			t.Fatalf("a demoted Owner's earlier token on the members route: %d %s, reached %t", w.Code, w.Body.String(), reached)
		}
		// the token re-minted as the member meets the gate in front, as any member's
		reminted, err := session.ParseByJwt(ctx, created.ByJwt)
		if err != nil || reminted.MemberId == nil {
			t.Fatalf("the re-minted token: %+v %v", reminted, err)
		}
		reached = false
		w = testRoleServe(members, http.MethodGet, "/network/members", created.ByJwt)
		if w.Code != http.StatusForbidden || reached {
			t.Fatalf("a demoted Owner's re-minted token on the members route: %d %s, reached %t", w.Code, w.Body.String(), reached)
		}

		// a personal network's owner carries no member_id and is not asked
		personalUserId, personalNetworkId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, personalNetworkId, "personal-"+personalNetworkId.String(), personalUserId)
		personalToken := model.NewNetworkSignInByJwt(model.ResolveNetworkSignIn(ctx, personalUserId, personalNetworkId, server.NowUtc()), false).Testing_Sign()
		reached = false
		w = testRoleServe(addAuth, http.MethodPost, "/auth/add-auth", personalToken)
		if !reached {
			t.Fatalf("a personal owner was refused by the role gate: %d %s", w.Code, w.Body.String())
		}
	})
}
