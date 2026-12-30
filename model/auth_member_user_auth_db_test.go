//go:build sidecar_pending

package model

// A member of a team has an account without administering a network (§7.5; owner
// decision 854), so an address that only its row has (network_user.user_auth) is
// still its own (userHasAccountSql). It needs MG6, whose table holds the
// members.

import (
	"context"
	"testing"

	"github.com/urnetwork/server"
)

// A sign-up by a password or by a provider, and another account's sign-in, take
// the address of neither the person whose network became a team nor a member, one
// that waits for approval among them. Once the membership ends, the user has no
// account left, and the address is free.
func TestSignUpDoesNotTakeTheAddressOfATeamMember(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		signUp := func(address string) bool {
			password := removedSignInTestPassword
			result, err := NetworkCreate(NetworkCreateArgs{
				UserName:    "new",
				UserAuth:    &address,
				Password:    &password,
				NetworkName: emailClaimTestName("new"),
				Terms:       true,
			}, test.session())
			return err == nil && result != nil && result.Error == nil && result.Network != nil
		}
		networkOf := func(adminUserId server.Id) server.Id {
			networkId := server.NewId()
			server.Tx(test.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					test.ctx,
					`INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`,
					networkId, emailClaimTestName("team"), adminUserId,
				))
			})
			return networkId
		}
		join := func(userId server.Id, pending bool) {
			networkId := networkOf(server.NewId())
			server.Tx(test.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(test.ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, networkId))
				_, err := AddNetworkMemberInTx(test.ctx, tx, &AddNetworkMemberArgs{
					NetworkId: networkId,
					UserId:    userId,
					Role:      NetworkMemberRoleMember,
					Pending:   pending,
				})
				server.Raise(err)
			})
		}
		for _, c := range []struct {
			name string
			// makes the user's account
			account func(userId server.Id)
		}{
			{"the first owner of a converted network", func(userId server.Id) {
				networkId := networkOf(userId)
				server.Tx(test.ctx, func(tx server.PgTx) {
					_, err := convertNetworkToTeamWritesInTx(test.ctx, tx, networkId, userId)
					server.Raise(err)
				})
			}},
			{"a member", func(userId server.Id) { join(userId, false) }},
			{"a member that waits for approval", func(userId server.Id) { join(userId, true) }},
		} {
			for _, created := range []string{AuthTypePassword, AuthTypeApple} {
				name := c.name + ", created by " + created
				address := test.address("email")
				userId := test.userWithoutNetwork(created, address)
				c.account(userId)

				if signUp(address) {
					t.Errorf("%s: a sign-up took the address", name)
				}
				if result := emailClaimSsoSignUp(t, test.ctx, AuthTypeGoogle, address); result.Created {
					t.Errorf("%s: a sign-up by Google took the address", name)
				}
				other := test.signUp("phone", test.address("phone"))
				if err := addSsoAuth(&AddSsoAuthArgs{
					ParsedAuthJwt: AuthJwt{AuthType: AuthTypeGoogle, UserAuth: address},
					AuthJwtType:   AuthTypeGoogle,
					UserId:        other.userId,
				}, test.ctx); err == nil {
					t.Errorf("%s: another account added the address", name)
				}
				if userAuth := test.accountAddress(userId); userAuth != address {
					t.Errorf("%s: the address is %q now, want it kept", name, userAuth)
				}

				server.Tx(test.ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(test.ctx, `DELETE FROM network_member WHERE user_id = $1`, userId))
				})
				if !signUp(address) {
					t.Errorf("%s: a sign-up was refused the address after the membership ended", name)
				}
				test.requireUserWithoutAddress(name, userId)
			}
		}
	})
}
