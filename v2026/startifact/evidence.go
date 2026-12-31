package startifact

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/urnetwork/server/v2026"
)

const (
	EvidenceSchema = "urnetwork-release-evidence-v1"
	// EvidenceDeploymentHistoryRunID is reserved for envelopes whose signed run
	// id is empty. Its leading underscore is path-safe but outside the signed
	// run grammar, so no named run can alias this namespace.
	EvidenceDeploymentHistoryRunID = "_deployment"
	// EvidenceLegacyDeploymentHistoryRunID is the pre-v1 empty-run directory,
	// which may also contain a formerly legal named run. It is read by exact
	// content hash only and is never used for new empty-run publication.
	EvidenceLegacyDeploymentHistoryRunID = "deployment"
)

var evidenceSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// EvidenceEnvelope is the common immutable history container used for
// deployment manifests, receipts, validator vectors, scenario assertions and
// analysis reports. Payload remains schema-specific JSON; the envelope binds
// it to one chain/deployment and an operator artifact signer.
type EvidenceEnvelope struct {
	Schema       string          `json:"schema"`
	DeploymentID string          `json:"deployment_id"`
	ChainID      uint64          `json:"chain_id"`
	GenesisHash  string          `json:"genesis_hash"`
	Netuid       uint16          `json:"netuid"`
	Kind         string          `json:"kind"`
	RunID        string          `json:"run_id,omitempty"`
	CreatedAt    string          `json:"created_at"`
	Payload      json.RawMessage `json:"payload"`
	Signer       common.Address  `json:"signer"`
	ContentHash  string          `json:"content_hash"`
	Signature    string          `json:"signature"`
}

func evidenceUnsignedBytes(e *EvidenceEnvelope) ([]byte, error) {
	copy := *e
	copy.ContentHash = ""
	copy.Signature = ""
	return json.Marshal(copy)
}

func validateEvidenceIdentity(e *EvidenceEnvelope) error {
	if e == nil || e.Schema != EvidenceSchema || e.ChainID == 0 || e.Netuid == 0 || e.Signer == (common.Address{}) {
		return errors.New("incomplete evidence identity")
	}
	if !evidenceSegment.MatchString(e.DeploymentID) || !evidenceSegment.MatchString(e.Kind) ||
		(e.RunID != "" && !evidenceSegment.MatchString(e.RunID)) {
		return errors.New("invalid evidence history segment")
	}
	if len(e.Payload) == 0 || !json.Valid(e.Payload) || strings.TrimSpace(e.CreatedAt) == "" {
		return errors.New("invalid evidence payload or creation time")
	}
	genesis := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(e.GenesisHash)), "0x")
	if len(genesis) != 64 {
		return errors.New("genesis hash must be 32-byte hex")
	}
	if _, err := hex.DecodeString(genesis); err != nil {
		return errors.New("genesis hash must be 32-byte hex")
	}
	return nil
}

func SignEvidence(e *EvidenceEnvelope, key *ecdsa.PrivateKey) error {
	if key == nil || e == nil {
		return errors.New("evidence signer or envelope is nil")
	}
	e.Schema = EvidenceSchema
	e.GenesisHash = strings.ToLower(e.GenesisHash)
	e.Signer = crypto.PubkeyToAddress(key.PublicKey)
	if err := validateEvidenceIdentity(e); err != nil {
		return err
	}
	h, err := evidenceDigestFromValidatedPayload(e)
	if err != nil {
		return err
	}
	sig, err := crypto.Sign(h[:], key)
	if err != nil {
		return err
	}
	e.ContentHash = "sha256:" + hex.EncodeToString(h[:])
	e.Signature = "0x" + hex.EncodeToString(sig)
	return nil
}

// Whether signature is in the one form SignEvidence writes: 0x and lower-case
// hex, with the recovery code 0 or 1 and a low s.
func evidenceSignatureAsSigned(signature string) bool {
	sig, err := hex.DecodeString(strings.TrimPrefix(signature, "0x"))
	return err == nil && len(sig) == crypto.SignatureLength && signature == "0x"+hex.EncodeToString(sig) &&
		crypto.ValidateSignatureValues(sig[crypto.RecoveryIDOffset], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:64]), true)
}

func VerifyEvidence(e *EvidenceEnvelope) error {
	if err := validateEvidenceIdentity(e); err != nil {
		return err
	}
	h, err := evidenceDigestFromValidatedPayload(e)
	if err != nil {
		return err
	}
	return verifyEvidenceSignature(e, h)
}

// Every caller supplies a fresh digest from its own validated payload.
func verifyEvidenceSignature(e *EvidenceEnvelope, h [sha256.Size]byte) error {
	if e.ContentHash != "sha256:"+hex.EncodeToString(h[:]) {
		return errors.New("evidence content hash mismatch")
	}
	sig, err := hex.DecodeString(strings.TrimPrefix(e.Signature, "0x"))
	// the recovery code is 0 to 3
	if err != nil || len(sig) != crypto.SignatureLength || 3 < sig[crypto.RecoveryIDOffset] {
		return errors.New("invalid evidence signature")
	}
	pub, err := crypto.SigToPub(h[:], sig)
	if err != nil || crypto.PubkeyToAddress(*pub) != e.Signer {
		return errors.New("evidence signer mismatch")
	}
	return nil
}

func EvidenceBytes(e *EvidenceEnvelope) ([]byte, error) {
	if err := validateEvidenceIdentity(e); err != nil {
		return nil, err
	}
	return evidenceBytesFromValidatedPayload(e)
}

func EvidenceHistoryPrefix(store server.BlobStore, deploymentID string, netuid uint16, kind string) (string, error) {
	if !evidenceSegment.MatchString(deploymentID) || (kind != "" && !evidenceSegment.MatchString(kind)) || netuid == 0 {
		return "", errors.New("invalid evidence history identity")
	}
	parts := []string{store.Prefix(), "st", "v1", "evidence", "history", deploymentID, fmt.Sprint(netuid)}
	if kind != "" {
		parts = append(parts, kind)
	}
	return filepath.ToSlash(filepath.Join(parts...)) + "/", nil
}

// EvidenceHistoryRunPrefix scopes an immutable history listing to exactly one
// kind and run. Run ids use the signed-envelope grammar, which deliberately
// permits dots even though several older artifact path helpers do not.
func EvidenceHistoryRunPrefix(store server.BlobStore, deploymentID string, netuid uint16, kind string, runID string) (string, error) {
	if (runID != EvidenceDeploymentHistoryRunID && !evidenceSegment.MatchString(runID)) || kind == "" {
		return "", errors.New("invalid evidence history run identity")
	}
	prefix, err := EvidenceHistoryPrefix(store, deploymentID, netuid, kind)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(filepath.Join(prefix, runID)) + "/", nil
}

// EvidenceHistoryKey derives the one immutable history object from signed
// identity fields and a validated content hash without enumerating its run.
// Its file name is always the flat <hex>.json directly under the run prefix,
// whatever layout the content route uses: the public history routes and
// their verifiers require exactly that.
func EvidenceHistoryKey(store server.BlobStore, deploymentID string, netuid uint16, kind string, runID string, contentHash string) (string, error) {
	prefix, err := EvidenceHistoryRunPrefix(store, deploymentID, netuid, kind, runID)
	if err != nil {
		return "", err
	}
	h, err := evidenceContentHashHex(contentHash)
	if err != nil {
		return "", err
	}
	return prefix + h + ".json", nil
}

func PublishEvidence(ctx context.Context, store server.BlobStore, e *EvidenceEnvelope) (*Published, error) {
	if store == nil {
		return nil, errors.New("server/blob store is unavailable")
	}
	prepared, err := PrepareEvidence(e)
	if err != nil {
		return nil, err
	}
	return prepared.Publish(ctx, store)
}
