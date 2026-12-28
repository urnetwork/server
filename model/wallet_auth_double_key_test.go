package model

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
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

// A wallet_auth over a fresh challenge that adds the wallet to an account of networkId, with both signatures.
func (self *walletDoubleKeySigner) addAuth(t testing.TB, ctx context.Context, networkId server.Id) *WalletAuthArgs {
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
		// the wallet's own signature over a challenge, and beside it another double key's
		alone := func(walletAuth *WalletAuthArgs) *WalletAuthArgs {
			return walletAuth
		}
		replaced := func(walletAuth *WalletAuthArgs) *WalletAuthArgs {
			return signWalletDoubleKey(t, walletAuth, newWalletDoubleKeySigner(t).doubleKey, signer.address, walletAuth.Message)
		}

		walletAuths, err := getWalletAuthsByAddress(ctx, signer.address)
		connect.AssertEqual(t, err, nil)
		ownerUserId := *walletAuths[0].UserId
		var ownerNetworkId server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT network_id FROM network WHERE admin_user_id = $1`, ownerUserId).Scan(&ownerNetworkId))
		})
		otherNetworkId, otherUserId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, otherNetworkId, "double-key-taker", otherUserId)

		for _, test := range []struct {
			sign func(walletAuth *WalletAuthArgs) *WalletAuthArgs
			want error
		}{
			{sign: alone, want: errWalletDoubleSignatureRequired},
			{sign: replaced, want: errWalletDoubleSignature},
		} {
			signIn := func() *WalletAuthArgs {
				return test.sign(signedAcceptanceWalletChallenge(t, ctx, signer.acceptanceWalletSigner))
			}
			// a second network, a wallet added to another account, and the same wallet added again to its own
			result, err := NetworkCreate(NetworkCreateArgs{NetworkName: "double-key-second", Terms: true, WalletAuth: signIn()}, clientSession)
			if err != nil || result.Network != nil || result.Error == nil || result.Error.Message != test.want.Error() {
				t.Fatalf("a second network = %+v, %v, want %q", result, err, test.want)
			}
			for _, account := range []struct {
				networkId server.Id
				userId    server.Id
			}{
				{networkId: otherNetworkId, userId: otherUserId},
				{networkId: ownerNetworkId, userId: ownerUserId},
			} {
				// each add over a challenge issued to its own network for it
				walletAuth := test.sign(signedAddWalletChallengeForTest(t, ctx, signer.acceptanceWalletSigner, account.networkId))
				err := addWalletAuth(&AddWalletAuthArgs{UserId: account.userId, WalletAuth: walletAuth, NetworkId: account.networkId}, ctx)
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
		if err := addWalletAuth(&AddWalletAuthArgs{UserId: ownerUserId, WalletAuth: signer.addAuth(t, ctx, ownerNetworkId), NetworkId: ownerNetworkId}, ctx); err != nil {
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
		if err := addWalletAuth(&AddWalletAuthArgs{UserId: userId, WalletAuth: signer.addAuth(t, ctx, networkId), NetworkId: networkId}, ctx); err != nil {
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

// A wallet that registered no double key, a person's or an agent's that calls the api itself, signs up and in as it
// always did, and nothing it sends later registers one. An agent that sends one believes its network asks for it, so it
// is told that this one does not.
func TestWalletWithoutADoubleKeySignsInAsBefore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		signer := newWalletDoubleKeySigner(t)
		alone := func() *WalletAuthArgs {
			return signedAcceptanceWalletChallenge(t, ctx, signer.acceptanceWalletSigner)
		}
		// before it has a network, the wallet is told only that it has none
		for _, walletAuth := range []*WalletAuthArgs{alone(), signer.walletAuth(t, ctx)} {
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
			if result, err := handleLoginWallet(signer.walletAuth(t, ctx), ctx); err == nil || err.Error() != errWalletDoubleKeyNotHeld.Error() {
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
