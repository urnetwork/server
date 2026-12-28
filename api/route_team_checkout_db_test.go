//go:build sidecar_pending

package api

// The role gate at the routes that pay for a Team (QUOTA-M6-02; DESIGN.md 20.9), on
// Postgres with MG6: who reaches the handlers.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// The team's Owner and a Billing admin reach team-checkout, the read of what bills the
// team and the changes of its seats; every other role, a Member included, is refused 403
// RolePermissionRefused before the handler; and a client token is refused on these Network
// routes.
func TestTeamCheckoutAtTheRoleGate(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		routeKeys := []string{"POST /network/team-checkout", "GET /network/team-billing", "POST /network/team-seats-quote", "POST /network/team-seats"}
		teamId, ownerOfRecordId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, teamId, "team-"+teamId.String(), ownerOfRecordId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team(network_id) VALUES($1)`, teamId))
		})
		memberToken := func(role model.NetworkMemberRole) string {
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
			return model.NewNetworkSignInByJwt(signIn, false).Testing_Sign()
		}
		for _, role := range []model.NetworkMemberRole{
			model.NetworkMemberRoleOwner,
			model.NetworkMemberRoleAdmin,
			model.NetworkMemberRoleNetworkAdmin,
			model.NetworkMemberRoleItAdmin,
			model.NetworkMemberRoleBillingAdmin,
			model.NetworkMemberRoleAuditor,
			model.NetworkMemberRoleMember,
		} {
			bearer := memberToken(role)
			want := role == model.NetworkMemberRoleOwner || role == model.NetworkMemberRoleBillingAdmin
			for _, routeKey := range routeKeys {
				method, path, _ := strings.Cut(routeKey, " ")
				reached := false
				route := testRoleGatedRoute(t, routeKey, &reached)
				w := testRoleServe(route, method, path, bearer)
				if reached != want {
					t.Errorf("the %s reaches %s: %t, want %t", role, routeKey, reached, want)
				}
				if !reached && (w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), router.RolePermissionRefusedMessage)) {
					t.Errorf("%s for the %s: %d %s", routeKey, role, w.Code, w.Body.String())
				}
			}
		}

		for _, routeKey := range routeKeys {
			if access := routeAccessByRoute[routeKey]; access != routeAccessNetwork {
				t.Errorf("%s is classed %v, want the network credential's", routeKey, access)
			}
			if permission := routePermissionFor(routeKey); permission != model.RolePermissionBilling {
				t.Errorf("%s asks %s, want billing", routeKey, permission)
			}
		}
	})
}
