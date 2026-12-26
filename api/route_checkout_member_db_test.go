//go:build sidecar_pending

package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// POST /stripe/create-checkout-session asks a team member's role for the
// billing, whatever credential names the member, and asks nothing of a personal
// network: its owner's token, a device's client token and an API key reach it as
// they did before the route asked anyone.
func TestCheckoutSessionAsksATeamsMemberAlone(t *testing.T) {
	const routeKey, path = "POST /stripe/create-checkout-session", "/stripe/create-checkout-session"
	if access := routeAccessByRoute[routeKey]; access != routeAccessClient {
		t.Fatalf("%s is classed %v, and released apps reach it with a device's token", routeKey, access)
	}
	if permission := routePermissionFor(routeKey); permission != model.RolePermissionBilling {
		t.Fatalf("%s asks %s of a member, want billing", routeKey, permission)
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		reached := false
		route := testRoleGatedRoute(t, routeKey, &reached)
		serve := func(name string, bearer string, want bool) {
			reached = false
			w := testRoleServe(route, http.MethodPost, path, bearer)
			if reached != want {
				t.Errorf("%s reaches a payment page: %t, want %t (%d %s)", name, reached, want, w.Code, w.Body.String())
			}
			if !want && (w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), router.RolePermissionRefusedMessage)) {
				t.Errorf("%s is refused with %d %s", name, w.Code, w.Body.String())
			}
		}

		userId, networkId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "personal-"+networkId.String(), userId)
		owner := model.NewNetworkSignInByJwt(model.ResolveNetworkSignIn(ctx, userId, networkId, server.NowUtc()), false)
		serve("a personal network's owner", owner.Testing_Sign(), true)
		serve("a personal network's device", owner.Client(server.NewId(), server.NewId()).Testing_Sign(), true)
		created, err := model.CreateApiKey(&model.CreateApiKeyArgs{Name: "synthetic"}, session.Testing_CreateClientSession(ctx, owner))
		if err != nil || created.Error != nil || created.ApiKey == "" {
			t.Fatalf("no API key: %v %+v", err, created)
		}
		serve("a personal network's API key", created.ApiKey, true)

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
			memberId := server.NewId()
			model.Testing_CreateNetwork(ctx, server.NewId(), "member-"+memberId.String(), memberId)
			server.Tx(ctx, func(tx server.PgTx) {
				_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: teamId, UserId: memberId, Role: role})
				server.Raise(err)
			})
			signIn := model.ResolveNetworkSignIn(ctx, memberId, teamId, server.NowUtc())
			if signIn == nil || signIn.MemberId == nil {
				t.Fatalf("no sign-in for the %s", role)
			}
			member := model.NewNetworkSignInByJwt(signIn, false)
			pays := role == model.NetworkMemberRoleOwner || role == model.NetworkMemberRoleBillingAdmin
			serve("a team's "+string(role), member.Testing_Sign(), pays)
			serve("a device of a team's "+string(role), member.Client(server.NewId(), server.NewId()).Testing_Sign(), pays)
		}
	})
}
