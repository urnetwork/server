package model

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/solana-foundation/solana-go/v2"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// An agent's Solana wallet and the double key taken from its seed, as `ur signup --agent` makes both.
type walletDoubleKeySigner struct {
	acceptanceWalletSigner
	// the wallet's exported 64-byte secret, base58
	secret    string
	doubleKey *bridge.SigningKey
}

// A signer over a new wallet.
func newWalletDoubleKeySigner(t testing.TB) *walletDoubleKeySigner {
	t.Helper()
	privateKey, err := solana.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return walletDoubleKeySignerFromSecret(t, privateKey.String())
}

// The signer an exported wallet secret alone gives back.
func walletDoubleKeySignerFromSecret(t testing.TB, secret string) *walletDoubleKeySigner {
	t.Helper()
	privateKey, err := solana.PrivateKeyFromBase58(secret)
	if err != nil {
		t.Fatal(err)
	}
	doubleKey, err := bridge.NewWalletSignInKey(ed25519.PrivateKey(privateKey).Seed())
	if err != nil {
		t.Fatal(err)
	}
	return &walletDoubleKeySigner{
		acceptanceWalletSigner: acceptanceWalletSigner{
			blockchain: SOL.String(),
			address:    privateKey.PublicKey().String(),
			sign: func(message string) (string, error) {
				signature, err := privateKey.Sign([]byte(message))
				if err != nil {
					return "", err
				}
				return base64.StdEncoding.EncodeToString(signature[:]), nil
			},
		},
		secret:    secret,
		doubleKey: doubleKey,
	}
}

// The double signature of key over message for address, in wallet_auth.
func signWalletDoubleKey(t testing.TB, walletAuth *WalletAuthArgs, key *bridge.SigningKey, address string, message string) *WalletAuthArgs {
	t.Helper()
	signature, err := key.SignWalletSignIn(address, message)
	if err != nil {
		t.Fatal(err)
	}
	signed := *walletAuth
	signed.DoublePublicKey = base64.StdEncoding.EncodeToString(key.PublicKey())
	signed.DoubleSignature = base64.StdEncoding.EncodeToString(signature)
	return &signed
}

// A wallet_auth over a fresh challenge with both signatures.
func (self *walletDoubleKeySigner) walletAuth(t testing.TB, ctx context.Context) *WalletAuthArgs {
	t.Helper()
	walletAuth := signedAcceptanceWalletChallenge(t, ctx, self.acceptanceWalletSigner)
	return signWalletDoubleKey(t, walletAuth, self.doubleKey, self.address, walletAuth.Message)
}

// Both signatures over a challenge that adds the wallet to the account of networkId.
func (self *walletDoubleKeySigner) addWalletAuth(t testing.TB, ctx context.Context, networkId server.Id) *WalletAuthArgs {
	t.Helper()
	walletAuth := signedAddWalletChallengeForTest(t, ctx, self.acceptanceWalletSigner, networkId)
	return signWalletDoubleKey(t, walletAuth, self.doubleKey, self.address, walletAuth.Message)
}

// One wallet_auth and what a sign-in answers to it.
type walletDoubleKeyCase struct {
	name       string
	walletAuth *WalletAuthArgs
	want       error
}

// Each way the second signature can be missing, wrong, replayed or another's, the wallet's own signature good over a
// fresh challenge in every one.
func walletDoubleKeyRefusals(t testing.TB, ctx context.Context, signer *walletDoubleKeySigner) []walletDoubleKeyCase {
	t.Helper()
	fresh := func() *WalletAuthArgs {
		return signedAcceptanceWalletChallenge(t, ctx, signer.acceptanceWalletSigner)
	}
	stranger := newWalletDoubleKeySigner(t)

	withoutKey := *signer.walletAuth(t, ctx)
	withoutKey.DoublePublicKey = ""
	withoutSignature := *signer.walletAuth(t, ctx)
	withoutSignature.DoubleSignature = ""
	short := *signer.walletAuth(t, ctx)
	short.DoubleSignature = base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
	undecodable := *signer.walletAuth(t, ctx)
	undecodable.DoublePublicKey = "not base64"

	// one half each of the two that must both verify
	mlDsaForged := *signer.walletAuth(t, ctx)
	signature, err := base64.StdEncoding.DecodeString(mlDsaForged.DoubleSignature)
	connect.AssertEqual(t, err, nil)
	signature[len(signature)-1] ^= 0x01
	mlDsaForged.DoubleSignature = base64.StdEncoding.EncodeToString(signature)
	ed25519Forged := *signer.walletAuth(t, ctx)
	signature, err = base64.StdEncoding.DecodeString(ed25519Forged.DoubleSignature)
	connect.AssertEqual(t, err, nil)
	signature[0] ^= 0x01
	ed25519Forged.DoubleSignature = base64.StdEncoding.EncodeToString(signature)

	earlier := signer.walletAuth(t, ctx)
	replayed := *fresh()
	replayed.DoublePublicKey = earlier.DoublePublicKey
	replayed.DoubleSignature = earlier.DoubleSignature

	otherAddress := fresh()
	otherAddress = signWalletDoubleKey(t, otherAddress, signer.doubleKey, stranger.address, otherAddress.Message)

	return []walletDoubleKeyCase{
		{name: "the signature alone", walletAuth: &withoutKey, want: errWalletDoubleSignaturePair},
		{name: "the key alone", walletAuth: &withoutSignature, want: errWalletDoubleSignaturePair},
		{name: "a wallet's signature in its place", walletAuth: &short, want: errWalletDoubleEncoding},
		{name: "undecodable", walletAuth: &undecodable, want: errWalletDoubleEncoding},
		{name: "a forged ML-DSA half", walletAuth: &mlDsaForged, want: errWalletDoubleSignature},
		{name: "a forged Ed25519 half", walletAuth: &ed25519Forged, want: errWalletDoubleSignature},
		{name: "an earlier challenge's", walletAuth: &replayed, want: errWalletDoubleSignature},
		{name: "another wallet address's", walletAuth: otherAddress, want: errWalletDoubleSignature},
	}
}

// The double key the one row of address holds.
func heldWalletDoubleKey(t testing.TB, ctx context.Context, address string) []byte {
	t.Helper()
	walletAuths, err := getWalletAuthsByAddress(ctx, address)
	connect.AssertEqual(t, err, nil)
	if len(walletAuths) != 1 {
		t.Fatalf("the wallet has %d rows, want 1", len(walletAuths))
	}
	return walletAuths[0].DoublePublicKey
}

// How many networks the database holds: a refused sign-up adds none.
func countWalletNetworks(ctx context.Context) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM network`).Scan(&count))
	})
	return
}

// A wallet that registered no double key, a person's or an agent's that calls the api itself, signs up and in as it
// always did, and nothing it sends later registers one. An agent that sends one believes its network asks for it, so it
// is told that this one does not, or that this server keeps none.
func TestWalletWithoutADoubleKeySignsInAsBefore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		signer := newWalletDoubleKeySigner(t)
		alone := func() *WalletAuthArgs {
			return signedAcceptanceWalletChallenge(t, ctx, signer.acceptanceWalletSigner)
		}
		withoutNetwork, notAskedFor := []*WalletAuthArgs{alone()}, errWalletDoubleKeyUnsupported
		if server.SidecarWalletDoubleKeyLinked() {
			withoutNetwork, notAskedFor = append(withoutNetwork, signer.walletAuth(t, ctx)), errWalletDoubleKeyNotHeld
		}
		// before it has a network, the wallet is told only that it has none
		for _, walletAuth := range withoutNetwork {
			if result, err := handleLoginWallet(walletAuth, ctx); err != nil || result.Network != nil || result.WalletAuth == nil {
				t.Fatalf("a wallet with no network = %+v, %v", result, err)
			}
		}
		created, err := NetworkCreate(NetworkCreateArgs{NetworkName: "no-double-key", Terms: true, WalletAuth: alone()}, session.Testing_CreateClientSession(ctx, nil))
		if err != nil || created.Error != nil {
			t.Fatal(err, created)
		}
		for range 2 {
			if result, err := handleLoginWallet(alone(), ctx); err != nil || result.Network == nil || result.Network.ByJwt == "" {
				t.Fatalf("sign-in by the wallet alone = %+v, %v", result, err)
			}
			if result, err := handleLoginWallet(signer.walletAuth(t, ctx), ctx); err == nil || err.Error() != notAskedFor.Error() {
				t.Fatalf("sign-in with a double key it never registered = %+v, %v", result, err)
			}
		}
		if key := heldWalletDoubleKey(t, ctx, signer.address); key != nil {
			t.Fatalf("the wallet's row holds a double key of %d bytes", len(key))
		}
	})
}

// The table both the challenge's use and the row that signs in go by.
func TestCheckWalletDoubleKey(t *testing.T) {
	held, other := []byte{1, 2}, []byte{1, 3}
	for _, test := range []struct {
		held, sent []byte
		want       error
	}{
		{},
		{held: held, sent: held},
		{held: held, want: errWalletDoubleSignatureRequired},
		{held: held, sent: other, want: errWalletDoubleSignature},
		{sent: held, want: errWalletDoubleKeyNotHeld},
	} {
		if err := checkWalletDoubleKey(test.held, test.sent); !errors.Is(err, test.want) {
			t.Fatalf("held %v, sent %v = %v, want %v", test.held, test.sent, err, test.want)
		}
	}
	// what is missing is named
	for _, name := range []string{"wallet_auth.double_public_key", "wallet_auth.double_signature"} {
		if !strings.Contains(errWalletDoubleSignatureRequired.Error(), name) {
			t.Fatalf("%q does not name %s", errWalletDoubleSignatureRequired, name)
		}
	}
}
