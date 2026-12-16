package controller

// The platform's post-quantum signatures beside its classical ones (G6, G8;
// connect PLATFORM-AUTH.md §11, §12, server platformauth).
//
// Two online signers, each a key a pinned platform root certified for its
// purpose, issued fresh every day by the platform-auth issuer with the front
// server keys and read by the processes that sign like a front reads its key:
//   - the key-history signer (the api): the attestation of the head of a
//     client's signed key history, made when a client with post quantum on
//     asks for its peer's history (GET /key/<client_id>/history?post_quantum=v1).
//     The history is a SHA-256 hash chain, so attesting its head covers every
//     generation, and nothing is stored: the attestation is made per answer;
//   - the extender directory signer (the api and the taskworker): the proof of
//     every directory record and revocation the operator signs, carried beside
//     the Ed25519 root signature (ExtenderRecord.PostQuantumProof), except in
//     the dns sets and the seed bundles, whose size is bounded and shared by
//     every client. A hello that asks hands out the signer's certificates in
//     date, which the proofs name.
//
// A process without a signer (no WARP_HOST, a test) signs nothing, and every
// answer is as before: the clients with post quantum on count unavailable.

import (
	"context"
	"crypto/mldsa"
	"crypto/sha256"
	"sync/atomic"

	"github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/connect/v2026"
	connectprotocol "github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/platformauth"
)

var (
	keyHistorySigner              atomic.Pointer[platformauth.Signer]
	extenderDirectorySigner       atomic.Pointer[platformauth.Signer]
	extenderDirectoryCertificates atomic.Pointer[platformauth.CertificateSet]
)

// Makes signer the process's key-history signer; nil stops attesting.
func SetKeyHistorySigner(signer *platformauth.Signer) {
	keyHistorySigner.Store(signer)
}

// Makes signer the process's extender directory signer; nil stops proving.
func SetExtenderDirectorySigner(signer *platformauth.Signer) {
	extenderDirectorySigner.Store(signer)
}

// Makes set the certificates a hello hands out; nil hands out none.
func SetExtenderDirectoryCertificates(set *platformauth.CertificateSet) {
	extenderDirectoryCertificates.Store(set)
}

// Starts the api's signers until ctx ends: the key-history signer, the
// extender directory signer and the directory certificates for the hello.
// Nothing without WARP_HOST, which only a deployed process has.
func StartApiPlatformSigners(ctx context.Context) {
	if host, err := server.Host(); err != nil || host == "" {
		return
	}
	SetKeyHistorySigner(platformauth.NewPurposeSigner(ctx, connectprotocol.PlatformKeyPurposeKeyHistory, platformauth.DefaultSignerSettings()))
	SetExtenderDirectorySigner(platformauth.NewPurposeSigner(ctx, connectprotocol.PlatformKeyPurposeExtenderDirectory, platformauth.DefaultSignerSettings()))
	SetExtenderDirectoryCertificates(platformauth.NewCertificateSet(ctx, connectprotocol.PlatformKeyPurposeExtenderDirectory, platformauth.DefaultCertificateSetSettings()))
	glog.Infof("[platformauth]signing key histories and extender directory records\n")
}

// Starts the taskworker's extender directory signer until ctx ends. Nothing
// without WARP_HOST.
func StartTaskworkerPlatformSigners(ctx context.Context) {
	if host, err := server.Host(); err != nil || host == "" {
		return
	}
	SetExtenderDirectorySigner(platformauth.NewPurposeSigner(ctx, connectprotocol.PlatformKeyPurposeExtenderDirectory, platformauth.DefaultSignerSettings()))
	glog.Infof("[platformauth]signing extender directory records\n")
}

// The post-quantum attestation of a key history's head for a client that
// asked (G6): the head's generation and the SHA-256 of its stored bytes, which
// is the content hash a client verifies the chain to, under the history's
// domain and client. The signer's certificate is left out when held names
// it. Nil without a signer, a key in date or a free signing slot, which the
// client counts unavailable.
func keyHistoryPostQuantum(
	domain protocol.ClientKeyHistoryDomain,
	clientId server.Id,
	records []model.StClientKeyHistoryRecord,
	held [][connectprotocol.PlatformCertificateHashPrefixSize]byte,
) *connect.ClientKeyHistoryPostQuantum {
	signer := keyHistorySigner.Load()
	if signer == nil || len(records) == 0 {
		return nil
	}
	domainDigest, err := domain.Digest()
	if err != nil {
		return nil
	}
	head := records[len(records)-1]
	attestation := &connectprotocol.KeyHistoryAttestation{
		DomainDigest: domainDigest,
		ClientId:     [connectprotocol.KeyHistoryClientIdSize]byte(clientId),
		Generation:   head.Registration.Generation,
		HeadHash:     sha256.Sum256(head.RegistrationBytes),
	}
	signedBy, signature, _ := signer.Sign(func(privateKey *mldsa.PrivateKey, certificateHash [connectprotocol.PlatformCertificateHashSize]byte) ([]byte, error) {
		return connectprotocol.SignKeyHistoryAttestation(privateKey, certificateHash, attestation)
	})
	if signedBy == nil {
		return nil
	}
	postQuantum := &connect.ClientKeyHistoryPostQuantum{
		CertificateHash: signedBy.CertificateHash[:],
		Signature:       signature,
	}
	if !connect.PlatformCertificateHeld(held, signedBy.CertificateHash) {
		postQuantum.Certificate = signedBy.Certificate
	}
	return postQuantum
}

// The post-quantum proof of one directory record or revocation body (G8), or
// nil without a signer, a key in date or a free signing slot.
func extenderDirectoryProof(kind uint8, body []byte) []byte {
	signer := extenderDirectorySigner.Load()
	if signer == nil {
		return nil
	}
	signedBy, proof, _ := signer.Sign(func(privateKey *mldsa.PrivateKey, certificateHash [connectprotocol.PlatformCertificateHashSize]byte) ([]byte, error) {
		return connectprotocol.SignExtenderDirectoryProof(privateKey, certificateHash, kind, body)
	})
	if signedBy == nil {
		return nil
	}
	return proof
}
