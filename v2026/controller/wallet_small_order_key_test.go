package controller

// A small-order ed25519 key is no credential and no identity. Before
// connect/protocol.VerifyEd25519 the identity key with R = B, S = 1, which
// verifies over any message, created a network on a wallet challenge, signed
// in to it, attached a coldkey as a network's wallet, and registered as a
// client's identity key: a wallet or client whose signature anyone can make,
// since no one holds its private key.

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/solana-foundation/solana-go/v2"
	"github.com/urfoundation/sn/v2026/ss58"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The identity key, and a signature crypto/ed25519 accepts under it over any
// message.
func smallOrderTestIdentityKeyForgery() ([32]byte, []byte) {
	publicKey := [32]byte{0x01}
	signature := make([]byte, ed25519.SignatureSize)
	signature[0] = 0x58
	for i := 1; i < 32; i += 1 {
		signature[i] = 0x66
	}
	signature[32] = 0x01
	return publicKey, signature
}

// Network create and wallet sign-in on a fresh challenge for the identity
// Solana wallet, through the controllers the routes call. (A TAO wallet is
// refused there for other reasons; its signed path is the wallet set below.)
func TestWalletNetworkCreateAndLoginRefuseSmallOrderKey(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientSession := session.Testing_CreateClientSession(ctx, nil)
		defer clientSession.Cancel()
		publicKey, signature := smallOrderTestIdentityKeyForgery()
		wallets := []struct {
			blockchain string
			address    string
			signature  string
		}{
			{blockchain: model.SOL.String(), address: solana.PublicKeyFromBytes(publicKey[:]).String(), signature: base64.StdEncoding.EncodeToString(signature)},
		}
		walletAuth := func(blockchain string, address string, signature string) *model.WalletAuthArgs {
			challenge := model.CreateWalletAuthChallenge(model.WalletAuthChallengeArgs{
				WalletAddress: &address,
				Blockchain:    &blockchain,
			}, ctx)
			if challenge.Error != nil {
				t.Fatalf("%s challenge: %s", blockchain, challenge.Error.Message)
			}
			return &model.WalletAuthArgs{
				PublicKey:  address,
				Signature:  signature,
				Message:    challenge.MessageTemplate,
				Blockchain: blockchain,
			}
		}
		for _, wallet := range wallets {
			created, err := NetworkCreate(model.NetworkCreateArgs{
				NetworkName: fmt.Sprintf("smallorder-%s", strings.ToLower(server.NewId().String()[:8])),
				Terms:       true,
				WalletAuth:  walletAuth(wallet.blockchain, wallet.address, wallet.signature),
			}, clientSession)
			if err == nil && created != nil && created.Network != nil {
				t.Errorf("%s: network create on the identity wallet succeeded", wallet.blockchain)
			}
			login, err := AuthLogin(model.AuthLoginArgs{
				WalletAuth: walletAuth(wallet.blockchain, wallet.address, wallet.signature),
			}, clientSession)
			if err == nil && login != nil && login.Network != nil {
				t.Errorf("%s: sign-in on the identity wallet succeeded", wallet.blockchain)
			}
		}
	})
}

// A ClientKey control naming the identity key is refused as a malformed
// message, and nothing is stored for the client.
func TestSetClientKeyRefusesSmallOrderKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		SetStConfig(&StConfig{Enabled: false})
		t.Cleanup(func() { SetStConfig(nil) })
		ctx := context.Background()
		clientId := server.NewId()
		publicKey, _ := smallOrderTestIdentityKeyForgery()
		err := SetClientKey(ctx, clientId, &protocol.ClientKey{PublicKey: publicKey[:]})
		if err == nil {
			t.Fatalf("the identity key was registered as a client key")
		}
		if class := clientKeyFailureClass(err); class != clientKeyFailureInvalidMessage {
			t.Fatalf("refusal class %q, expected %q", class, clientKeyFailureInvalidMessage)
		}
		stored, err := model.GetClientPublicKey(ctx, clientId)
		if err != nil {
			t.Fatal(err)
		}
		if len(stored) != 0 {
			t.Fatalf("a client key %x was stored", stored)
		}
	})
}

// A wallet set on a TAO login challenge for the identity coldkey: refused as
// a signature mismatch, and no wallet is attached. Before the fix the forged
// signature attached it.
func TestSnSetWalletRefusesSmallOrderColdkey(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		publicKey, signature := smallOrderTestIdentityKeyForgery()
		address, err := ss58.Encode(publicKey, ss58.BittensorPrefix)
		if err != nil {
			t.Fatal(err)
		}
		blockchain := model.TAO.String()
		challenge := model.CreateWalletAuthChallenge(model.WalletAuthChallengeArgs{
			WalletAddress: &address,
			Blockchain:    &blockchain,
		}, ctx)
		if challenge.Error != nil {
			t.Fatalf("challenge: %s", challenge.Error.Message)
		}
		networkId := server.NewId()
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			UserId:    server.NewId(),
		})
		result, err := SnSetWallet(&SnSetWalletArgs{
			ColdkeySs58: address,
			Signature:   hex.EncodeToString(signature),
			Message:     challenge.MessageTemplate,
		}, clientSession)
		if err != nil {
			t.Fatal(err)
		}
		if result == nil || result.Error == nil || result.Error.Code != SnSetWalletErrorCodeSignatureMismatch {
			t.Errorf("the identity coldkey's forged signature: %+v, want a signature mismatch", result)
		}
		if model.GetStWallet(ctx, networkId) != nil {
			t.Errorf("the identity coldkey was attached as the network's wallet")
		}
	})
}
