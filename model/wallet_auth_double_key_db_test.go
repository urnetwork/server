//go:build sidecar_pending

package model

// The double key of a wallet where the database has its place; wallet_auth_double_key_release_test.go has the answers of
// a server without it.

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A sign-up whose second signature is not right makes nothing. One that is right keeps the double key, and from then on
// the wallet's signature alone opens nothing: whoever found the wallet's private key from its address stays outside.
func TestWalletDoubleKeyIsAskedForAtEverySignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		signer := newWalletDoubleKeySigner(t)
		// each sign-up from a /29 of its own, as the per-source limit counts them, since that limit is not what refuses here
		signUpCount := 0
		create := func(walletAuth *WalletAuthArgs) *NetworkCreateResult {
			signUpCount += 1
			clientSession := session.NewLocalClientSession(ctx, fmt.Sprintf("198.51.100.%d:443", 8*signUpCount), nil)
			defer clientSession.Cancel()
			result, err := NetworkCreate(NetworkCreateArgs{NetworkName: "double-key-agent", Terms: true, WalletAuth: walletAuth}, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}

		networkCount := countWalletNetworks(ctx)
		for _, test := range walletDoubleKeyRefusals(t, ctx, signer) {
			result := create(test.walletAuth)
			if result.Network != nil || result.Error == nil || result.Error.Message != test.want.Error() {
				t.Fatalf("sign-up with %s = %+v, want %q", test.name, result.Error, test.want)
			}
		}
		connect.AssertEqual(t, countWalletNetworks(ctx), networkCount)

		created := create(signer.walletAuth(t, ctx))
		if created.Error != nil || created.Network == nil || created.Network.ByJwt == nil {
			t.Fatalf("sign-up with both signatures = %+v", created.Error)
		}
		if !bytes.Equal(heldWalletDoubleKey(t, ctx, signer.address), signer.doubleKey.PublicKey()) {
			t.Fatal("the wallet's row does not hold the double key it signed up with")
		}

		stranger := newWalletDoubleKeySigner(t)
		alone := signedAcceptanceWalletChallenge(t, ctx, signer.acceptanceWalletSigner)
		foreign := signedAcceptanceWalletChallenge(t, ctx, signer.acceptanceWalletSigner)
		foreign = signWalletDoubleKey(t, foreign, stranger.doubleKey, signer.address, foreign.Message)
		refusals := append(walletDoubleKeyRefusals(t, ctx, signer),
			walletDoubleKeyCase{name: "nothing beside the wallet's signature", walletAuth: alone, want: errWalletDoubleSignatureRequired},
			walletDoubleKeyCase{name: "another double key's", walletAuth: foreign, want: errWalletDoubleSignature},
		)
		for _, test := range refusals {
			result, err := handleLoginWallet(test.walletAuth, ctx)
			if result != nil || err == nil || err.Error() != test.want.Error() {
				t.Fatalf("sign-in with %s = %+v, %v, want %q", test.name, result, err, test.want)
			}
		}

		// both sign in, once for each challenge
		both := signer.walletAuth(t, ctx)
		signedIn, err := handleLoginWallet(both, ctx)
		if err != nil || signedIn.Network == nil || signedIn.Network.ByJwt == "" {
			t.Fatalf("sign-in with both signatures = %+v, %v", signedIn, err)
		}
		if result, err := handleLoginWallet(both, ctx); result != nil || err == nil || err.Error() != "403 challenge already used" {
			t.Fatalf("both signatures again = %+v, %v", result, err)
		}

		// the wallet's exported secret alone brings the double key back with it
		recovered := walletDoubleKeySignerFromSecret(t, signer.secret)
		signedIn, err = handleLoginWallet(recovered.walletAuth(t, ctx), ctx)
		if err != nil || signedIn.Network == nil || signedIn.Network.ByJwt == "" {
			t.Fatalf("sign-in from the exported secret = %+v, %v", signedIn, err)
		}
	})
}

// The refusal comes after the wallet's own signature: a caller without the wallet's key reads the same answers whether
// or not the wallet's network holds a double key.
func TestWalletDoubleKeyRefusalTellsAStrangerNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		held := newWalletDoubleKeySigner(t)
		created, err := NetworkCreate(NetworkCreateArgs{NetworkName: "double-key-stranger", Terms: true, WalletAuth: held.walletAuth(t, ctx)}, session.Testing_CreateClientSession(ctx, nil))
		if err != nil || created.Error != nil {
			t.Fatal(err, created)
		}
		unknown := newWalletDoubleKeySigner(t)
		stranger := newSolanaAcceptanceWalletSigner(t)
		answers := []string{}
		for _, signer := range []*walletDoubleKeySigner{held, unknown} {
			challenge := signedAcceptanceWalletChallenge(t, ctx, acceptanceWalletSigner{blockchain: signer.blockchain, address: signer.address, sign: stranger.sign})
			for _, walletAuth := range []*WalletAuthArgs{
				challenge,
				signWalletDoubleKey(t, challenge, unknown.doubleKey, signer.address, challenge.Message),
			} {
				result, err := handleLoginWallet(walletAuth, ctx)
				connect.AssertEqual(t, err, nil)
				if result.Error == nil || result.WalletAuth != nil || result.Network != nil {
					t.Fatalf("a stranger's signature = %+v", result)
				}
				answers = append(answers, result.Error.Code+" "+result.Error.Message)
			}
		}
		for _, answer := range answers {
			if answer != answers[0] {
				t.Fatalf("the answers tell the two wallets apart: %q", answers)
			}
		}
	})
}

// No route takes the double key off, replaces it or passes it by on the wallet's signature alone.
func TestWalletDoubleKeyStaysOnTheWalletsSignatureAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientSession := session.Testing_CreateClientSession(ctx, nil)
		signer := newWalletDoubleKeySigner(t)
		created, err := NetworkCreate(NetworkCreateArgs{NetworkName: "double-key-stays", Terms: true, WalletAuth: signer.walletAuth(t, ctx)}, clientSession)
		if err != nil || created.Error != nil {
			t.Fatal(err, created)
		}
		alone := func(walletAuth *WalletAuthArgs) *WalletAuthArgs {
			return walletAuth
		}
		replaced := func(walletAuth *WalletAuthArgs) *WalletAuthArgs {
			return signWalletDoubleKey(t, walletAuth, newWalletDoubleKeySigner(t).doubleKey, signer.address, walletAuth.Message)
		}

		walletAuths, err := getWalletAuthsByAddress(ctx, signer.address)
		connect.AssertEqual(t, err, nil)
		ownerNetworkId, ownerUserId := created.Network.NetworkId, *walletAuths[0].UserId
		otherNetworkId, otherUserId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, otherNetworkId, "double-key-taker", otherUserId)

		for _, test := range []struct {
			signed func(walletAuth *WalletAuthArgs) *WalletAuthArgs
			want   error
		}{
			{signed: alone, want: errWalletDoubleSignatureRequired},
			{signed: replaced, want: errWalletDoubleSignature},
		} {
			// a second network, a wallet added to another account, and the same wallet added again to its own
			signIn := func() *WalletAuthArgs {
				return test.signed(signedAcceptanceWalletChallenge(t, ctx, signer.acceptanceWalletSigner))
			}
			result, err := NetworkCreate(NetworkCreateArgs{NetworkName: "double-key-second", Terms: true, WalletAuth: signIn()}, clientSession)
			if err != nil || result.Network != nil || result.Error == nil || result.Error.Message != test.want.Error() {
				t.Fatalf("a second network = %+v, %v, want %q", result, err, test.want)
			}
			for _, account := range []struct {
				networkId server.Id
				userId    server.Id
			}{{otherNetworkId, otherUserId}, {ownerNetworkId, ownerUserId}} {
				walletAuth := test.signed(signedAddWalletChallengeForTest(t, ctx, signer.acceptanceWalletSigner, account.networkId))
				err := addWalletAuth(&AddWalletAuthArgs{NetworkId: account.networkId, UserId: account.userId, WalletAuth: walletAuth}, ctx)
				if err == nil || err.Error() != test.want.Error() {
					t.Fatalf("add to %s = %v, want %q", account.userId, err, test.want)
				}
			}
			// and any other use of the challenge, such as a payout wallet's
			walletAuth := signIn()
			use, err := UseWalletAuthChallenge(&UseWalletAuthChallengeArgs{
				Blockchain: walletAuth.Blockchain, PublicKey: walletAuth.PublicKey, Message: walletAuth.Message, Signature: walletAuth.Signature,
				DoublePublicKey: walletAuth.DoublePublicKey, DoubleSignature: walletAuth.DoubleSignature,
			}, ctx)
			if err != nil || use.Valid || use.SignatureMismatch || use.Error == nil || use.Error.Message != test.want.Error() {
				t.Fatalf("the challenge's use = %+v, %v, want %q", use, err, test.want)
			}
			if !bytes.Equal(heldWalletDoubleKey(t, ctx, signer.address), signer.doubleKey.PublicKey()) {
				t.Fatal("the held double key changed")
			}
		}

		// with both signatures the wallet's own account may add it again, which changes nothing
		if err := addWalletAuth(&AddWalletAuthArgs{NetworkId: ownerNetworkId, UserId: ownerUserId, WalletAuth: signer.addWalletAuth(t, ctx, ownerNetworkId)}, ctx); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(heldWalletDoubleKey(t, ctx, signer.address), signer.doubleKey.PublicKey()) {
			t.Fatal("adding the wallet again changed the held double key")
		}
	})
}

// A wallet added to an account with a double key signs in with both from then on.
func TestWalletDoubleKeyRegistersWithAnAddedWallet(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "double-key-added", userId)
		signer := newWalletDoubleKeySigner(t)
		if err := addWalletAuth(&AddWalletAuthArgs{NetworkId: networkId, UserId: userId, WalletAuth: signer.addWalletAuth(t, ctx, networkId)}, ctx); err != nil {
			t.Fatal(err)
		}
		if result, err := handleLoginWallet(signedAcceptanceWalletChallenge(t, ctx, signer.acceptanceWalletSigner), ctx); err == nil || err.Error() != errWalletDoubleSignatureRequired.Error() {
			t.Fatalf("sign-in by the wallet alone = %+v, %v", result, err)
		}
		if result, err := handleLoginWallet(signer.walletAuth(t, ctx), ctx); err != nil || result.Network == nil {
			t.Fatalf("sign-in with both = %+v, %v", result, err)
		}
	})
}
