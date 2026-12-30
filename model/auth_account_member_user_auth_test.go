//go:build sidecar_pending

package model

// The address a Team's member signs in with stays the member's when it has no
// network of its own: the person who created the Team from a personal network,
// and a member whose personal network is gone.

import (
	"context"
	"testing"

	"github.com/urnetwork/server"
)

// Neither has a row for the sign-in the account was created with. A code signs
// the person in to the Team, no other sign-up takes the address, and the removal
// of another sign-in leaves it.
func TestMemberWithoutANetworkOfItsOwnKeepsItsAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		test := &removedSignInTest{t: t, ctx: ctx}

		// the sign-in as an account keeps it that never got a row for it
		withoutARow := func(userId server.Id, address string) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_user_auth_password WHERE user_id = $1`, userId))
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET auth_type = $2, user_auth = $3 WHERE user_id = $1`, userId, AuthTypePassword, address))
			})
		}
		requireKept := func(name string, userId server.Id, address string) {
			t.Helper()
			password := removedSignInTestPassword
			if result, err := NetworkCreate(NetworkCreateArgs{
				UserName:    "other",
				UserAuth:    &address,
				Password:    &password,
				NetworkName: emailClaimTestName("other"),
				Terms:       true,
			}, test.session()); err == nil && result != nil && result.Error == nil {
				t.Errorf("%s: another sign-up took the address", name)
			}
			if kept := test.accountAddress(userId); kept != address {
				t.Errorf("%s: the account's own address is %q", name, kept)
			}
		}

		converted := newTestConvertNetwork(t, ctx, "address-kept")
		teams := testNetworkTeams(server.NowUtc)
		converted.convert(t, ctx, teams)
		withoutARow(converted.userId, converted.userAuth)
		for _, step := range []string{"first", "after a removal"} {
			if networkId := test.codeSignIn(converted.userAuth); networkId == nil || *networkId != converted.networkId {
				t.Errorf("the Team's creator, %s: a code signs in to %v, want the Team", step, networkId)
			}
			requireKept("the Team's creator, "+step, converted.userId, converted.userAuth)
			if step == "first" {
				test.add(converted.userId, AuthTypeSolana, test.address(AuthTypeSolana), true)
				test.add(converted.userId, "phone", test.address("phone"), true)
				test.remove(converted.userId, "phone")
			}
		}

		member := test.signUp("email", test.address("email"))
		server.Tx(ctx, func(tx server.PgTx) {
			if _, err := AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{
				NetworkId: converted.networkId,
				UserId:    member.userId,
				Role:      NetworkMemberRoleMember,
			}); err != nil {
				t.Fatal(err)
			}
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network WHERE network_id = $1`, member.networkId))
		})
		withoutARow(member.userId, member.address)
		requireKept("a member whose network is gone", member.userId, member.address)
	})
}
