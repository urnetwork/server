package platformauth

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026/model"
)

// The issue's records of the signer keys at the test's issue time, by purpose.
func testIssueSignerKeys(t *testing.T, root *mldsa.PrivateKey) map[protocol.PlatformKeyPurpose]*model.PlatformAuthServerKey {
	t.Helper()
	return testIssueSignerKeysAt(t, root, testIssueNow)
}

// The same, issued at issueTime.
func testIssueSignerKeysAt(t *testing.T, root *mldsa.PrivateKey, issueTime time.Time) map[protocol.PlatformKeyPurpose]*model.PlatformAuthServerKey {
	t.Helper()
	recorded := map[protocol.PlatformKeyPurpose]*model.PlatformAuthServerKey{}
	issued, err := IssueSignerKeys(context.Background(), root, testWrapSecret, "test-issuer", model.PlatformAuthScheduleDaily, issueTime, DefaultIssueSettings(), func(ctx context.Context, key *model.PlatformAuthServerKey) {
		recorded[protocol.PlatformKeyPurpose(key.Purpose)] = key
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(issued) != len(SignerPurposes) || len(recorded) != len(SignerPurposes) {
		t.Fatalf("issued %d, recorded %d", len(issued), len(recorded))
	}
	return recorded
}

// A signer of purpose over the recorded keys, at now.
func newTestPurposeSigner(t *testing.T, purpose protocol.PlatformKeyPurpose, load func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error), now func() time.Time) *Signer {
	t.Helper()
	settings := DefaultSignerSettings()
	settings.ReloadInterval = time.Hour
	signer := NewPurposeSignerWithSources(t.Context(), purpose, settings, load, func() ([]byte, error) { return testWrapSecret, nil }, now)
	<-signer.Loaded()
	return signer
}

// A client with post quantum on that pins root. Its clock is the wall clock.
func newTestClientPolicy(t *testing.T, root *mldsa.PrivateKey) *connect.PlatformAuthPolicy {
	t.Helper()
	policy := connect.NewPlatformAuthPolicy(testRoots(t, root), nil, nil, "2026.12.10", connect.DefaultPlatformAuthSettings())
	policy.SetPostQuantum(true)
	return policy
}

// The issue certifies one key for each signer purpose, under the purpose's
// name, for that purpose alone, for 72 hours from an hour back, with its seed
// sealed for the name and the certificate.
func TestIssueSignerKeysCertifiesOneKeyPerPurpose(t *testing.T) {
	root := testKey(t, 0x01)
	recorded := testIssueSignerKeys(t, root)
	for _, purpose := range SignerPurposes {
		key := recorded[purpose]
		if key == nil {
			t.Fatalf("no %s key", protocol.PlatformKeyPurposeName(purpose))
		}
		if key.Host != SignerHost(purpose) || key.Host != protocol.PlatformKeyPurposeName(purpose) || key.Schedule != model.PlatformAuthScheduleDaily {
			t.Fatalf("recorded %s under %s, %s", protocol.PlatformKeyPurposeName(purpose), key.Host, key.Schedule)
		}
		verified, err := testRoots(t, root).VerifyCertificate(key.Certificate, purpose, testIssueNow, 0)
		if err != nil {
			t.Fatalf("%s: %v", protocol.PlatformKeyPurposeName(purpose), err)
		}
		if _, err := testRoots(t, root).VerifyCertificate(key.Certificate, protocol.PlatformKeyPurposeServer, testIssueNow, 0); err == nil {
			t.Fatalf("a %s key is certified as a server key", protocol.PlatformKeyPurposeName(purpose))
		}
		certificate := verified.Certificate()
		if !certificate.NotBefore.Equal(testIssueNow.Add(-1*time.Hour)) || !certificate.NotAfter.Equal(testIssueNow.Add(72*time.Hour)) {
			t.Fatalf("%s dates %s to %s", protocol.PlatformKeyPurposeName(purpose), certificate.NotBefore, certificate.NotAfter)
		}
		seed, err := UnwrapServerKeySeed(testWrapSecret, SignerHost(purpose), verified.Hash(), key.WrappedSeed)
		if err != nil {
			t.Fatal(err)
		}
		signerKey, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
		if err != nil || !bytes.Equal(signerKey.PublicKey().Bytes(), certificate.PublicKey) {
			t.Fatalf("the %s seed is not the certificate's key", protocol.PlatformKeyPurposeName(purpose))
		}
	}
}

// A daily run issues the server keys and the signer keys together, once.
func TestRunIssueIssuesTheSignerKeysWithTheServerKeys(t *testing.T) {
	root := testKey(t, 0x01)
	recorded := []*model.PlatformAuthServerKey{}
	dependencies := &issueRunDependencies{
		loadRoot: func(path string) (rootKey, error) {
			keyId, _ := protocol.PlatformKeyId(protocol.PlatformKeyKindMlDsa87, root.PublicKey().Bytes())
			return rootKey{root: root, keyId: keyId}, nil
		},
		loadWrapSecret: func() ([]byte, error) { return testWrapSecret, nil },
		loadHosts:      func() ([]string, error) { return []string{"test-edge-1", "test-edge-2"}, nil },
		issuerHost:     func() string { return "test-issuer" },
		issues: func(ctx context.Context, since time.Time) []*model.PlatformAuthIssue {
			issues := []*model.PlatformAuthIssue{}
			for _, key := range recorded {
				issues = append(issues, &model.PlatformAuthIssue{Host: key.Host, Purpose: key.Purpose, IssueTime: key.IssueTime, Schedule: key.Schedule})
			}
			return issues
		},
		insert: func(ctx context.Context, key *model.PlatformAuthServerKey) {
			recorded = append(recorded, key)
		},
		now: func() time.Time { return testIssueNow },
	}
	for range 2 {
		if err := runIssue(context.Background(), "", false, DefaultIssueSettings(), dependencies); err != nil {
			t.Fatal(err)
		}
	}
	purposeCounts := map[int]int{}
	for _, key := range recorded {
		purposeCounts[key.Purpose] += 1
	}
	if len(recorded) != 4 || purposeCounts[int(protocol.PlatformKeyPurposeServer)] != 2 || purposeCounts[int(protocol.PlatformKeyPurposeKeyHistory)] != 1 || purposeCounts[int(protocol.PlatformKeyPurposeExtenderDirectory)] != 1 {
		t.Fatalf("two daily runs recorded %v", purposeCounts)
	}
}

// The key-history signer's attestation and the directory signer's proof
// verify where a client with post quantum on checks them, under the pinned
// root. The client's clock is the wall clock, so the keys are issued now.
func TestPurposeSignersSignWhatClientsVerify(t *testing.T) {
	root := testKey(t, 0x01)
	issueTime := time.Now().UTC().Truncate(time.Second)
	recorded := testIssueSignerKeysAt(t, root, issueTime)
	now := issueTime
	load := func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error) {
		for _, key := range recorded {
			if key.Host == host {
				return key, nil
			}
		}
		return nil, nil
	}
	policy := newTestClientPolicy(t, root)

	historySigner := newTestPurposeSigner(t, protocol.PlatformKeyPurposeKeyHistory, load, func() time.Time { return now })
	attestation := &protocol.KeyHistoryAttestation{Generation: 2}
	attestation.HeadHash[0] = 0x01
	signedBy, signature, result := historySigner.Sign(func(privateKey *mldsa.PrivateKey, certificateHash [protocol.PlatformCertificateHashSize]byte) ([]byte, error) {
		return protocol.SignKeyHistoryAttestation(privateKey, certificateHash, attestation)
	})
	if result != ProofResultSigned {
		t.Fatalf("result %s", result)
	}
	err := policy.CheckKeyHistoryAttestation(attestation, &connect.ClientKeyHistoryPostQuantum{
		Certificate:     signedBy.Certificate,
		CertificateHash: signedBy.CertificateHash[:],
		Signature:       signature,
	})
	if err != nil || policy.Stats().Outcomes["history_verified"] != 1 {
		t.Fatalf("the attestation: %v %v", err, policy.Stats().Outcomes)
	}

	directorySigner := newTestPurposeSigner(t, protocol.PlatformKeyPurposeExtenderDirectory, load, func() time.Time { return now })
	body := []byte("a record body")
	signedBy, proof, result := directorySigner.Sign(func(privateKey *mldsa.PrivateKey, certificateHash [protocol.PlatformCertificateHashSize]byte) ([]byte, error) {
		return protocol.SignExtenderDirectoryProof(privateKey, certificateHash, protocol.ExtenderDirectoryKindRecord, body)
	})
	if result != ProofResultSigned {
		t.Fatalf("result %s", result)
	}
	policy.HoldSignerCertificates(protocol.PlatformKeyPurposeExtenderDirectory, [][]byte{signedBy.Certificate})
	if err := policy.CheckExtenderDirectoryProof(protocol.ExtenderDirectoryKindRecord, body, proof); err != nil || policy.Stats().Outcomes["directory_verified"] != 1 {
		t.Fatalf("the proof: %v %v", err, policy.Stats().Outcomes)
	}
}

// A signer never signs with a key of another purpose, whatever is recorded
// under its name, and without a key it signs nothing.
func TestPurposeSignerUsesOnlyItsPurposesKey(t *testing.T) {
	root := testKey(t, 0x01)
	recorded := testIssueSignerKeys(t, root)
	frontKeys := map[string]*model.PlatformAuthServerKey{}
	if _, err := IssueServerKeys(context.Background(), root, testWrapSecret, []string{SignerHost(protocol.PlatformKeyPurposeKeyHistory)}, "test-issuer", model.PlatformAuthScheduleDaily, testIssueNow, DefaultIssueSettings(), func(ctx context.Context, key *model.PlatformAuthServerKey) {
		frontKeys[key.Host] = key
	}); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return testIssueNow.Add(1 * time.Hour) }
	sign := func(signer *Signer) string {
		_, _, result := signer.Sign(func(privateKey *mldsa.PrivateKey, certificateHash [protocol.PlatformCertificateHashSize]byte) ([]byte, error) {
			return []byte{1}, nil
		})
		return result
	}
	for _, other := range []*model.PlatformAuthServerKey{
		// the directory's key, read under the key history's name
		recorded[protocol.PlatformKeyPurposeExtenderDirectory],
		// a server key sealed under the key history's name
		frontKeys[SignerHost(protocol.PlatformKeyPurposeKeyHistory)],
	} {
		signer := newTestPurposeSigner(t, protocol.PlatformKeyPurposeKeyHistory, func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error) {
			return other, nil
		}, now)
		if result := sign(signer); result != ProofResultNoKey {
			t.Fatalf("a key of purpose %d signed: %s", other.Purpose, result)
		}
	}
	empty := newTestPurposeSigner(t, protocol.PlatformKeyPurposeKeyHistory, func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error) {
		return nil, nil
	}, now)
	if result := sign(empty); result != ProofResultNoKey {
		t.Fatalf("a signer without a key signed: %s", result)
	}
	var none *Signer
	if result := sign(none); result != ProofResultNoKey {
		t.Fatalf("a nil signer signed: %s", result)
	}
}

// Every signing slot taken, a signature is skipped as busy.
func TestPurposeSignerSkipsWhenEverySlotIsTaken(t *testing.T) {
	root := testKey(t, 0x01)
	recorded := testIssueSignerKeys(t, root)
	settings := DefaultSignerSettings()
	settings.MaxConcurrentSigns = 1
	settings.SignSlotWait = 0
	signer := NewPurposeSignerWithSources(t.Context(), protocol.PlatformKeyPurposeExtenderDirectory, settings, func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error) {
		return recorded[protocol.PlatformKeyPurposeExtenderDirectory], nil
	}, func() ([]byte, error) { return testWrapSecret, nil }, func() time.Time { return testIssueNow })
	<-signer.Loaded()
	sign := func() string {
		_, _, result := signer.Sign(func(privateKey *mldsa.PrivateKey, certificateHash [protocol.PlatformCertificateHashSize]byte) ([]byte, error) {
			return protocol.SignExtenderDirectoryProof(privateKey, certificateHash, protocol.ExtenderDirectoryKindRecord, []byte("a record body"))
		})
		return result
	}
	signer.slots <- struct{}{}
	if result := sign(); result != ProofResultBusy {
		t.Fatalf("result %s", result)
	}
	<-signer.slots
	if result := sign(); result != ProofResultSigned {
		t.Fatalf("result %s", result)
	}
}

// The hello's set hands out the certificates still in date, less those the
// client holds.
func TestCertificateSetHandsOutCertificatesInDate(t *testing.T) {
	root := testKey(t, 0x01)
	recorded := testIssueSignerKeys(t, root)
	current := recorded[protocol.PlatformKeyPurposeExtenderDirectory].Certificate
	expired := []byte{}
	if _, err := IssueSignerKeys(context.Background(), root, testWrapSecret, "test-issuer", model.PlatformAuthScheduleDaily, testIssueNow.Add(-4*24*time.Hour), DefaultIssueSettings(), func(ctx context.Context, key *model.PlatformAuthServerKey) {
		if protocol.PlatformKeyPurpose(key.Purpose) == protocol.PlatformKeyPurposeExtenderDirectory {
			expired = key.Certificate
		}
	}); err != nil {
		t.Fatal(err)
	}
	set := NewCertificateSetWithSources(t.Context(), protocol.PlatformKeyPurposeExtenderDirectory, DefaultCertificateSetSettings(), func(ctx context.Context, at time.Time) ([][]byte, error) {
		return [][]byte{current, expired}, nil
	}, func() time.Time { return testIssueNow })
	<-set.Loaded()
	certificates := set.Certificates(nil)
	if len(certificates) != 1 || !bytes.Equal(certificates[0], current) {
		t.Fatalf("%d certificates in date", len(certificates))
	}
	held := [][protocol.PlatformCertificateHashPrefixSize]byte{protocol.PlatformCertificateHashPrefix(protocol.PlatformCertificateHash(current))}
	if certificates := set.Certificates(held); len(certificates) != 0 {
		t.Fatalf("a held certificate was handed out")
	}
	var none *CertificateSet
	if none.Certificates(nil) != nil {
		t.Fatal("a nil set handed out certificates")
	}
}
