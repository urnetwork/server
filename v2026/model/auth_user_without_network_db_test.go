package model

// A user without a network has no account to sign in to, so the email or phone
// in its row (network_user.user_auth) is nobody's: it gets no code, a sign-up
// or an account takes it, and the user's row stays. Each test uses only what
// the code before has, so each runs there too.

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A user with the address and no network and no sign-in row.
func (self *removedSignInTest) userWithoutNetwork(created string, address string) server.Id {
	self.t.Helper()
	userId := server.NewId()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`INSERT INTO network_user (user_id, user_name, auth_type, user_auth) VALUES ($1, 'nonetwork', $2, $3)`,
			userId, created, address,
		))
	})
	return userId
}

// The user's row is still there and no longer has an address.
func (self *removedSignInTest) requireUserWithoutAddress(name string, userId server.Id) {
	self.t.Helper()
	if count := countRows(self.ctx, `SELECT COUNT(*) FROM network_user WHERE user_id = $1`, userId); count != 1 {
		self.t.Errorf("%s: %d rows of the user without a network, want 1", name, count)
	} else if address := self.accountAddress(userId); address != "" {
		self.t.Errorf("%s: the user without a network still has %q", name, address)
	}
}

// The network that the added sign-in signs in to with its address, or nil: a
// provider's by the provider, which is the only way in for its email, another
// by a code.
func (self *removedSignInTest) addedSignIn(added string, address string) *server.Id {
	self.t.Helper()
	if !isSsoAuthType(added) {
		return self.codeSignIn(address)
	}
	result := emailClaimSso(self.t, self.ctx, added, address)
	if result.Network == nil {
		return nil
	}
	networkId := emailClaimSignedNetworkId(self.t, self.ctx, result.Network.ByJwt)
	return &networkId
}

var userWithoutNetworkTestCases = []struct {
	created string
	address string
}{
	{AuthTypePassword, "email"},
	{AuthTypePassword, "phone"},
	{AuthTypeApple, "email"},
	{AuthTypeGoogle, "email"},
	{AuthTypeMicrosoft, "email"},
	{AuthTypeX, "email"},
}

// The root cause: a sign-up takes the address of a user without a network, by
// a password and by a provider, and the address signs in to the new account.
func TestSignUpTakesTheAddressOfAUserWithoutANetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, c := range userWithoutNetworkTestCases {
			signUps := []string{AuthTypePassword}
			if c.address == "email" {
				signUps = append(signUps, AuthTypeApple, AuthTypeGoogle)
			}
			for _, signUp := range signUps {
				name := c.created + " without a network, then a sign-up by " + signUp
				address := test.address(c.address)
				userId := test.userWithoutNetwork(c.created, address)

				var networkId server.Id
				if isSsoAuthType(signUp) {
					result := emailClaimSsoSignUp(t, test.ctx, signUp, address)
					if !result.Created {
						t.Errorf("%s was refused: %d", name, result.refusalStatus)
						continue
					}
					networkId = result.NetworkId
				} else {
					password := removedSignInTestPassword
					result, err := NetworkCreate(NetworkCreateArgs{
						UserName:    "new",
						UserAuth:    &address,
						Password:    &password,
						NetworkName: emailClaimTestName("new"),
						Terms:       true,
					}, test.session())
					if err != nil || result == nil || result.Error != nil || result.Network == nil {
						t.Errorf("%s was refused: %+v %v", name, result, err)
						continue
					}
					networkId = result.Network.NetworkId
				}
				if signedIn := test.codeSignIn(address); signedIn == nil || *signedIn != networkId {
					t.Errorf("%s: a code signs in to %v, want the new account", name, signedIn)
				}
				test.requireUserWithoutAddress(name, userId)
			}
		}
	})
}

// No code signs in with the address or resets a password, and a provider's
// sign-in with it goes on as a new user.
func TestAddressOfAUserWithoutANetworkSignsInToNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, c := range userWithoutNetworkTestCases {
			name := c.created + " without a network"
			address := test.address(c.address)
			userId := test.userWithoutNetwork(c.created, address)
			if code := test.resetCode(address); code != nil {
				t.Errorf("%s: a reset code was made", name)
			}
			if networkId := test.codeSignIn(address); networkId != nil {
				t.Errorf("%s: a code signs in to %s", name, networkId)
			}
			if c.address == "email" {
				for _, provider := range []string{AuthTypeApple, AuthTypeGoogle} {
					result, err := handleLoginParsedAuthJwt(&HandleLoginParsedAuthJwtArgs{
						AuthJwt:    AuthJwt{AuthType: provider, UserAuth: address, UserName: "provider"},
						AuthJwtStr: "synthetic-id-token",
					}, test.ctx)
					if err != nil || result == nil || result.Error != nil || result.Network != nil {
						t.Errorf("%s: %s with the email answered %+v %v, want a new user", name, provider, result, err)
					}
				}
			}
			// asking changes nothing
			if userAuth := test.accountAddress(userId); userAuth != address {
				t.Errorf("%s: the requests changed its address to %q", name, userAuth)
			}
		}
	})
}

// An account adds the address of a user without a network as a sign-in.
func TestAccountAddsTheAddressOfAUserWithoutANetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, c := range []struct {
			created string
			added   string
		}{
			{AuthTypePassword, "email"},
			{AuthTypeApple, "email"},
			{AuthTypeGoogle, AuthTypeGoogle},
			{AuthTypeApple, AuthTypeGoogle},
		} {
			name := c.created + " without a network, added by " + c.added
			account := test.signUp("phone", test.address("phone"))
			address := test.address("email")
			userId := test.userWithoutNetwork(c.created, address)

			var err error
			if isSsoAuthType(c.added) {
				err = addSsoAuth(&AddSsoAuthArgs{
					ParsedAuthJwt: AuthJwt{AuthType: c.added, UserAuth: address},
					AuthJwtType:   c.added,
					UserId:        account.userId,
				}, test.ctx)
			} else {
				passwordSalt := createPasswordSalt()
				err = addUserAuth(&AddUserAuthArgs{
					UserId:       account.userId,
					UserAuth:     &address,
					PasswordHash: computePasswordHashV1([]byte(removedSignInTestPassword), passwordSalt),
					PasswordSalt: passwordSalt,
					Verified:     true,
				}, test.ctx)
			}
			if err != nil {
				t.Errorf("%s was refused: %v", name, err)
				continue
			}
			if networkId := test.addedSignIn(c.added, address); networkId == nil || *networkId != account.networkId {
				t.Errorf("%s: it signs in to %v, want the account", name, networkId)
			}
			test.requireUserWithoutAddress(name, userId)
		}
	})
}

// The account's own address moves to one it proved, also when a user without
// a network has it.
func TestRemovedAddressMovesToOneAUserWithoutANetworkHas(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, kept := range []string{"email", AuthTypeGoogle} {
			account := test.signUp("phone", test.address("phone"))
			address := test.address("email")
			test.add(account.userId, kept, address, true)
			userId := test.userWithoutNetwork(AuthTypeApple, address)
			test.remove(account.userId, "phone")
			if userAuth := test.accountAddress(account.userId); userAuth != address {
				t.Errorf("%s kept: the account's own address is %q, want the kept one", kept, userAuth)
			}
			test.requireUserWithoutAddress(kept+" kept", userId)
		}
	})
}

// An address that an account signs in with stays the account's, whoever
// without a network has it too.
func TestAddressOfAnAccountStaysBesideAUserWithoutANetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, added := range []string{"email", AuthTypeGoogle} {
			account := test.signUp("phone", test.address("phone"))
			address := test.address("email")
			test.add(account.userId, added, address, true)
			test.userWithoutNetwork(AuthTypeApple, address)

			password := removedSignInTestPassword
			if result, err := NetworkCreate(NetworkCreateArgs{
				UserName:    "other",
				UserAuth:    &address,
				Password:    &password,
				NetworkName: emailClaimTestName("other"),
				Terms:       true,
			}, test.session()); err == nil && result != nil && result.Error == nil {
				t.Errorf("%s: another sign-up took the account's address", added)
			}
			if result := emailClaimSsoSignUp(t, test.ctx, AuthTypeApple, address); result.Created {
				t.Errorf("%s: another sign-up by Apple took the account's address", added)
			}
			if networkId := test.addedSignIn(added, address); networkId == nil || *networkId != account.networkId {
				t.Errorf("%s: it signs in to %v, want the account", added, networkId)
			}
		}
	})
}
