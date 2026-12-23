package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"google.golang.org/protobuf/proto"

	snprotocol "github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/platformauth"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/startifact"
)

// A synthetic wrapping secret and root. Test only.
var platformSignatureTestWrapSecret = make([]byte, 32)

func platformSignatureTestRoot(t *testing.T) *mldsa.PrivateKey {
	t.Helper()
	seed := make([]byte, mldsa.PrivateKeySize)
	for i := range seed {
		seed[i] = 0x01 + byte(i)
	}
	root, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// The process's signer of purpose, over a key the root certified now (the
// clients' check reads the wall clock), set for the test and cleared after.
func setPlatformSignatureTestSigner(t *testing.T, root *mldsa.PrivateKey, purpose protocol.PlatformKeyPurpose) {
	t.Helper()
	var recorded *model.PlatformAuthServerKey
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := platformauth.IssueSignerKeys(context.Background(), root, platformSignatureTestWrapSecret, "test-issuer", model.PlatformAuthScheduleManual, now, platformauth.DefaultIssueSettings(), func(ctx context.Context, key *model.PlatformAuthServerKey) {
		if protocol.PlatformKeyPurpose(key.Purpose) == purpose {
			recorded = key
		}
	}); err != nil {
		t.Fatal(err)
	}
	settings := platformauth.DefaultSignerSettings()
	settings.ReloadInterval = time.Hour
	signer := platformauth.NewPurposeSignerWithSources(t.Context(), purpose, settings, func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error) {
		return recorded, nil
	}, func() ([]byte, error) { return platformSignatureTestWrapSecret, nil }, time.Now)
	<-signer.Loaded()
	switch purpose {
	case protocol.PlatformKeyPurposeKeyHistory:
		SetKeyHistorySigner(signer)
		t.Cleanup(func() { SetKeyHistorySigner(nil) })
	case protocol.PlatformKeyPurposeExtenderDirectory:
		SetExtenderDirectorySigner(signer)
		t.Cleanup(func() { SetExtenderDirectorySigner(nil) })
	}
}

// A client with post quantum on that pins root.
func platformSignatureTestClientPolicy(t *testing.T, root *mldsa.PrivateKey) *connect.PlatformAuthPolicy {
	t.Helper()
	roots, err := protocol.NewPlatformRoots(protocol.PlatformRootKey{Kind: protocol.PlatformKeyKindMlDsa87, PublicKey: root.PublicKey().Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	policy := connect.NewPlatformAuthPolicy(roots, nil, nil, "2026.12.10", connect.DefaultPlatformAuthSettings())
	policy.SetPostQuantum(true)
	return policy
}

// The attestation of a history's head verifies where a client checks it: over
// the head's generation and the SHA-256 of its stored bytes, which is the
// content hash the client verifies the chain to. A client that holds the
// signer's certificate gets the signature alone. Without a signer there is
// none.
func TestKeyHistoryPostQuantumAttestsTheHead(t *testing.T) {
	root := platformSignatureTestRoot(t)
	domain := snprotocol.ClientKeyHistoryDomain{ChainID: 945, GenesisHash: [32]byte{1}, Netuid: 521, Coordinator: common.Address{2}, SettlementVault: common.Address{3}, DeploymentIDHash: sha256.Sum256([]byte("key-history-test")), PolicyHash: [32]byte{4}, NoID: 1}
	clientId := server.NewId()
	records := []model.StClientKeyHistoryRecord{
		{Registration: startifact.ClientKeyRegistration{Generation: 1}, RegistrationBytes: []byte(`{"generation":1}`)},
		{Registration: startifact.ClientKeyRegistration{Generation: 2}, RegistrationBytes: []byte(`{"generation":2}`)},
	}
	if postQuantum := keyHistoryPostQuantum(domain, clientId, records, nil); postQuantum != nil {
		t.Fatal("an attestation without a signer")
	}

	setPlatformSignatureTestSigner(t, root, protocol.PlatformKeyPurposeKeyHistory)
	postQuantum := keyHistoryPostQuantum(domain, clientId, records, nil)
	if postQuantum == nil || postQuantum.Certificate == nil {
		t.Fatalf("attestation %v", postQuantum)
	}
	domainDigest, err := domain.Digest()
	if err != nil {
		t.Fatal(err)
	}
	attestation := &protocol.KeyHistoryAttestation{
		DomainDigest: domainDigest,
		ClientId:     [16]byte(clientId),
		Generation:   2,
		HeadHash:     sha256.Sum256(records[1].RegistrationBytes),
	}
	policy := platformSignatureTestClientPolicy(t, root)
	if err := policy.CheckKeyHistoryAttestation(attestation, postQuantum); err != nil || policy.Stats().Outcomes["history_verified"] != 1 {
		t.Fatalf("the attestation: %v %v", err, policy.Stats().Outcomes)
	}
	// generation 1's head is not what was attested
	generationOne := *attestation
	generationOne.Generation = 1
	generationOne.HeadHash = sha256.Sum256(records[0].RegistrationBytes)
	policy.CheckKeyHistoryAttestation(&generationOne, postQuantum)
	if policy.Stats().Outcomes["history_signature"] != 1 {
		t.Fatalf("another head verified: %v", policy.Stats().Outcomes)
	}

	held := [][protocol.PlatformCertificateHashPrefixSize]byte{protocol.PlatformCertificateHashPrefix([32]byte(postQuantum.CertificateHash))}
	withoutCertificate := keyHistoryPostQuantum(domain, clientId, records, held)
	if withoutCertificate == nil || withoutCertificate.Certificate != nil {
		t.Fatalf("a held certificate was sent: %v", withoutCertificate)
	}
	if err := policy.CheckKeyHistoryAttestation(attestation, withoutCertificate); err != nil || policy.Stats().Outcomes["history_verified"] != 2 {
		t.Fatalf("the attestation on a held certificate: %v %v", err, policy.Stats().Outcomes)
	}
	if keyHistoryPostQuantum(domain, clientId, nil, nil) != nil {
		t.Fatal("an empty history was attested")
	}
}

// With a directory signer, a signed record and revocation carry its proof of
// the body, in the record and in the gossip message, and a client with post
// quantum on verifies it; the dns and seed signers' records carry none, and
// without a signer no record does.
func TestSignExtenderRecordCarriesTheDirectoryProof(t *testing.T) {
	root := platformSignatureTestRoot(t)
	rootPublicKey, rootPrivateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	config := &ExtenderConfig{
		NetworkHost: testExtenderNetworkHost,
	}
	extender := &model.NetworkExtender{
		ExtenderId: server.NewId(),
		PublicKey:  rootPublicKey,
		DnsPort:    connect.ExtenderDnsPort,
		DnsTld:     connect.DefaultExtenderDnsTld,
	}
	issueTime := time.Now()

	plain, _, err := SignExtenderRecord(config, rootPrivateKey, extender, nil, issueTime)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain.PostQuantumProof) != 0 {
		t.Fatal("a record carries a proof without a signer")
	}

	setPlatformSignatureTestSigner(t, root, protocol.PlatformKeyPurposeExtenderDirectory)
	record, message, err := SignExtenderRecord(config, rootPrivateKey, extender, nil, issueTime)
	if err != nil {
		t.Fatal(err)
	}
	if len(record.PostQuantumProof) == 0 {
		t.Fatal("the record carries no proof")
	}
	gossipMessage := &protocol.ExtenderGossipMessage{}
	if err := proto.Unmarshal(message, gossipMessage); err != nil {
		t.Fatal(err)
	}
	if string(gossipMessage.GetRecord().PostQuantumProof) != string(record.PostQuantumProof) {
		t.Fatal("the gossip message carries another proof")
	}
	if _, err := connect.NewExtenderRootKeySet(rootPublicKey).VerifyRecord(record); err != nil {
		t.Fatalf("the root signature: %v", err)
	}
	revocation, _, err := SignExtenderRevocation(config, rootPrivateKey, extender, issueTime)
	if err != nil {
		t.Fatal(err)
	}

	proof, err := protocol.ParseExtenderDirectoryProof(record.PostQuantumProof)
	if err != nil {
		t.Fatal(err)
	}
	certificate := func() []byte {
		set := platformauth.NewCertificateSetWithSources(t.Context(), protocol.PlatformKeyPurposeExtenderDirectory, platformauth.DefaultCertificateSetSettings(), func(ctx context.Context, at time.Time) ([][]byte, error) {
			return [][]byte{extenderDirectorySignerCertificate(t)}, nil
		}, time.Now)
		<-set.Loaded()
		return set.Certificates(nil)[0]
	}()
	if protocol.PlatformCertificateHash(certificate) != proof.CertificateHash {
		t.Fatal("the proof names another certificate")
	}
	policy := platformSignatureTestClientPolicy(t, root)
	policy.HoldSignerCertificates(protocol.PlatformKeyPurposeExtenderDirectory, [][]byte{certificate})
	if err := policy.CheckExtenderDirectoryProof(protocol.ExtenderDirectoryKindRecord, record.Body, record.PostQuantumProof); err != nil {
		t.Fatal(err)
	}
	if err := policy.CheckExtenderDirectoryProof(protocol.ExtenderDirectoryKindRevocation, revocation.Body, revocation.PostQuantumProof); err != nil {
		t.Fatal(err)
	}
	if count := policy.Stats().Outcomes["directory_verified"]; count != 2 {
		t.Fatalf("directory_verified = %d (%v)", count, policy.Stats().Outcomes)
	}

	unproved, unprovedMessage, err := SignExtenderRecordWithoutPostQuantumProof(config, rootPrivateKey, extender, nil, issueTime)
	if err != nil {
		t.Fatal(err)
	}
	if len(unproved.PostQuantumProof) != 0 {
		t.Fatal("a dns or seed record carries a proof")
	}
	if err := proto.Unmarshal(unprovedMessage, gossipMessage); err != nil || len(gossipMessage.GetRecord().PostQuantumProof) != 0 {
		t.Fatalf("a dns or seed message carries a proof: %v", err)
	}
	unprovedRevocation, _, err := SignExtenderRevocationWithoutPostQuantumProof(config, rootPrivateKey, extender, issueTime)
	if err != nil || len(unprovedRevocation.PostQuantumProof) != 0 {
		t.Fatalf("a seed revocation carries a proof: %v", err)
	}
}

// The certificate of the process's directory signer, by signing a body with
// it.
func extenderDirectorySignerCertificate(t *testing.T) []byte {
	t.Helper()
	signedBy, _, result := extenderDirectorySigner.Load().Sign(func(privateKey *mldsa.PrivateKey, certificateHash [protocol.PlatformCertificateHashSize]byte) ([]byte, error) {
		return []byte{1}, nil
	})
	if signedBy == nil {
		t.Fatalf("no signer key: %s", result)
	}
	return signedBy.Certificate
}

// A hello that asks for the directory signers' certificates gets those in
// date it does not hold; a hello that does not ask, a client with post
// quantum off, gets none.
func TestHelloHandsOutDirectoryCertificatesWhenAsked(t *testing.T) {
	rootPublicKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pop := server.Vault.PushSimpleResource("extender.yml", []byte(strings.Join([]string{
		"root_public_keys_hex:",
		"  - " + hex.EncodeToString(rootPublicKey),
		"network_host: " + testExtenderNetworkHost,
	}, "\n")))
	Testing_ResetExtenderConfig()
	t.Cleanup(func() {
		pop()
		Testing_ResetExtenderConfig()
	})

	root := platformSignatureTestRoot(t)
	setPlatformSignatureTestSigner(t, root, protocol.PlatformKeyPurposeExtenderDirectory)
	certificate := extenderDirectorySignerCertificate(t)
	set := platformauth.NewCertificateSetWithSources(t.Context(), protocol.PlatformKeyPurposeExtenderDirectory, platformauth.DefaultCertificateSetSettings(), func(ctx context.Context, at time.Time) ([][]byte, error) {
		return [][]byte{certificate}, nil
	}, time.Now)
	<-set.Loaded()
	SetExtenderDirectoryCertificates(set)
	t.Cleanup(func() { SetExtenderDirectoryCertificates(nil) })

	clientSession := session.NewLocalClientSession(t.Context(), "192.0.2.1:1", nil)
	result, err := HelloWithArgs(&HelloArgs{}, clientSession)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.ExtenderRootPublicKeys) != 1 || result.ExtenderDirectoryCertificates != nil {
		t.Fatalf("a hello that did not ask got %d root keys, %d certificates", len(result.ExtenderRootPublicKeys), len(result.ExtenderDirectoryCertificates))
	}
	result, err = HelloWithArgs(&HelloArgs{PostQuantum: true}, clientSession)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.ExtenderDirectoryCertificates) != 1 || string(result.ExtenderDirectoryCertificates[0]) != string(certificate) {
		t.Fatalf("a hello that asked got %d certificates", len(result.ExtenderDirectoryCertificates))
	}
	held := [][protocol.PlatformCertificateHashPrefixSize]byte{protocol.PlatformCertificateHashPrefix(protocol.PlatformCertificateHash(certificate))}
	result, err = HelloWithArgs(&HelloArgs{PostQuantum: true, HeldCertificateHashPrefixes: held}, clientSession)
	if err != nil {
		t.Fatal(err)
	}
	if result.ExtenderDirectoryCertificates != nil {
		t.Fatal("a held certificate was handed out")
	}
}
