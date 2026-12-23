package work

import (
	"context"
	"crypto/mldsa"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/platformauth"
)

// Sets the process's extender directory signer for the test, over a key a
// synthetic root certified at issueTime, and clears it after.
func setTestExtenderDirectorySigner(t *testing.T, issueTime time.Time) {
	t.Helper()
	seed := make([]byte, mldsa.PrivateKeySize)
	for i := range seed {
		seed[i] = 0x01 + byte(i)
	}
	root, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		t.Fatal(err)
	}
	wrapSecret := make([]byte, 32)
	var recorded *model.PlatformAuthServerKey
	if _, err := platformauth.IssueSignerKeys(context.Background(), root, wrapSecret, "test-issuer", model.PlatformAuthScheduleManual, issueTime, platformauth.DefaultIssueSettings(), func(ctx context.Context, key *model.PlatformAuthServerKey) {
		if protocol.PlatformKeyPurpose(key.Purpose) == protocol.PlatformKeyPurposeExtenderDirectory {
			recorded = key
		}
	}); err != nil {
		t.Fatal(err)
	}
	settings := platformauth.DefaultSignerSettings()
	settings.ReloadInterval = time.Hour
	signer := platformauth.NewPurposeSignerWithSources(t.Context(), protocol.PlatformKeyPurposeExtenderDirectory, settings, func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error) {
		return recorded, nil
	}, func() ([]byte, error) { return wrapSecret, nil }, func() time.Time { return issueTime })
	<-signer.Loaded()
	controller.SetExtenderDirectorySigner(signer)
	t.Cleanup(func() { controller.SetExtenderDirectorySigner(nil) })
}

// With a directory signer, the gossiped records carry its post-quantum proof,
// but a seed bundle's records and revocations carry none: its size is bounded
// and shared by every client (G8).
func TestExtenderSeedRecordsCarryNoPostQuantumProof(t *testing.T) {
	now := testExtenderSeedEpochStart.Add(time.Hour)
	setTestExtenderDirectorySigner(t, now)
	operator := newTestExtenderSeedOperator(t)
	fleet := newTestExtenderSeedFleet()
	first := fleet.add(t, connect.ExtenderDirectoryTierOpen, "", 4, 6)
	for range 5 {
		fleet.add(t, connect.ExtenderDirectoryTierOpen, "", 4, 6)
	}

	// the signer is in force: a gossiped record carries the proof
	extender, addresses := fleet.recordOf(context.Background(), first)
	gossiped, _, err := controller.SignExtenderRecord(operator.config, operator.rootPrivateKey, extender, addresses, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(gossiped.PostQuantumProof) == 0 {
		t.Fatal("a gossiped record carries no proof with a signer in force")
	}

	publisher := operator.publisher(t, fleet)
	if result := publisher.publish(context.Background(), now); result.outcome != extenderSeedOutcomePublished {
		t.Fatalf("publish: %s", result.outcome)
	}
	bundle, artifact := operator.stored(t, now)
	assertExtenderSeedBundleInvariants(t, bundle, artifact, now)
	if len(bundle.Body.Records) == 0 {
		t.Fatal("the bundle carries no record")
	}
	for _, recordBytes := range bundle.Body.Records {
		record := &protocol.ExtenderRecord{}
		if err := proto.Unmarshal(recordBytes, record); err != nil {
			t.Fatal(err)
		}
		if len(record.PostQuantumProof) != 0 {
			t.Fatal("a seed record carries a post-quantum proof")
		}
	}
	for _, revocationBytes := range bundle.Body.Revocations {
		revocation := &protocol.ExtenderRevocation{}
		if err := proto.Unmarshal(revocationBytes, revocation); err != nil {
			t.Fatal(err)
		}
		if len(revocation.PostQuantumProof) != 0 {
			t.Fatal("a seed revocation carries a post-quantum proof")
		}
	}
}
