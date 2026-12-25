package model

// The wallet-auth ed25519 verifiers refuse a small-order wallet key. Before
// connect/protocol.VerifyEd25519, VerifySolanaSignature (solana-go, which
// verifies like crypto/ed25519) and the ed25519 branch of
// VerifyBittensorSignature accepted the identity key with R = B, S = 1 over
// any message: a wallet whose signature anyone can make, since no one holds
// its private key.

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"testing"

	"github.com/solana-foundation/solana-go/v2"
	"github.com/urfoundation/sn/v2026/ss58"
)

// The identity key, and a signature crypto/ed25519 accepts under it over any
// message.
func walletTestIdentityKeyForgery() ([32]byte, []byte) {
	publicKey := [32]byte{0x01}
	signature := make([]byte, ed25519.SignatureSize)
	signature[0] = 0x58
	for i := 1; i < 32; i += 1 {
		signature[i] = 0x66
	}
	signature[32] = 0x01
	return publicKey, signature
}

func TestVerifySolanaSignatureRefusesSmallOrderKey(t *testing.T) {
	publicKey, signature := walletTestIdentityKeyForgery()
	address := solana.PublicKeyFromBytes(publicKey[:]).String()
	message := FormatWalletAuthChallengeMessage("synthetic-challenge", 1_800_000_000)
	if !ed25519.Verify(ed25519.PublicKey(publicKey[:]), []byte(message), signature) {
		t.Fatalf("crypto/ed25519 no longer accepts the identity-key forgery")
	}
	for _, blockchain := range []string{"", "solana", "SOL"} {
		valid, err := VerifySignature(blockchain, address, message, base64.StdEncoding.EncodeToString(signature))
		if err != nil || valid {
			t.Fatalf("%q: the identity wallet verifies a forged signature: %t, %v", blockchain, valid, err)
		}
	}

	// a generated wallet still signs in
	seed := sha256.Sum256([]byte("synthetic solana wallet seed"))
	privateKey := ed25519.NewKeyFromSeed(seed[:])
	generatedAddress := solana.PublicKeyFromBytes(privateKey.Public().(ed25519.PublicKey)).String()
	valid, err := VerifySolanaSignature(generatedAddress, message, base64.StdEncoding.EncodeToString(ed25519.Sign(privateKey, []byte(message))))
	if err != nil || !valid {
		t.Fatalf("a generated wallet does not verify: %t, %v", valid, err)
	}
}

func TestVerifyBittensorSignatureRefusesSmallOrderKey(t *testing.T) {
	publicKey, signature := walletTestIdentityKeyForgery()
	address, err := ss58.Encode(publicKey, ss58.BittensorPrefix)
	if err != nil {
		t.Fatal(err)
	}
	message := FormatWalletAuthChallengeMessage("synthetic-challenge", 1_800_000_000)
	// the signature's high bit is clear, so it takes the ed25519 branch
	for _, encoded := range []string{hex.EncodeToString(signature), "0x" + hex.EncodeToString(signature)} {
		valid, err := VerifySignature("tao", address, message, encoded)
		if err != nil || valid {
			t.Fatalf("the identity coldkey verifies a forged signature: %t, %v", valid, err)
		}
	}

	// a generated ed25519 coldkey still signs in, wrapped or raw
	seed := sha256.Sum256([]byte("synthetic bittensor coldkey seed"))
	privateKey := ed25519.NewKeyFromSeed(seed[:])
	generatedAddress, err := ss58.Encode([32]byte(privateKey.Public().(ed25519.PublicKey)), ss58.BittensorPrefix)
	if err != nil {
		t.Fatal(err)
	}
	for _, signed := range [][]byte{[]byte(message), []byte("<Bytes>" + message + "</Bytes>")} {
		valid, err := VerifyBittensorSignature(generatedAddress, message, hex.EncodeToString(ed25519.Sign(privateKey, signed)))
		if err != nil || !valid {
			t.Fatalf("a generated ed25519 coldkey does not verify: %t, %v", valid, err)
		}
	}
}
