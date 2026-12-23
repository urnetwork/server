//go:build sidecar_pending

package api

// The role gate at the seat routes (§20.9's Seats on GitHub's model; owner decision 929), on Postgres with MG6: who
// reaches each handler.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// The team's Owner and a Billing admin reach the routes that quote, buy and remove seats, and every other role is
// refused 403 RolePermissionRefused before the handler. The read passes every role to its model, which answers three of
// them (controller's TestTeamSeatIsBoughtOnceAndLetsTheWaitingPersonIn).
func TestTeamSeatRoutesAtTheRoleGate(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		teamId := server.NewId()
		model.Testing_CreateNetwork(ctx, teamId, "team-"+teamId.String(), server.NewId())
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, teamId))
		})
		for _, role := range []model.NetworkMemberRole{
			model.NetworkMemberRoleOwner,
			model.NetworkMemberRoleAdmin,
			model.NetworkMemberRoleNetworkAdmin,
			model.NetworkMemberRoleItAdmin,
			model.NetworkMemberRoleBillingAdmin,
			model.NetworkMemberRoleAuditor,
			model.NetworkMemberRoleMember,
		} {
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, server.NewId(), "member-"+userId.String(), userId)
			server.Tx(ctx, func(tx server.PgTx) {
				_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: teamId, UserId: userId, Role: role})
				server.Raise(err)
			})
			token := model.NewNetworkSignInByJwt(model.ResolveNetworkSignIn(ctx, userId, teamId, server.NowUtc()), false).Testing_Sign()
			pays := role == model.NetworkMemberRoleOwner || role == model.NetworkMemberRoleBillingAdmin
			for _, route := range []struct {
				method string
				path   string
				want   bool
			}{
				{http.MethodGet, "/network/team-seats", true},
				{http.MethodPost, "/network/team-seat-quote", pays},
				{http.MethodPost, "/network/team-seat-approve", pays},
				{http.MethodPost, "/network/team-seat-remove", pays},
				{http.MethodPost, "/network/team-seat-checkout", pays},
			} {
				routeKey := route.method + " " + route.path
				reached := false
				w := testRoleServe(testRoleGatedRoute(t, routeKey, &reached), route.method, route.path, token)
				if reached != route.want {
					t.Errorf("the %s reaches %s: %t, want %t", role, routeKey, reached, route.want)
				}
				if !reached && (w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), router.RolePermissionRefusedMessage)) {
					t.Errorf("%s for the %s: %d %s", routeKey, role, w.Code, w.Body.String())
				}
				if access := routeAccessByRoute[routeKey]; access != routeAccessNetwork {
					t.Errorf("%s is classed %v, want the network credential's", routeKey, access)
				}
			}
		}
	})
}
