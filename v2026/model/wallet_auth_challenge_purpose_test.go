package model

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A payout wallet challenge for the signer, issued to networkId, signed.
func signedPayoutWalletChallengeForTest(
	t testing.TB,
	ctx context.Context,
	signer acceptanceWalletSigner,
	networkId server.Id,
) *WalletAuthArgs {
	t.Helper()
	return signedNetworkWalletChallengeForTest(t, ctx, signer, WalletAuthChallengePurposeSnWallet, networkId)
}

// An add challenge for the signer, issued to networkId, signed: what
// POST /auth/add-auth takes.
func signedAddWalletChallengeForTest(
	t testing.TB,
	ctx context.Context,
	signer acceptanceWalletSigner,
	networkId server.Id,
) *WalletAuthArgs {
	t.Helper()
	return signedNetworkWalletChallengeForTest(t, ctx, signer, WalletAuthChallengePurposeAddSignIn, networkId)
}

func signedNetworkWalletChallengeForTest(
	t testing.TB,
	ctx context.Context,
	signer acceptanceWalletSigner,
	purpose string,
	networkId server.Id,
) *WalletAuthArgs {
	t.Helper()
	blockchain := signer.blockchain
	address := signer.address
	challenge := CreateWalletAuthChallenge(WalletAuthChallengeArgs{
		WalletAddress: &address,
		Blockchain:    &blockchain,
		Purpose:       &purpose,
		NetworkId:     &networkId,
	}, ctx)
	if challenge.Error != nil {
		t.Fatalf("create challenge: %s", challenge.Error.Message)
	}
	signature, err := signer.sign(challenge.MessageTemplate)
	if err != nil {
		t.Fatal(err)
	}
	return &WalletAuthArgs{
		PublicKey:  signer.address,
		Signature:  signature,
		Message:    challenge.MessageTemplate,
		Blockchain: signer.blockchain,
	}
}

func useWalletAuthChallengeForTest(t testing.TB, ctx context.Context, walletAuth *WalletAuthArgs, purpose string, networkId *server.Id) *UseWalletAuthChallengeResult {
	t.Helper()
	result, err := UseWalletAuthChallenge(&UseWalletAuthChallengeArgs{
		Blockchain: walletAuth.Blockchain,
		PublicKey:  walletAuth.PublicKey,
		Message:    walletAuth.Message,
		Signature:  walletAuth.Signature,
		Purpose:    purpose,
		NetworkId:  networkId,
	}, ctx)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// A payout wallet challenge is used only for a payout wallet, only by the
// network it was issued to: it adds no sign-in method and signs no one in,
// another network cannot use it, and the refusals leave it unused for its own
// network. A sign-in challenge is never a payout wallet challenge.
func TestWalletAuthChallengeIsUsedOnlyForItsPurposeAndNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		userId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "challenge-purpose", userId)
		otherNetworkId := server.NewId()
		signer := newBittensorAcceptanceWalletSigner(t)

		payout := signedPayoutWalletChallengeForTest(t, ctx, signer, networkId)

		err := addWalletAuth(&AddWalletAuthArgs{WalletAuth: payout, UserId: userId, NetworkId: networkId}, ctx)
		if err == nil || !strings.Contains(err.Error(), walletAuthAddChallengeNotIssuedMessage) {
			t.Fatalf("a payout wallet challenge added a sign-in method: %v", err)
		}
		if walletAuths, err := getWalletAuthsByAddress(ctx, signer.address); err != nil || len(walletAuths) != 0 {
			t.Fatalf("the payout wallet challenge bound %d sign-in wallets (%v)", len(walletAuths), err)
		}
		if result := useWalletAuthChallengeForTest(t, ctx, payout, WalletAuthChallengePurposeSignIn, nil); result.Valid {
			t.Fatal("a payout wallet challenge signed in")
		}
		if result := useWalletAuthChallengeForTest(t, ctx, payout, WalletAuthChallengePurposeSnWallet, &otherNetworkId); result.Valid || result.Error == nil || result.Error.Message != "403 challenge network mismatch" {
			t.Fatalf("another network used the payout wallet challenge: %+v", result)
		}
		if result := useWalletAuthChallengeForTest(t, ctx, payout, WalletAuthChallengePurposeSnWallet, nil); result.Valid {
			t.Fatal("a payout wallet challenge was used with no network")
		}
		if result := useWalletAuthChallengeForTest(t, ctx, payout, WalletAuthChallengePurposeSnWallet, &networkId); !result.Valid {
			t.Fatalf("the network's own use: %+v", result.Error)
		}

		signIn := signedAcceptanceWalletChallenge(t, ctx, signer)
		if result := useWalletAuthChallengeForTest(t, ctx, signIn, WalletAuthChallengePurposeSnWallet, &networkId); result.Valid || result.Error == nil || result.Error.Message != "403 challenge purpose mismatch" {
			t.Fatalf("a sign-in challenge was used for a payout wallet: %+v", result)
		}
		if result := useWalletAuthChallengeForTest(t, ctx, signIn, WalletAuthChallengePurposeSignIn, nil); !result.Valid {
			t.Fatalf("the sign-in challenge's own use: %+v", result.Error)
		}

		// a payout wallet challenge is issued only to a network
		blockchain := signer.blockchain
		purpose := WalletAuthChallengePurposeSnWallet
		refused := CreateWalletAuthChallenge(WalletAuthChallengeArgs{WalletAddress: &signer.address, Blockchain: &blockchain, Purpose: &purpose}, ctx)
		if refused.Error == nil || !strings.HasPrefix(refused.Error.Message, "403 ") {
			t.Fatalf("a payout wallet challenge with no network: %+v", refused)
		}
	})
}
