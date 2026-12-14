package controller

// §5.15's GET /sidecar/signing-key/<hex hash> (owner decision 821; D-TEAM-44): the whole signing key some
// admission, binding or base of the caller's network names, by its hash (§6.9). Client class under GET
// /sidecar/identity's caller rule, on the strict_exp and forwarding lists beside it (api/route_authz.go). The
// look-up reads the caller's own network alone (question sig-plan-key-lookup-scope): a hash only names a key,
// not a network, so a shared network's keys are asked of that network's own readers. The caller checks that
// the bytes hash to what it asked for, so api stays untrusted; an unknown hash is 404, and a found key is
// cacheable for a year, since its bytes can never change.

import (
	"encoding/hex"
	"fmt"
	"net/http"

	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The Cache-Control of a found key: a year, private to the bearer's network, never revalidated.
const SidecarSigningKeyCacheControl = "private, max-age=31536000, immutable"

// GET /sidecar/signing-key's answer: the key's bytes, standard base64 in JSON.
type GetSidecarSigningKeyResult struct {
	SigningKey []byte `json:"signing_key"`
}

// Parses the path's hash: exactly 64 lowercase or uppercase hex digits.
func ParseSidecarSigningKeyHash(hexHash string) ([bridge.SigningKeyHashSize]byte, bool) {
	var hash [bridge.SigningKeyHashSize]byte
	if len(hexHash) != 2*bridge.SigningKeyHashSize {
		return hash, false
	}
	if _, err := hex.Decode(hash[:], []byte(hexHash)); err != nil {
		return hash, false
	}
	return hash, true
}

// GET /sidecar/signing-key/<hex hash>: 404 for a hash the caller's network names no key by.
func GetSidecarSigningKey(hash [bridge.SigningKeyHashSize]byte, clientSession *session.ClientSession) (*GetSidecarSigningKeyResult, error) {
	if !server.SidecarMg1Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, sidecarIdentityUnavailableMessage)
	}
	publicKey, err := model.GetSidecarSigningKey(clientSession.Ctx, clientSession.ByJwt.NetworkId, hash)
	if err != nil {
		return nil, fmt.Errorf("%d The network's keys are not readable now.", http.StatusServiceUnavailable)
	}
	if publicKey == nil {
		return nil, fmt.Errorf("%d No such signing key.", http.StatusNotFound)
	}
	return &GetSidecarSigningKeyResult{SigningKey: publicKey}, nil
}
