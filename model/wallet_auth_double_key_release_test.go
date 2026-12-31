//go:build !sidecar_pending

package model

// A wallet's double key at a server whose database has no place for one: a binary with main's migrations alone.

import (
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Its challenge says that it takes none, as `ur signup --agent` reads before it signs. One that comes all the same is
// refused with the reason wherever a wallet signs, and nothing is made or added without it: never a network that its
// owner believes asks for both signatures.
func TestWalletDoubleKeyIsRefusedWithoutItsColumn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		signer := newWalletDoubleKeySigner(t)
		if challenge := CreateWalletAuthChallenge(WalletAuthChallengeArgs{WalletAddress: &signer.address, Blockchain: &signer.blockchain}, ctx); challenge.Error != nil || challenge.DoubleKey {
			t.Fatalf("the challenge = %+v, want one that takes no double key", challenge)
		}
		clientSession := session.Testing_CreateClientSession(ctx, nil)
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "double-key-no-column", userId)

		networkCount := countWalletNetworks(ctx)
		created, err := NetworkCreate(NetworkCreateArgs{NetworkName: "double-key-refused", Terms: true, WalletAuth: signer.walletAuth(t, ctx)}, clientSession)
		if err != nil || created.Network != nil || created.Error == nil || created.Error.Message != errWalletDoubleKeyUnsupported.Error() {
			t.Fatalf("sign-up with both signatures = %+v, %v", created, err)
		}
		connect.AssertEqual(t, countWalletNetworks(ctx), networkCount)
		if result, err := handleLoginWallet(signer.walletAuth(t, ctx), ctx); result != nil || err == nil || err.Error() != errWalletDoubleKeyUnsupported.Error() {
			t.Fatalf("sign-in with both signatures = %+v, %v", result, err)
		}
		if err := addWalletAuth(&AddWalletAuthArgs{NetworkId: networkId, UserId: userId, WalletAuth: signer.addWalletAuth(t, ctx, networkId)}, ctx); err == nil || err.Error() != errWalletDoubleKeyUnsupported.Error() {
			t.Fatalf("add with both signatures = %v", err)
		}
		walletAuth := signer.walletAuth(t, ctx)
		use, err := UseWalletAuthChallenge(&UseWalletAuthChallengeArgs{
			Blockchain: walletAuth.Blockchain, PublicKey: walletAuth.PublicKey, Message: walletAuth.Message, Signature: walletAuth.Signature,
			DoublePublicKey: walletAuth.DoublePublicKey, DoubleSignature: walletAuth.DoubleSignature,
		}, ctx)
		if err != nil || use.Valid || use.Error == nil || use.Error.Message != errWalletDoubleKeyUnsupported.Error() {
			t.Fatalf("the challenge's use with both signatures = %+v, %v", use, err)
		}
		walletAuths, err := getWalletAuthsByAddress(ctx, signer.address)
		if err != nil || len(walletAuths) != 0 {
			t.Fatalf("refused signatures left %d rows of the wallet, %v", len(walletAuths), err)
		}

		// a caller without the wallet's key is told nothing of it
		stranger := newSolanaAcceptanceWalletSigner(t)
		challenge := signedAcceptanceWalletChallenge(t, ctx, acceptanceWalletSigner{blockchain: signer.blockchain, address: signer.address, sign: stranger.sign})
		answers := []string{}
		for _, signed := range []*WalletAuthArgs{challenge, signWalletDoubleKey(t, challenge, signer.doubleKey, signer.address, challenge.Message)} {
			result, err := handleLoginWallet(signed, ctx)
			if err != nil || result.Error == nil || result.WalletAuth != nil || result.Network != nil {
				t.Fatalf("a stranger's signature = %+v, %v", result, err)
			}
			answers = append(answers, result.Error.Code+" "+result.Error.Message)
		}
		if answers[0] != answers[1] {
			t.Fatalf("a stranger is told of the double key: %q", answers)
		}
	})
}
