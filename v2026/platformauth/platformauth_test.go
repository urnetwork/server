package platformauth

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A test key from a fixed seed: seedByte, seedByte+1, ...
func testKey(t *testing.T, seedByte byte) *mldsa.PrivateKey {
	t.Helper()
	seed := make([]byte, mldsa.PrivateKeySize)
	for i := range seed {
		seed[i] = seedByte + byte(i)
	}
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func testRoots(t *testing.T, keys ...*mldsa.PrivateKey) *protocol.PlatformRoots {
	t.Helper()
	rootKeys := []protocol.PlatformRootKey{}
	for _, key := range keys {
		rootKeys = append(rootKeys, protocol.PlatformRootKey{Kind: protocol.PlatformKeyKindMlDsa87, PublicKey: key.PublicKey().Bytes()})
	}
	roots, err := protocol.NewPlatformRoots(rootKeys...)
	if err != nil {
		t.Fatal(err)
	}
	return roots
}

// A synthetic wrapping secret. Test only.
var testWrapSecret = bytes.Repeat([]byte{0x5c}, 32)

// The issue at 00:25Z of the test day, in the daily window.
var testIssueNow = time.Date(2026, 12, 9, 0, 25, 0, 0, time.UTC)

// A sealed seed opens only for its own host and certificate, under its own
// secret.
func TestWrappedSeedOpensOnlyForItsHostAndCertificate(t *testing.T) {
	seed := bytes.Repeat([]byte{0x11}, 32)
	hash := [protocol.PlatformCertificateHashSize]byte{0x01}
	wrapped, err := WrapServerKeySeed(testWrapSecret, "test-edge-1", hash, seed)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wrapped, seed) {
		t.Fatal("the sealed seed holds the seed")
	}
	opened, err := UnwrapServerKeySeed(testWrapSecret, "test-edge-1", hash, wrapped)
	if err != nil || !bytes.Equal(opened, seed) {
		t.Fatalf("the seed did not open for its host: %v", err)
	}
	otherHash := hash
	otherHash[0] = 0x02
	for _, c := range []struct {
		secret []byte
		host   string
		hash   [protocol.PlatformCertificateHashSize]byte
	}{
		{secret: testWrapSecret, host: "test-edge-2", hash: hash},
		{secret: testWrapSecret, host: "test-edge-1", hash: otherHash},
		{secret: bytes.Repeat([]byte{0x5d}, 32), host: "test-edge-1", hash: hash},
	} {
		if _, err := UnwrapServerKeySeed(c.secret, c.host, c.hash, wrapped); err == nil {
			t.Errorf("the seed opened for %s", c.host)
		}
	}
}

// A root file loads only when its key id is the id of its seed's key; its
// errors never hold the seed.
func TestRootFileIsCheckedByItsKeyId(t *testing.T) {
	root := testKey(t, 0x01)
	contents, err := EncodeRootFile(root, "# test\n")
	if err != nil {
		t.Fatal(err)
	}
	loaded, keyId, err := parseRoot(contents)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Equal(root) {
		t.Fatal("the loaded root differs")
	}
	wantKeyId, _ := protocol.PlatformKeyId(protocol.PlatformKeyKindMlDsa87, root.PublicKey().Bytes())
	if keyId != wantKeyId {
		t.Fatal("key id differs")
	}
	other := testKey(t, 0x81)
	otherKeyId, _ := protocol.PlatformKeyId(protocol.PlatformKeyKindMlDsa87, other.PublicKey().Bytes())
	swapped := strings.Replace(string(contents), hex.EncodeToString(wantKeyId[:]), hex.EncodeToString(otherKeyId[:]), 1)
	_, _, err = parseRoot([]byte(swapped))
	if err == nil {
		t.Fatal("a root file whose key id is another key's loaded")
	}
	if strings.Contains(err.Error(), hex.EncodeToString(root.Bytes())) {
		t.Fatal("the error holds the seed")
	}
}

// One key per host, each certified by the root for the server purpose for
// the schedule's validity, backdated, with its seed sealed for its host; the
// fronts' policy verifies a proof made with it.
func TestIssueServerKeysCertifiesOneKeyPerHost(t *testing.T) {
	root := testKey(t, 0x01)
	settings := DefaultIssueSettings()
	inserted := []*model.PlatformAuthServerKey{}
	insert := func(ctx context.Context, key *model.PlatformAuthServerKey) {
		inserted = append(inserted, key)
	}
	hosts := []string{"test-edge-1", "test-edge-2"}
	issued, err := IssueServerKeys(context.Background(), root, testWrapSecret, hosts, "test-issuer", model.PlatformAuthScheduleDaily, testIssueNow, settings, insert)
	if err != nil {
		t.Fatal(err)
	}
	if len(issued) != 2 || len(inserted) != 2 {
		t.Fatalf("issued %d, recorded %d", len(issued), len(inserted))
	}
	roots := testRoots(t, root)
	for i, key := range inserted {
		if key.Host != hosts[i] || key.Schedule != model.PlatformAuthScheduleDaily || key.IssuerHost != "test-issuer" {
			t.Fatalf("recorded %+v", key)
		}
		if !key.NotBefore.Equal(testIssueNow.Add(-settings.Backdate)) || !key.NotAfter.Equal(testIssueNow.Add(settings.Validity)) {
			t.Fatalf("dates %s %s", key.NotBefore, key.NotAfter)
		}
		verified, err := roots.VerifyCertificate(key.Certificate, protocol.PlatformKeyPurposeServer, testIssueNow, 0)
		if err != nil {
			t.Fatal(err)
		}
		hash := verified.Hash()
		if !bytes.Equal(hash[:], key.CertificateHash) {
			t.Fatal("recorded hash differs")
		}
		seed, err := UnwrapServerKeySeed(testWrapSecret, key.Host, hash, key.WrappedSeed)
		if err != nil {
			t.Fatal(err)
		}
		serverKey, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
		if err != nil {
			t.Fatal(err)
		}
		exporter := bytes.Repeat([]byte{byte(i + 1)}, protocol.PlatformAuthExporterSize)
		signature, err := protocol.SignPlatformAuthProof(serverKey, hash, protocol.PlatformServiceApi, exporter)
		if err != nil {
			t.Fatal(err)
		}
		if err := verified.VerifyProof(protocol.PlatformServiceApi, exporter, signature); err != nil {
			t.Fatalf("a proof by the issued key: %v", err)
		}
		// the other host's wrapping does not open it
		if _, err := UnwrapServerKeySeed(testWrapSecret, hosts[1-i], hash, key.WrappedSeed); err == nil {
			t.Fatal("a key opened for another host")
		}
	}
	if _, err := IssueServerKeys(context.Background(), root, testWrapSecret, nil, "test-issuer", model.PlatformAuthScheduleDaily, testIssueNow, settings, insert); err == nil {
		t.Fatal("an issue for no hosts ran")
	}
	if _, err := IssueServerKeys(context.Background(), root, testWrapSecret, hosts, "test-issuer", "weekly", testIssueNow, settings, insert); err == nil {
		t.Fatal("an unknown schedule ran")
	}
}

// The daily run issues in its window only, and once a day; a manual run
// issues at once and is labeled manual. The watch's judgment agrees.
func TestRunIssueKeepsTheDailySchedule(t *testing.T) {
	root := testKey(t, 0x01)
	settings := DefaultIssueSettings()
	var stateLock sync.Mutex
	recorded := []*model.PlatformAuthServerKey{}
	now := testIssueNow
	dependencies := &issueRunDependencies{
		loadRoot: func(path string) (rootKey, error) {
			keyId, _ := protocol.PlatformKeyId(protocol.PlatformKeyKindMlDsa87, root.PublicKey().Bytes())
			return rootKey{root: root, keyId: keyId}, nil
		},
		loadWrapSecret: func() ([]byte, error) { return testWrapSecret, nil },
		loadHosts:      func() ([]string, error) { return []string{"test-edge-1"}, nil },
		issuerHost:     func() string { return "test-issuer" },
		issues: func(ctx context.Context, since time.Time) []*model.PlatformAuthIssue {
			stateLock.Lock()
			defer stateLock.Unlock()
			issues := []*model.PlatformAuthIssue{}
			for _, key := range recorded {
				if !key.IssueTime.Before(since) {
					issues = append(issues, &model.PlatformAuthIssue{Host: key.Host, IssueTime: key.IssueTime, Schedule: key.Schedule, IssuerHost: key.IssuerHost, NotAfter: key.NotAfter})
				}
			}
			return issues
		},
		insert: func(ctx context.Context, key *model.PlatformAuthServerKey) {
			stateLock.Lock()
			defer stateLock.Unlock()
			recorded = append(recorded, key)
		},
		now: func() time.Time { return now },
	}
	if err := runIssue(context.Background(), "", false, settings, dependencies); err != nil {
		t.Fatal(err)
	}
	if err := runIssue(context.Background(), "", false, settings, dependencies); err != nil {
		t.Fatal(err)
	}
	// one run issues the host's server key and a key for each signer
	runKeyCount := 1 + len(SignerPurposes)
	if len(recorded) != runKeyCount {
		t.Fatalf("a timer that fired twice issued %d keys", len(recorded))
	}
	for _, key := range recorded {
		if !settings.Scheduled(&model.PlatformAuthIssue{Schedule: key.Schedule, IssueTime: key.IssueTime}) {
			t.Fatal("the daily issue is not the schedule's")
		}
	}

	now = testIssueNow.Add(2 * time.Hour)
	if err := runIssue(context.Background(), "", false, settings, dependencies); err == nil {
		t.Fatal("a daily run outside its window issued")
	}
	if err := runIssue(context.Background(), "", true, settings, dependencies); err != nil {
		t.Fatal(err)
	}
	if len(recorded) != 2*runKeyCount || recorded[runKeyCount].Schedule != model.PlatformAuthScheduleManual {
		t.Fatalf("a manual run recorded %v", recorded)
	}
	if settings.Scheduled(&model.PlatformAuthIssue{Schedule: recorded[runKeyCount].Schedule, IssueTime: recorded[runKeyCount].IssueTime}) {
		t.Fatal("a manual issue counts as scheduled")
	}
	// a daily label outside its window is not the schedule's either
	if settings.Scheduled(&model.PlatformAuthIssue{Schedule: model.PlatformAuthScheduleDaily, IssueTime: now}) {
		t.Fatal("a daily issue outside its window counts as scheduled")
	}
	// the next window is the next day's
	if next := settings.NextWindowStart(now); !next.Equal(time.Date(2026, 12, 10, 0, 20, 0, 0, time.UTC)) {
		t.Fatalf("next window %s", next)
	}
}

// A signer for one host over recorded keys: it signs with the host's key,
// its proof verifies against the exporter under the root, it leaves the
// certificate out for a client that holds it, it stops a margin before the
// key ends, and it never uses a key whose seed opens for another host.
func TestSignerProvesWithItsHostsKey(t *testing.T) {
	root := testKey(t, 0x01)
	settings := DefaultIssueSettings()
	recorded := map[string]*model.PlatformAuthServerKey{}
	insert := func(ctx context.Context, key *model.PlatformAuthServerKey) {
		recorded[key.Host] = key
	}
	if _, err := IssueServerKeys(context.Background(), root, testWrapSecret, []string{"test-edge-1", "test-edge-2"}, "test-issuer", model.PlatformAuthScheduleDaily, testIssueNow, settings, insert); err != nil {
		t.Fatal(err)
	}
	now := testIssueNow.Add(1 * time.Hour)
	newTestSigner := func(host string, load func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error)) *Signer {
		signerSettings := DefaultSignerSettings()
		signerSettings.ReloadInterval = time.Hour
		signer := NewSignerWithSources(t.Context(), host, signerSettings, load, func() ([]byte, error) { return testWrapSecret, nil }, func() time.Time { return now })
		<-signer.Loaded()
		return signer
	}
	signer := newTestSigner("test-edge-1", func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error) {
		return recorded[host], nil
	})
	exporter := bytes.Repeat([]byte{0x42}, protocol.PlatformAuthExporterSize)
	encoded, result := signer.Prove(exporter, protocol.PlatformServiceConnect, nil)
	if result != ProofResultSigned {
		t.Fatalf("result %s", result)
	}
	proof, err := protocol.ParsePlatformAuthProof(encoded)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := testRoots(t, root).VerifyCertificate(proof.Certificate, protocol.PlatformKeyPurposeServer, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := verified.VerifyProof(protocol.PlatformServiceConnect, exporter, proof.Signature); err != nil {
		t.Fatal(err)
	}
	// a client that holds the certificate gets the hash and the signature
	held := [][protocol.PlatformCertificateHashPrefixSize]byte{protocol.PlatformCertificateHashPrefix(verified.Hash())}
	encodedWithout, _ := signer.Prove(exporter, protocol.PlatformServiceConnect, held)
	if without, err := protocol.ParsePlatformAuthProof(encodedWithout); err != nil || without.Certificate != nil {
		t.Fatalf("a held certificate was sent: %v", err)
	}

	// a margin before the key ends, no proof
	now = recorded["test-edge-1"].NotAfter.Add(-DefaultSignerSettings().ExpiryMargin)
	if _, result := signer.Prove(exporter, protocol.PlatformServiceConnect, nil); result != ProofResultNoKey {
		t.Fatalf("a key at its margin signed: %s", result)
	}

	// another host's key, read under this host's name, is never used
	now = testIssueNow.Add(1 * time.Hour)
	crossed := newTestSigner("test-edge-1", func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error) {
		return recorded["test-edge-2"], nil
	})
	if _, result := crossed.Prove(exporter, protocol.PlatformServiceConnect, nil); result != ProofResultNoKey {
		t.Fatalf("another host's key signed: %s", result)
	}

	// a failed read leaves no key
	failing := newTestSigner("test-edge-1", func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error) {
		return nil, errors.New("synthetic read failure")
	})
	if _, result := failing.Prove(exporter, protocol.PlatformServiceConnect, nil); result != ProofResultNoKey {
		t.Fatalf("a signer without a key signed: %s", result)
	}
}

// A connection is signed for once: later requests get the kept proof; a
// request that got none leaves the next free to try.
func TestConnectionProofSignsOnce(t *testing.T) {
	connection := &ConnectionProof{}
	calls := 0
	if _, result := connection.Get(func() ([]byte, string) { calls += 1; return nil, ProofResultBusy }); result != ProofResultBusy {
		t.Fatal(result)
	}
	proof, result := connection.Get(func() ([]byte, string) { calls += 1; return []byte{1}, ProofResultSigned })
	if result != ProofResultSigned || !bytes.Equal(proof, []byte{1}) {
		t.Fatal(result)
	}
	proof, result = connection.Get(func() ([]byte, string) { calls += 1; return []byte{2}, ProofResultSigned })
	if result != ProofResultCached || !bytes.Equal(proof, []byte{1}) || calls != 2 {
		t.Fatalf("%s %v %d", result, proof, calls)
	}
}

// Every signing slot taken, a proof is skipped as busy, never queued past its
// wait.
func TestSignerSkipsWhenEverySlotIsTaken(t *testing.T) {
	root := testKey(t, 0x01)
	recorded := map[string]*model.PlatformAuthServerKey{}
	if _, err := IssueServerKeys(context.Background(), root, testWrapSecret, []string{"test-edge-1"}, "test-issuer", model.PlatformAuthScheduleDaily, testIssueNow, DefaultIssueSettings(), func(ctx context.Context, key *model.PlatformAuthServerKey) {
		recorded[key.Host] = key
	}); err != nil {
		t.Fatal(err)
	}
	signerSettings := DefaultSignerSettings()
	signerSettings.MaxConcurrentSigns = 1
	signerSettings.SignSlotWait = 0
	signer := NewSignerWithSources(t.Context(), "test-edge-1", signerSettings, func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error) {
		return recorded[host], nil
	}, func() ([]byte, error) { return testWrapSecret, nil }, func() time.Time { return testIssueNow })
	<-signer.Loaded()
	signer.slots <- struct{}{}
	if _, result := signer.Prove(bytes.Repeat([]byte{0x42}, protocol.PlatformAuthExporterSize), protocol.PlatformServiceApi, nil); result != ProofResultBusy {
		t.Fatalf("result %s", result)
	}
	<-signer.slots
	if _, result := signer.Prove(bytes.Repeat([]byte{0x42}, protocol.PlatformAuthExporterSize), protocol.PlatformServiceApi, nil); result != ProofResultSigned {
		t.Fatalf("result %s", result)
	}
}

// The front's metrics push under the stats push's grouping: no label of theirs
// is one the push reserves, which would stop every metric of the connect
// process.
func TestMetricsLabelsAreNotReserved(t *testing.T) {
	registry := prometheus.NewRegistry()
	registry.MustRegister(proofsCounter, signSecondsHistogram, keyExpiryGauge, signaturesCounter, clientOutcomesCounter)
	CountProof("test-transport", ProofResultSigned)
	signaturesCounter.WithLabelValues(SignerHost(protocol.PlatformKeyPurposeKeyHistory), ProofResultSigned).Inc()
	countClientReport(map[string]uint32{"verified": 1}, connect.ClientInfo{AppVersion: "2026.12.9", DeviceType: "android"}, testIssueNow)
	signSecondsHistogram.Observe(0.001)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if len(families) != 5 {
		t.Fatalf("%d families", len(families))
	}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if slices.Contains(server.StatsPushReservedLabelNames(), label.GetName()) {
					t.Errorf("%s has the reserved label %s", family.GetName(), label.GetName())
				}
			}
		}
	}
}
