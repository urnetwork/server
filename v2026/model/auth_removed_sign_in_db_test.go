package model

// A sign-in method its account removed ends with the removal, also when the
// account was created with it: its email or phone gets no verification or
// reset code for the account, the codes sent before stop working, the
// account's mail goes to an address it kept, and the address is free for a
// new sign-up. An account whose sign-in never got a row keeps it. Each test
// uses only what the code before has, so each runs there too.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

const removedSignInTestPassword = "removed-sign-in-password"

// The tests of one database, each step on its own client network, so no
// attempt limit of one refuses another, and each phone its own number.
type removedSignInTest struct {
	t       testing.TB
	ctx     context.Context
	network int
	phone   int
}

func (self *removedSignInTest) session() *session.ClientSession {
	self.network += 1
	clientSession := session.Testing_CreateClientSession(self.ctx, nil)
	clientSession.ClientAddress = fmt.Sprintf("[2001:db8:%x:e200::1]:4000", self.network)
	return clientSession
}

// A new normalized address of the kind: "phone", else an email at its own
// domain, so no domain's code budget is shared.
func (self *removedSignInTest) address(kind string) string {
	self.t.Helper()
	address := fmt.Sprintf("%s@%s.example", kind, emailClaimTestName("removed"))
	if kind == "phone" {
		self.phone += 1
		address = fmt.Sprintf("+1609737%04d", 2000+self.phone)
	}
	normalAddress, _ := NormalUserAuth(address)
	if normalAddress == "" {
		self.t.Fatalf("%s is no address", address)
	}
	return normalAddress
}

// An account, and the email or phone of the sign-in it was created with.
type removedSignInTestAccount struct {
	networkId server.Id
	userId    server.Id
	address   string
}

// Signs up with the sign-in, and verifies an email or phone.
func (self *removedSignInTest) signUp(created string, address string) *removedSignInTestAccount {
	self.t.Helper()
	account := &removedSignInTestAccount{address: address}
	if isSsoAuthType(created) {
		result := emailClaimSsoSignUp(self.t, self.ctx, created, address)
		if !result.Created {
			self.t.Fatalf("%s sign-up: %+v", created, result)
		}
		account.networkId, account.userId = result.NetworkId, result.UserId
		return account
	}
	own := self.session()
	account.networkId, account.userId = emailClaimSignUp(self.t, self.ctx, own, address, removedSignInTestPassword)
	code := emailClaimProvenCode(self.t, own, address, &account.userId)
	if result := emailClaimVerify(self.t, own, address, code); result.Error != nil || result.Network == nil {
		self.t.Fatalf("the %s sign-up was not completed: %+v", created, result)
	}
	return account
}

// Adds the sign-in to the account. Its address, or "" for a wallet.
func (self *removedSignInTest) add(userId server.Id, added string, address string, verified bool) {
	self.t.Helper()
	switch {
	case added == AuthTypeSolana:
		Testing_AddWalletAuth(self.ctx, userId, SOL.String(), address)
	case isSsoAuthType(added):
		addTestSsoAuth(self.t, self.ctx, userId, added, address)
	default:
		passwordSalt := createPasswordSalt()
		if err := addUserAuth(&AddUserAuthArgs{
			UserId:       userId,
			UserAuth:     &address,
			PasswordHash: computePasswordHashV1([]byte(removedSignInTestPassword), passwordSalt),
			PasswordSalt: passwordSalt,
			Verified:     verified,
		}, self.ctx); err != nil {
			self.t.Fatalf("add %s: %v", added, err)
		}
	}
}

func (self *removedSignInTest) remove(userId server.Id, removed string) {
	self.t.Helper()
	if err := RemoveAuth(self.ctx, userId, removed); err != nil {
		self.t.Fatalf("remove %s: %v", removed, err)
	}
}

// The network a verification code asked for with the address signs in to, or
// nil.
func (self *removedSignInTest) codeSignIn(address string) *server.Id {
	self.t.Helper()
	code, err := AuthVerifyCreateCode(AuthVerifyCreateCodeArgs{UserAuth: address}, self.session())
	if err != nil || code == nil || code.VerifyCode == nil {
		return nil
	}
	return self.verify(address, *code.VerifyCode)
}

func (self *removedSignInTest) verify(address string, code string) *server.Id {
	self.t.Helper()
	result := emailClaimVerify(self.t, self.session(), address, code)
	if result.Network == nil {
		return nil
	}
	networkId := emailClaimSignedNetworkId(self.t, self.ctx, result.Network.ByJwt)
	return &networkId
}

// A password reset code asked for with the address, or nil.
func (self *removedSignInTest) resetCode(address string) *string {
	result, err := AuthPasswordResetCreateCode(AuthPasswordResetCreateCodeArgs{UserAuth: address}, self.session())
	if err != nil || result == nil {
		return nil
	}
	return result.ResetCode
}

func (self *removedSignInTest) passwordSignsIn(address string, password string) bool {
	result, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: address, Password: password}, self.session())
	return err == nil && result != nil && emailClaimSignedIn(result)
}

// The account's own address (network_user.user_auth), or "".
func (self *removedSignInTest) accountAddress(userId server.Id) string {
	if userAuth := emailChangeTestAccountUserAuth(self.ctx, userId); userAuth != nil {
		return *userAuth
	}
	return ""
}

// An address that no longer signs in to the account in any way.
func (self *removedSignInTest) requireNoWayIn(name string, address string) {
	self.t.Helper()
	if networkId := self.codeSignIn(address); networkId != nil {
		self.t.Errorf("%s: a verification code signs in to %s", name, networkId)
	}
	if code := self.resetCode(address); code != nil {
		self.t.Errorf("%s: a reset code was made (it sets a password: %t)", name, authCodeResendTestResets(self.session(), *code))
	}
	if self.passwordSignsIn(address, removedSignInTestPassword) {
		self.t.Errorf("%s: the password signs in", name)
	}
	if strings.Contains(address, "@") {
		for _, provider := range []string{AuthTypeApple, AuthTypeGoogle} {
			if result := emailClaimSso(self.t, self.ctx, provider, address); result.Network != nil {
				self.t.Errorf("%s: %s with the email signs in to %s", name, provider, emailClaimSignedNetworkId(self.t, self.ctx, result.Network.ByJwt))
			}
		}
	}
}

var removedSignInTestCases = []struct {
	created string
	kept    string
}{
	{"email", "phone"},
	{"phone", "email"},
	{"email", AuthTypeGoogle},
	{"email", AuthTypeSolana},
	{AuthTypeGoogle, "email"},
	{AuthTypeApple, "email"},
	{AuthTypeMicrosoft, "email"},
	{AuthTypeX, "email"},
	{AuthTypeGoogle, AuthTypeSolana},
	// the kept provider is no way in for the removed one's email
	{AuthTypeGoogle, AuthTypeApple},
}

// The root cause: the email or phone an account was created with stops
// signing in, by every way, when its sign-in method is removed. What the
// account kept still signs in, and is the account's own address.
func TestRemovedSignInMethodNoLongerSignsIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, c := range removedSignInTestCases {
			name := c.created + " removed, " + c.kept + " kept"
			account := test.signUp(c.created, test.address(c.created))
			keptAddress := test.address(c.kept)
			test.add(account.userId, c.kept, keptAddress, true)
			test.remove(account.userId, c.created)
			test.requireNoWayIn(name, account.address)

			wantAddress := keptAddress
			switch {
			case c.kept == AuthTypeSolana:
				wantAddress = ""
			case isSsoAuthType(c.kept):
				if result := emailClaimSso(t, test.ctx, c.kept, keptAddress); result.Network == nil || emailClaimSignedNetworkId(t, test.ctx, result.Network.ByJwt) != account.networkId {
					t.Errorf("%s: the kept sign-in no longer signs in: %+v", name, result)
				}
			default:
				if !test.passwordSignsIn(keptAddress, removedSignInTestPassword) {
					t.Errorf("%s: the kept sign-in's password no longer signs in", name)
				}
				if networkId := test.codeSignIn(keptAddress); networkId == nil || *networkId != account.networkId {
					t.Errorf("%s: a code for the kept address signs in to %v", name, networkId)
				}
			}
			if address := test.accountAddress(account.userId); address != wantAddress {
				t.Errorf("%s: the account's own address is %q, want %q", name, address, wantAddress)
			}
		}
	})
}

// The codes sent before a removal end with it, whichever address they were
// sent to; one asked for after with a kept address works.
func TestCodesSentBeforeASignInRemovalStopWorking(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, created := range []string{"email", "phone", AuthTypeGoogle, AuthTypeApple} {
			kept := "email"
			if created == "email" {
				kept = "phone"
			}
			account := test.signUp(created, test.address(created))
			keptAddress := test.address(kept)
			test.add(account.userId, kept, keptAddress, true)

			verifyCode := emailClaimCode(t, test.ctx, test.session(), account.address)
			resetCode := test.resetCode(account.address)
			if resetCode == nil {
				t.Fatalf("%s: no reset code before the removal", created)
			}
			test.remove(account.userId, created)

			if networkId := test.verify(account.address, verifyCode); networkId != nil {
				t.Errorf("%s: the verification code sent before signs in", created)
			}
			if authCodeResendTestResets(test.session(), *resetCode) {
				t.Errorf("%s: the reset code sent before sets a password", created)
			}
			if !test.passwordSignsIn(keptAddress, removedSignInTestPassword) {
				t.Errorf("%s: the kept sign-in's password no longer signs in", created)
			}
			after := test.resetCode(keptAddress)
			if after == nil || !authCodeResendTestResets(test.session(), *after) {
				t.Errorf("%s: a reset with the kept address does not work", created)
			}
		}
	})
}

// A removed address is free: a new sign-up takes it, with an email or a
// provider, and neither account reaches or names the other.
func TestRemovedAddressIsFreeForANewSignUp(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, c := range []struct {
			created string
			again   string
		}{
			{"email", "email"},
			{"phone", "phone"},
			{AuthTypeGoogle, "email"},
			{"email", AuthTypeGoogle},
			{AuthTypeApple, AuthTypeApple},
		} {
			name := c.created + " then " + c.again
			before := test.signUp(c.created, test.address(c.created))
			kept := "email"
			if c.created == "email" {
				kept = "phone"
			}
			keptAddress := test.address(kept)
			test.add(before.userId, kept, keptAddress, true)
			test.remove(before.userId, c.created)

			after := test.signUp(c.again, before.address)
			if after.networkId == before.networkId || after.userId == before.userId {
				t.Fatalf("%s: the sign-up joined the account before", name)
			}
			if networkId := test.codeSignIn(before.address); networkId == nil || *networkId != after.networkId {
				t.Errorf("%s: a code signs in to %v, want the new account", name, networkId)
			}
			if networkId := test.codeSignIn(keptAddress); networkId == nil || *networkId != before.networkId {
				t.Errorf("%s: a code for the kept address signs in to %v, want the account before", name, networkId)
			}
			if address, err := GetUserAuth(test.ctx, before.networkId); err != nil || address != keptAddress {
				t.Errorf("%s: mail of the account before goes to %q (%v), want the kept address", name, address, err)
			}
			if address, err := GetUserAuth(test.ctx, after.networkId); err != nil || address != before.address {
				t.Errorf("%s: mail of the new account goes to %q (%v), want its address", name, address, err)
			}
			if user := GetNetworkUser(test.ctx, before.userId); user == nil || user.UserAuth == nil || *user.UserAuth != keptAddress {
				t.Errorf("%s: the account before is answered as %+v", name, user)
			}
		}
	})
}

// An account that removed a sign-in while the column kept its address, as
// removals did: the address is no way in, and a new sign-up takes it.
func TestAddressLeftByAnEarlierRemovalIsNoSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, c := range removedSignInTestCases {
			name := c.created + " removed earlier, " + c.kept + " kept"
			account := test.signUp(c.created, test.address(c.created))
			keptAddress := test.address(c.kept)
			test.add(account.userId, c.kept, keptAddress, true)
			server.Tx(test.ctx, func(tx server.PgTx) {
				table := "network_user_auth_password"
				if isSsoAuthType(c.created) {
					table = "network_user_auth_sso"
				}
				server.RaisePgResult(tx.Exec(test.ctx, `DELETE FROM `+table+` WHERE user_id = $1 AND auth_type = $2`, account.userId, c.created))
				server.RaisePgResult(tx.Exec(test.ctx, `UPDATE network_user SET auth_type = $2 WHERE user_id = $1`, account.userId, c.kept))
			})
			test.requireNoWayIn(name, account.address)
			if address := test.accountAddress(account.userId); address != account.address {
				t.Fatalf("%s: a refused request changed the account's own address to %q", name, address)
			}

			signUp := "email"
			if c.created == "phone" {
				signUp = "phone"
			}
			after := test.signUp(signUp, account.address)
			if networkId := test.codeSignIn(account.address); networkId == nil || *networkId != after.networkId {
				t.Errorf("%s: a code signs in to %v, want the new account", name, networkId)
			}
			if address := test.accountAddress(account.userId); address == account.address {
				t.Errorf("%s: two accounts name the address", name)
			}
		}
	})
}

// The accounts whose sign-in never got a row keep it: a code signs in, Apple
// finds its account, and the address is not free. So does an account created
// by a provider that has no row of it and added another sign-in.
func TestAccountWithoutASignInRowKeepsItsAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, c := range []struct {
			created string
			added   string
		}{
			{AuthTypePassword, ""},
			{AuthTypePassword, AuthTypeSolana},
			{AuthTypePassword, AuthTypeGoogle},
			{AuthTypePassword, "phone"},
			{AuthTypeApple, ""},
			{AuthTypeGoogle, ""},
			{AuthTypeApple, AuthTypeSolana},
			{AuthTypeGoogle, AuthTypeSolana},
			{AuthTypeGoogle, "phone"},
			{AuthTypeGoogle, AuthTypeApple},
		} {
			name := c.created + " without a row, added " + c.added
			account := &removedSignInTestAccount{networkId: server.NewId(), userId: server.NewId(), address: test.address("email")}
			server.Tx(test.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(test.ctx, `INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`, account.networkId, emailClaimTestName("norow"), account.userId))
				server.RaisePgResult(tx.Exec(test.ctx, `INSERT INTO network_user (user_id, user_name, auth_type, user_auth) VALUES ($1, 'norow', $2, $3)`, account.userId, c.created, account.address))
			})
			if c.added != "" {
				test.add(account.userId, c.added, test.address(c.added), true)
			}

			if networkId := test.codeSignIn(account.address); networkId == nil || *networkId != account.networkId {
				t.Errorf("%s: a code signs in to %v, want the account", name, networkId)
			}
			if code := test.resetCode(account.address); code == nil {
				t.Errorf("%s: no reset code", name)
			}
			password := removedSignInTestPassword
			if result, err := NetworkCreate(NetworkCreateArgs{
				UserName:    "other",
				UserAuth:    &account.address,
				Password:    &password,
				NetworkName: emailClaimTestName("other"),
				Terms:       true,
			}, test.session()); err == nil && result != nil && result.Error == nil {
				t.Errorf("%s: another sign-up took the address", name)
			}
			if address := test.accountAddress(account.userId); address != account.address {
				t.Errorf("%s: the account's own address is %q", name, address)
			}
			if c.created == AuthTypeApple {
				if result := emailClaimSso(t, test.ctx, AuthTypeApple, account.address); result.Network == nil || emailClaimSignedNetworkId(t, test.ctx, result.Network.ByJwt) != account.networkId {
					t.Errorf("%s: Apple no longer signs in: %+v", name, result)
				}
			}
		}
	})
}

// An account whose first sign-in never got a row removes another one: its own
// address still signs in, also after a second removal.
func TestAccountWithoutASignInRowKeepsItsAddressPastARemoval(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, created := range []string{AuthTypePassword, AuthTypeGoogle} {
			account := &removedSignInTestAccount{networkId: server.NewId(), userId: server.NewId(), address: test.address("email")}
			server.Tx(test.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(test.ctx, `INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`, account.networkId, emailClaimTestName("norow"), account.userId))
				server.RaisePgResult(tx.Exec(test.ctx, `INSERT INTO network_user (user_id, user_name, auth_type, user_auth) VALUES ($1, 'norow', $2, $3)`, account.userId, created, account.address))
			})
			added := []string{"phone", AuthTypeApple, AuthTypeSolana}
			for _, authType := range added {
				test.add(account.userId, authType, test.address(authType), true)
			}
			for _, removed := range added[:2] {
				test.remove(account.userId, removed)
				if networkId := test.codeSignIn(account.address); networkId == nil || *networkId != account.networkId {
					t.Errorf("created by %s without a row, removed %s: a code signs in to %v, want the account", created, removed, networkId)
				}
			}
		}
	})
}

// An account's last sign-in is not removed, and its address goes on signing
// in, as does one that another row of the account still has.
func TestSignInAddressTheAccountStillHasStays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, created := range []string{"email", "phone", AuthTypeGoogle} {
			account := test.signUp(created, test.address(created))
			if err := RemoveAuth(test.ctx, account.userId, created); err == nil {
				t.Errorf("%s: the last sign-in was removed", created)
			}
			if networkId := test.codeSignIn(account.address); networkId == nil || *networkId != account.networkId {
				t.Errorf("%s: a code after the refused removal signs in to %v", created, networkId)
			}
		}

		// the same email by Google and by password: either one is removed
		for _, removed := range []string{AuthTypeGoogle, "email"} {
			account := test.signUp("email", test.address("email"))
			test.add(account.userId, AuthTypeGoogle, account.address, true)
			test.remove(account.userId, removed)
			if address := test.accountAddress(account.userId); address != account.address {
				t.Errorf("%s removed: the account's own address is %q", removed, address)
			}
			if networkId := test.codeSignIn(account.address); networkId == nil || *networkId != account.networkId {
				t.Errorf("%s removed: a code signs in to %v", removed, networkId)
			}
		}
	})
}

// The account's own address goes also when the column has the phone in another
// form than its row.
func TestRemovedPhoneInAnOlderFormLeavesTheAccount(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		account := test.signUp("phone", test.address("phone"))
		olderForm := "+" + strings.Map(func(r rune) rune {
			if r < '0' || '9' < r {
				return -1
			}
			return r
		}, account.address)
		if olderForm == account.address {
			t.Fatalf("%s has one form", account.address)
		}
		server.Tx(test.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(test.ctx, `UPDATE network_user SET user_auth = $2 WHERE user_id = $1`, account.userId, olderForm))
		})
		test.add(account.userId, AuthTypeSolana, test.address(AuthTypeSolana), true)
		test.remove(account.userId, "phone")
		if address := test.accountAddress(account.userId); address != "" {
			t.Errorf("the account's own address is %q", address)
		}
	})
}

// The account's own address moves only to one the account proved and no other
// account's column has; else the account has none.
func TestRemovedAddressMovesToAProvenOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}

		account := test.signUp("phone", test.address("phone"))
		test.add(account.userId, "email", test.address("email"), false)
		test.add(account.userId, AuthTypeSolana, test.address(AuthTypeSolana), true)
		test.remove(account.userId, "phone")
		if address := test.accountAddress(account.userId); address != "" {
			t.Errorf("the account's own address is %q, which nobody verified", address)
		}

		account = test.signUp("phone", test.address("phone"))
		googleAddress, emailAddress := test.address(AuthTypeGoogle), test.address("email")
		test.add(account.userId, "email", emailAddress, true)
		test.add(account.userId, AuthTypeGoogle, googleAddress, true)
		test.remove(account.userId, "phone")
		if address := test.accountAddress(account.userId); address != emailAddress {
			t.Errorf("the account's own address is %q, want the verified email", address)
		}
		test.remove(account.userId, "email")
		if address := test.accountAddress(account.userId); address != googleAddress {
			t.Errorf("the account's own address is %q, want Google's email", address)
		}

		// another account's column has the address
		account = test.signUp("phone", test.address("phone"))
		heldAddress := test.address(AuthTypeGoogle)
		test.add(account.userId, AuthTypeGoogle, heldAddress, true)
		server.Tx(test.ctx, func(tx server.PgTx) {
			otherUserId := server.NewId()
			server.RaisePgResult(tx.Exec(test.ctx, `INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`, server.NewId(), emailClaimTestName("other"), otherUserId))
			server.RaisePgResult(tx.Exec(test.ctx, `INSERT INTO network_user (user_id, user_name, auth_type, user_auth) VALUES ($1, 'other', 'apple', $2)`, otherUserId, heldAddress))
		})
		test.remove(account.userId, "phone")
		if address := test.accountAddress(account.userId); address != "" {
			t.Errorf("the account's own address is %q, which another account's column has", address)
		}
	})
}

// An email change leaves no way in by the address before, also with the codes
// sent to it.
func TestChangedEmailNoLongerSignsIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		settings := DefaultEmailChangeSettings()
		// the changed email is the one the account was created with, or one
		// added to an account created with a phone
		for _, created := range []string{"email", "phone"} {
			account := test.signUp(created, test.address(created))
			changedAddress := account.address
			if created == "phone" {
				changedAddress = test.address("email")
				test.add(account.userId, "email", changedAddress, true)
			}
			verifyCode := emailClaimCode(t, test.ctx, test.session(), changedAddress)
			resetCode := test.resetCode(changedAddress)
			if resetCode == nil {
				t.Fatal("no reset code before the change")
			}
			newAddress := test.address("email")
			start, err := StartEmailChange(test.session(), settings, account.userId, account.networkId, newAddress)
			if err != nil {
				t.Fatal(err)
			}
			if confirm, err := ConfirmEmailChange(test.ctx, settings, account.userId, account.networkId, start.CurrentCode, start.NewCode); err != nil || !confirm.Complete {
				t.Fatalf("the change was not made: %+v %v", confirm, err)
			}

			if networkId := test.verify(changedAddress, verifyCode); networkId != nil {
				t.Errorf("%s: the verification code sent before the change signs in", created)
			}
			if authCodeResendTestResets(test.session(), *resetCode) {
				t.Errorf("%s: the reset code sent before the change sets a password", created)
			}
			test.requireNoWayIn(created+": the address before", changedAddress)
			if networkId := test.codeSignIn(newAddress); networkId == nil || *networkId != account.networkId {
				t.Errorf("%s: a code for the new address signs in to %v", created, networkId)
			}
			if networkId := test.codeSignIn(account.address); created == "phone" && (networkId == nil || *networkId != account.networkId) {
				t.Errorf("the phone no longer signs in after an email change: %v", networkId)
			}
		}
	})
}

// The removal is told once to the removed address and once to the kept one.
func TestSignInRemovalIsToldToTheRemovedAddressOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		for _, created := range []string{"email", AuthTypeGoogle} {
			account := test.signUp(created, test.address(created))
			keptAddress := test.address(AuthTypeApple)
			test.add(account.userId, AuthTypeApple, keptAddress, true)
			test.remove(account.userId, created)
			for _, recipient := range []string{account.address, keptAddress} {
				removals := 0
				for _, change := range emailChangeTestNotices(t, test.ctx, account.networkId, recipient) {
					if change.Action == SecuritySignInRemoved {
						removals += 1
					}
				}
				if removals != 1 {
					t.Errorf("%s: %d notices of the removal to %s, want 1", created, removals, recipient)
				}
			}
			// a later change is no longer told to it
			test.add(account.userId, "phone", test.address("phone"), true)
			test.remove(account.userId, "phone")
			for _, change := range emailChangeTestNotices(t, test.ctx, account.networkId, account.address) {
				if change.Method == SecuritySignInMethodPhone {
					t.Errorf("%s: the removed address is told of a later change", created)
				}
			}
		}
	})
}

// A reset code asked for while the removal commits: the lookup found the
// account before, and the account's rows, read after the wait, no longer have
// the address, so no code is made.
func TestResetCodeRacingASignInRemovalIsRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		account := test.signUp("email", test.address("email"))
		test.add(account.userId, AuthTypeSolana, test.address(AuthTypeSolana), true)

		clientSession := test.session()
		answered := make(chan bool, 1)
		started := false
		server.Tx(test.ctx, func(tx server.PgTx) {
			// the removal's writes, held open until the request waits on them
			server.RaisePgResult(tx.Exec(test.ctx, `SELECT 1 FROM network_user WHERE user_id = $1 FOR UPDATE`, account.userId))
			server.RaisePgResult(tx.Exec(test.ctx, `DELETE FROM network_user_auth_password WHERE user_id = $1`, account.userId))
			server.RaisePgResult(tx.Exec(test.ctx, `UPDATE network_user SET user_auth = NULL, auth_type = $2 WHERE user_id = $1`, account.userId, AuthTypeSolana))
			if !started {
				started = true
				go func() {
					result, err := AuthPasswordResetCreateCode(AuthPasswordResetCreateCodeArgs{UserAuth: account.address}, clientSession)
					answered <- err == nil && result != nil && result.ResetCode != nil
				}()
			}
			waiting := false
			for deadline := time.Now().Add(30 * time.Second); !waiting; {
				if time.Now().After(deadline) {
					t.Fatal("the request never waited on the removal")
				}
				time.Sleep(20 * time.Millisecond)
				server.Db(test.ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(
						test.ctx,
						`SELECT EXISTS (
							SELECT 1 FROM pg_stat_activity
							WHERE datname = current_database() AND wait_event_type = 'Lock'
						)`,
					).Scan(&waiting))
				})
			}
		})
		if <-answered {
			t.Fatal("a reset code was made for an address the account removed")
		}
	})
}

// A reset whose code a removal used while it waited is refused as any used
// code is, and changes nothing.
func TestResetWithACodeARemovalUsedIsRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		test := &removedSignInTest{t: t, ctx: context.Background()}
		account := test.signUp("email", test.address("email"))
		test.add(account.userId, "phone", test.address("phone"), true)
		code := test.resetCode(account.address)
		if code == nil {
			t.Fatal("no reset code")
		}

		clientSession := test.session()
		removed := false
		clientSession.Ctx = context.WithValue(clientSession.Ctx, authPasswordSetBeforeLifecycleLockKey{}, func() {
			if !removed {
				removed = true
				test.remove(account.userId, "email")
			}
		})
		var err error
		var raised any
		func() {
			defer func() { raised = recover() }()
			_, err = AuthPasswordSet(AuthPasswordSetArgs{ResetCode: *code, Password: "another-" + removedSignInTestPassword}, clientSession)
		}()
		if raised != nil || err == nil || err.Error() != "400 Invalid login." {
			t.Fatalf("the reset answered %v and raised %v, want 400 Invalid login.", err, raised)
		}
		var credentialChanged bool
		server.Db(test.ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(test.ctx, `SELECT 'epoch' < credential_change_time FROM network_user WHERE user_id = $1`, account.userId).Scan(&credentialChanged))
		})
		if credentialChanged {
			t.Error("the refused reset ended the account's credentials")
		}
	})
}
