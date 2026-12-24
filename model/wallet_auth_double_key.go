package model

// The double key beside a sign-in wallet (sidecar DESIGN.md §2.6; DESIGN-MCP.md §51.5; CO-148, owner decision 821).
//
// An agent signs itself up with its own wallet key and no person, and a Solana or Bittensor wallet signs with a 256-bit
// curve alone. So `ur signup --agent` sends a double key too, Ed25519 and ML-DSA-65 (D-PROTO-27), and the wallet's row
// keeps its public key. From then on UseWalletAuthChallenge, which every way in by a wallet passes, asks for that key's
// signature over the same single-use challenge beside the wallet's own:
//
//	POST /auth/login            wallet_auth
//	POST /auth/network-create   wallet_auth
//	POST /auth/add-auth         wallet_auth, a wallet added as a sign-in method
//	POST /sn/wallet             the same challenge over a payout coldkey
//
// The other statements a chain key signs open no network, only change the one whose session sends them, and stay on the
// chain's key: a payout wallet's consents (controller/sn_*_wallet_consent.go), a gamma deposit's claim (gamma_claim.go)
// and the Seeker holder's mark (account_wallet_controller.go).
//
// The key is written with the wallet's row and never changed: a wallet proves nothing about it by its own signature
// alone. It goes with the row, which a signed-in session removes (RemoveAuth) and no wallet signature does.
//
// A wallet that registered none signs in as before, on its chain's key.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// The refusals. Each comes only after the wallet's own signature verified, so whoever reads one could have read from
// today's answers whether the wallet has a network.
var (
	// the wallet's network holds a double key and the request signs with none
	errWalletDoubleSignatureRequired = errors.New("401 This wallet signs in with two signatures: its own and its double key's. Send wallet_auth.double_public_key and wallet_auth.double_signature too.")
	// a double signature that does not verify, or by another key than the one the wallet's network holds
	errWalletDoubleSignature = errors.New("401 The double signature is not this wallet's double key's over this challenge.")
	// one half of the pair without the other
	errWalletDoubleSignaturePair = errors.New("400 wallet_auth.double_public_key and wallet_auth.double_signature come together.")
	errWalletDoubleEncoding      = errors.New("400 invalid double signature encoding")
	// a double key sent for a wallet whose network holds none: the caller believes the network asks for both
	errWalletDoubleKeyNotHeld = errors.New("409 This wallet's network holds no double key, so it does not ask for one.")
	// this server's database has no place for one yet
	errWalletDoubleKeyUnsupported = errors.New("400 This server keeps no double key for a wallet yet.")
)

// The double key a request signs its challenge with, verified, or nil for a request that sends none. The arguments are
// wallet_auth's, base64.
func verifyWalletDoubleSignature(
	walletAddress string,
	message string,
	doublePublicKey string,
	doubleSignature string,
) ([]byte, error) {
	if doublePublicKey == "" && doubleSignature == "" {
		return nil, nil
	}
	if doublePublicKey == "" || doubleSignature == "" {
		return nil, errWalletDoubleSignaturePair
	}
	if !server.SidecarWalletDoubleKeyLinked() {
		return nil, errWalletDoubleKeyUnsupported
	}
	publicKey, err := base64.StdEncoding.DecodeString(doublePublicKey)
	if err != nil || len(publicKey) != bridge.SigningPublicKeySize {
		return nil, errWalletDoubleEncoding
	}
	signature, err := base64.StdEncoding.DecodeString(doubleSignature)
	if err != nil || len(signature) != bridge.SigningSignatureSize {
		return nil, errWalletDoubleEncoding
	}
	if err := bridge.VerifyWalletSignIn(publicKey, walletAddress, message, signature); err != nil {
		return nil, errWalletDoubleSignature
	}
	return publicKey, nil
}

// Holds a verified double key (nil for none) to the one a bound wallet's row holds (nil for none).
func checkWalletDoubleKey(heldPublicKey []byte, publicKey []byte) error {
	switch {
	case len(heldPublicKey) == 0 && len(publicKey) == 0:
		return nil
	case len(heldPublicKey) == 0:
		return errWalletDoubleKeyNotHeld
	case len(publicKey) == 0:
		return errWalletDoubleSignatureRequired
	case !bytes.Equal(heldPublicKey, publicKey):
		return errWalletDoubleSignature
	}
	return nil
}

// checkWalletDoubleKey against every row that binds the wallet, whatever its chain's label. A wallet with no row has
// nothing to hold a key to.
func checkWalletDoubleKeyInTx(ctx context.Context, tx server.PgTx, walletAddress string, publicKey []byte) error {
	if !server.SidecarWalletDoubleKeyLinked() {
		return nil
	}
	var checkErr error
	result, err := tx.Query(
		ctx,
		`
			SELECT double_public_key FROM network_user_auth_wallet
			WHERE wallet_address = $1
		`,
		walletAddress,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var heldPublicKey []byte
			server.Raise(result.Scan(&heldPublicKey))
			if checkErr == nil {
				checkErr = checkWalletDoubleKey(heldPublicKey, publicKey)
			}
		}
	})
	return checkErr
}

// Writes the verified double key of a wallet's new row, in the transaction that inserts the row.
func setWalletDoubleKeyInTx(ctx context.Context, tx server.PgTx, userId server.Id, walletAddress string, publicKey []byte) {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_user_auth_wallet SET double_public_key = $3
			WHERE user_id = $1 AND wallet_address = $2 AND double_public_key IS NULL
		`,
		userId,
		walletAddress,
		publicKey,
	))
	if tag.RowsAffected() != 1 {
		server.Raise(errors.New("the wallet's row was not there to hold its double key"))
	}
}
