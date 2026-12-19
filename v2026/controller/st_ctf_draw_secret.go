package controller

// st_ctf_draw_secret.go — the operator's draw secret of a mixed draw (sn
// CAPTURETHEFLAG-DRAW-MIX.md). Under a version 3 amendment entry each epoch's
// census commits a 32-byte draw secret by reference, and the seed mixes it
// with the drand round, so the draw does not rest on drand alone.
//
// The secret is derived, not stored: HMAC-SHA256 of st.yml's
// ctf.draw_secret_key over the deployment, the pool and the epoch. So a census
// rebuilt after a restart commits the same secret, a build that covers the
// epoch can always reveal it, and nothing but the vault holds it. Nobody
// without the key can compute an epoch's secret, and the key is fixed before
// any census it serves, so the operator does not choose a secret per epoch.
//
// The census step commits the secret's reference (stCtfCensusSecret); the
// census objects published before the commitment never include the secret.
// The build adds it to the census objects it gives ctf.Build
// (stCtfRevealSecret), which publishes it with the root, once the commitment
// is final. A shadow run reveals it after the last block a commitment could
// use. The key must not change while an epoch it committed is unrevealed: a
// build that cannot derive the committed secret stops and alerts.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/holiman/uint256"

	"github.com/urfoundation/sn/v2026/amendment"
	"github.com/urfoundation/sn/v2026/ctf"
	"github.com/urfoundation/sn/v2026/ledger"
)

const (
	// stCtfDrawSecretKeyBytes is the size of ctf.draw_secret_key.
	stCtfDrawSecretKeyBytes = 32
	// stCtfDrawSecretDomain separates the derivation from every other use of
	// an HMAC key.
	stCtfDrawSecretDomain = "urnetwork/ctf-draw-secret/v1"
)

var (
	// errStCtfNoDrawSecretKey is a mixed draw without ctf.draw_secret_key.
	errStCtfNoDrawSecretKey = errors.New("st ctf: the draw is mixed, and st.yml ctf.draw_secret_key is not set")
	// errStCtfDrawSecret is a committed census whose draw secret the key does
	// not derive: the key changed, or another key committed it.
	errStCtfDrawSecret = errors.New("st ctf: ctf.draw_secret_key does not derive the draw secret the census committed")
)

// stCtfDrawSecret derives epoch's draw secret for this deployment's CTF pool:
// HMAC-SHA256(ctf.draw_secret_key, "urnetwork/ctf-draw-secret/v1" ‖
// chain_id:u64 ‖ coordinator:20 ‖ pool_id:u64 ‖ epoch:u64).
func stCtfDrawSecret(cfg *StConfig, epoch uint64) ([]byte, error) {
	if len(cfg.Ctf.DrawSecretKey) != stCtfDrawSecretKeyBytes {
		return nil, errStCtfNoDrawSecretKey
	}
	mac := hmac.New(sha256.New, cfg.Ctf.DrawSecretKey)
	b := make([]byte, 0, len(stCtfDrawSecretDomain)+8+20+8+8)
	b = append(b, stCtfDrawSecretDomain...)
	b = binary.BigEndian.AppendUint64(b, cfg.ChainId)
	b = append(b, cfg.ContractAddress.Bytes()...)
	b = binary.BigEndian.AppendUint64(b, ctf.PoolID(cfg.NoId))
	b = binary.BigEndian.AppendUint64(b, epoch)
	mac.Write(b)
	return mac.Sum(nil), nil
}

// stCtfRules are the draw and award rules a capture the flag entry states:
// for a version 3 entry the mixed draw and its award cap, and the zero rules,
// drand alone and no cap, for a version 2 entry or none.
func stCtfRules(entry *amendment.Entry) ctf.Rules {
	if entry == nil || entry.Ctf == nil {
		return ctf.Rules{}
	}
	return ctf.NewRules(entry.Ctf.MixedDraw, entry.Ctf.AwardCapRao)
}

// stCtfCensusSecret is the draw secret epoch's census commits: nil while the
// entry in force for the epoch draws by drand alone, or none is in force. An
// entry in force that is unknown, or a mixed draw without the key, is an
// error, and the census waits.
func stCtfCensusSecret(ctx context.Context, cfg *StConfig, epoch uint64) ([]byte, error) {
	entry, err := stCtfInForce(ctx, cfg, epoch)
	if err != nil {
		return nil, err
	}
	if !stCtfRules(entry).Mixed {
		return nil, nil
	}
	return stCtfDrawSecret(cfg, epoch)
}

// stCtfRevealSecret adds epoch's draw secret to objects when the census
// header objects holds under hash commits one, so ctf.Build can draw it and
// publishes it with the root. A header that does not decode, or names no
// secret, is left to ctf.Build, which decides what the census is. A secret
// the key does not derive is an error: the build waits and alerts.
func stCtfRevealSecret(cfg *StConfig, epoch uint64, hash ledger.Ref, objects ledger.Objects) error {
	header, ok := objects[hash]
	if !ok {
		return nil
	}
	decoded, err := ctf.DecodeCensusHeader(header)
	if err != nil || decoded.Secret == nil {
		return nil
	}
	secret, err := stCtfDrawSecret(cfg, epoch)
	if err != nil {
		return fmt.Errorf("epoch %d: %w", epoch, err)
	}
	if ledger.RefOf(secret) != *decoded.Secret {
		return fmt.Errorf("%w: epoch %d commits %v", errStCtfDrawSecret, epoch, *decoded.Secret)
	}
	objects[*decoded.Secret] = secret
	return nil
}

// stCtfAwardCapString is an award cap as reports write it, "" for none.
func stCtfAwardCapString(rules ctf.Rules) string {
	if rules.AwardCap.IsZero() {
		return ""
	}
	return rules.AwardCap.Dec()
}

// stCtfParseAwardCap reads an award cap a report wrote.
func stCtfParseAwardCap(s string) (uint256.Int, error) {
	if s == "" {
		return uint256.Int{}, nil
	}
	value, err := uint256.FromDecimal(s)
	if err != nil {
		return uint256.Int{}, fmt.Errorf("st ctf: award cap %q: %w", s, err)
	}
	return *value, nil
}
