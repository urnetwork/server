package model

// GET /network/user answers whether the account proved the address it names
// (NetworkUser.Verified). Each test drives the real sign-ups and
// verifications, and uses only what the code before has.

import (
	"context"
	"fmt"
	"testing"

	"github.com/urnetwork/server/v2026"
)

func networkUserVerifiedTestRequire(t testing.TB, ctx context.Context, name string, userId server.Id, address string, verified bool) {
	t.Helper()
	user := GetNetworkUser(ctx, userId)
	if user == nil {
		t.Fatalf("%s: no user", name)
	}
	answered := ""
	if user.UserAuth != nil {
		answered = *user.UserAuth
	}
	if answered != address || user.Verified != verified {
		t.Errorf("%s: answered %q verified %t, want %q verified %t", name, answered, user.Verified, address, verified)
	}
}

func networkUserVerifiedTestPhone(t testing.TB, n int) string {
	t.Helper()
	phone, userAuthType := NormalUserAuth(fmt.Sprintf("+1609737%04d", 3000+n))
	if userAuthType != UserAuthTypePhone {
		t.Fatalf("%q is no phone", phone)
	}
	return phone
}

func networkUserVerifiedTestAdd(t testing.TB, ctx context.Context, userId server.Id, address string, verified bool) {
	t.Helper()
	passwordSalt := createPasswordSalt()
	if err := addUserAuth(&AddUserAuthArgs{
		UserId:       userId,
		UserAuth:     &address,
		PasswordHash: computePasswordHashV1([]byte("synthetic-password"), passwordSalt),
		PasswordSalt: passwordSalt,
		Verified:     verified,
	}, ctx); err != nil {
		t.Fatalf("add %s: %v", address, err)
	}
}

// The root cause: an address is answered as verified once a code verified it,
// or when a provider's sign-in has it.
func TestNetworkUserAnswersAVerifiedAddressAsVerified(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		for i, address := range []string{emailClaimTestAddress("verified"), networkUserVerifiedTestPhone(t, 1)} {
			own := emailClaimTestSession(ctx, 10+i, nil)
			_, userId := emailClaimSignUp(t, ctx, own, address, "synthetic-password")
			networkUserVerifiedTestRequire(t, ctx, "a sign-up before its code", userId, address, false)
			code := emailClaimProvenCode(t, own, address, &userId)
			if result := emailClaimVerify(t, own, address, code); result.Error != nil || result.Network == nil {
				t.Fatalf("the sign-up was not completed: %+v", result)
			}
			networkUserVerifiedTestRequire(t, ctx, "a sign-up after its code", userId, address, true)
			// an address added and not verified yet changes nothing
			if i == 0 {
				networkUserVerifiedTestAdd(t, ctx, userId, networkUserVerifiedTestPhone(t, 2), false)
				networkUserVerifiedTestRequire(t, ctx, "beside an unverified phone", userId, address, true)
			}
		}

		for _, provider := range []string{AuthTypeApple, AuthTypeGoogle, AuthTypeMicrosoft, AuthTypeX} {
			address := emailClaimTestAddress(provider)
			result := emailClaimSsoSignUp(t, ctx, provider, address)
			if !result.Created {
				t.Fatalf("%s sign-up: %+v", provider, result)
			}
			networkUserVerifiedTestRequire(t, ctx, "a sign-up with "+provider, result.UserId, address, true)
		}
	})
}

// An email change proved the new address with a code.
func TestNetworkUserAnswersAChangedEmailAsVerified(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultEmailChangeSettings()
		networkId, userId, _ := emailChangeTestNetwork(t, ctx)
		newAddress := emailClaimTestAddress("changed")
		clientSession := emailChangeTestSession(ctx)
		defer clientSession.Cancel()
		start, err := StartEmailChange(clientSession, settings, userId, networkId, newAddress)
		if err != nil {
			t.Fatal(err)
		}
		// the account's column says nothing, whatever it was
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET verified = false WHERE user_id = $1`, userId))
		})
		if confirm, err := ConfirmEmailChange(ctx, settings, userId, networkId, start.CurrentCode, start.NewCode); err != nil || !confirm.Complete {
			t.Fatalf("the change was not made: %+v %v", confirm, err)
		}
		networkUserVerifiedTestRequire(t, ctx, "a changed email", userId, newAddress, true)
	})
}

// The answer is about the address it names: an unverified one is not verified
// by the account's column or by another sign-in.
func TestNetworkUserAnswersAnUnverifiedAddressAsUnverified(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		address := emailClaimTestAddress("unverified")
		_, userId := emailClaimSignUp(t, ctx, emailClaimTestSession(ctx, 1, nil), address, "synthetic-password")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET verified = true WHERE user_id = $1`, userId))
		})
		networkUserVerifiedTestRequire(t, ctx, "the column alone", userId, address, false)
		networkUserVerifiedTestAdd(t, ctx, userId, networkUserVerifiedTestPhone(t, 3), true)
		addTestSsoAuth(t, ctx, userId, SsoAuthTypeGoogle, emailClaimTestAddress("other"))
		networkUserVerifiedTestRequire(t, ctx, "beside a verified phone and Google", userId, address, false)

		// Google with the same email proves it
		_, otherUserId := emailClaimSignUp(t, ctx, emailClaimTestSession(ctx, 2, nil), emailClaimTestAddress("joined"), "synthetic-password")
		joined := *GetNetworkUser(ctx, otherUserId).UserAuth
		addTestSsoAuth(t, ctx, otherUserId, SsoAuthTypeGoogle, joined)
		networkUserVerifiedTestRequire(t, ctx, "beside Google with the email", otherUserId, joined, true)

		// no address, nothing to verify
		_, seedphraseUserId, _, _ := emailClaimSeedphraseAccount(t, ctx)
		Testing_AddWalletAuth(ctx, seedphraseUserId, SOL.String(), "synthetic-wallet")
		networkUserVerifiedTestRequire(t, ctx, "a wallet and a seed phrase", seedphraseUserId, "", false)
	})
}
