//go:build sidecar_pending

package controller

import (
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// A payout coldkey that also signs in to a network that registered a double key is set with both signatures and not by
// its own alone, whose challenge is spent either way (sidecar DESIGN-MCP.md §51.5).
func TestSnSetWalletAsksForTheColdkeysDoubleKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		coldkey, sign := testSnColdkey(t)
		newDoubleKey := func() *bridge.SigningKey {
			seed := make([]byte, bridge.SigningKeySeedSize)
			if _, err := rand.Read(seed); err != nil {
				t.Fatal(err)
			}
			doubleKey, err := bridge.NewSigningKey(seed)
			if err != nil {
				t.Fatal(err)
			}
			return doubleKey
		}
		blockchain := model.TAO.String()
		// a wallet_auth over a fresh challenge, beside doubleKey's signature where it is given: a sign-in's, or a payout
		// wallet's once a network has it
		var payoutNetworkId *server.Id
		walletAuth := func(doubleKey *bridge.SigningKey) *model.WalletAuthArgs {
			challengeArgs := model.WalletAuthChallengeArgs{WalletAddress: &coldkey, Blockchain: &blockchain}
			if payoutNetworkId != nil {
				purpose := model.WalletAuthChallengePurposeSnWallet
				challengeArgs.Purpose, challengeArgs.NetworkId = &purpose, payoutNetworkId
			}
			challenge := model.CreateWalletAuthChallenge(challengeArgs, ctx)
			if challenge.Error != nil {
				t.Fatalf("challenge: %s", challenge.Error.Message)
			}
			signed := &model.WalletAuthArgs{PublicKey: coldkey, Blockchain: blockchain, Message: challenge.MessageTemplate, Signature: sign(challenge.MessageTemplate)}
			if doubleKey != nil {
				signature, err := doubleKey.SignWalletSignIn(coldkey, challenge.MessageTemplate)
				if err != nil {
					t.Fatal(err)
				}
				signed.DoublePublicKey = base64.StdEncoding.EncodeToString(doubleKey.PublicKey())
				signed.DoubleSignature = base64.StdEncoding.EncodeToString(signature)
			}
			return signed
		}
		doubleKey := newDoubleKey()
		signUp := session.NewLocalClientSession(ctx, "198.51.100.8:443", nil)
		defer signUp.Cancel()
		created, err := model.NetworkCreate(model.NetworkCreateArgs{NetworkName: "coldkey-agent", Terms: true, WalletAuth: walletAuth(doubleKey)}, signUp)
		if err != nil || created.Error != nil || created.Network == nil {
			t.Fatalf("sign-up with both signatures: %+v, %v", created, err)
		}

		networkId := created.Network.NetworkId
		payoutNetworkId = &networkId
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: server.NewId()})
		setWallet := func(signed *model.WalletAuthArgs) *SnSetWalletResult {
			result, err := SnSetWallet(&SnSetWalletArgs{ColdkeySs58: coldkey, Signature: signed.Signature, Message: signed.Message,
				DoublePublicKey: signed.DoublePublicKey, DoubleSignature: signed.DoubleSignature}, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		alone := walletAuth(nil)
		for _, refused := range []struct {
			name   string
			signed *model.WalletAuthArgs
			want   string
		}{
			{name: "the coldkey's signature alone", signed: alone, want: "wallet_auth.double_signature"},
			{name: "the same signature again", signed: alone, want: "403 challenge already used"},
			{name: "another double key's signature", signed: walletAuth(newDoubleKey()), want: "The double signature is not this wallet's"},
		} {
			result := setWallet(refused.signed)
			if result.Error == nil || !strings.Contains(result.Error.Message, refused.want) {
				t.Fatalf("%s: %+v, want %q", refused.name, result.Error, refused.want)
			}
			if model.GetStWallet(ctx, networkId) != nil {
				t.Fatalf("%s set the payout wallet", refused.name)
			}
		}
		if result := setWallet(walletAuth(doubleKey)); result.Error != nil {
			t.Fatalf("both signatures: %+v", result.Error)
		}
		if wallet := model.GetStWallet(ctx, networkId); wallet == nil || wallet.ColdkeySs58 != coldkey {
			t.Fatalf("wallet: %+v", wallet)
		}
	})
}
