//go:build !windows && sidecar_e2e && sidecar_pending && sidecar_localstack

// The stock WEB-5 full phases stop the private publisher at seeded recovery checkpoints.
package sidecare2e

import (
	"bytes"
	"os"
	"strconv"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/socketsservice"
	"google.golang.org/protobuf/proto"
)

// Counts the schedule's added outage separately from the original restart.
type userWeb5Qualification struct {
	seed      uint64
	chaos     bool
	faults    int
	completed bool
}

// An unqualified direct run keeps the original private fixture.
func readUserWeb5Qualification(t *testing.T) *userWeb5Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("WEB-5 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	return &userWeb5Qualification{seed: seed, chaos: chaos == "1"}
}

const (
	userWeb5PrefixSaved       = "prefix-saved"
	userWeb5PublisherRestored = "publisher-restored"
	userWeb5PartReopened      = "part-reopened"
)

// Chooses when to stop the publisher while the original reservation is pending.
func (self *userWeb5Qualification) checkpoint() string {
	checkpoints := [...]string{userWeb5PrefixSaved, userWeb5PublisherRestored, userWeb5PartReopened}
	return checkpoints[self.seed%uint64(len(checkpoints))]
}

// Qualifies only a completed journey with the prescribed outage count.
func (self *userWeb5Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	if !self.completed || self.faults != wantFaults {
		t.Fatalf("WEB-5 completed=%t and verified %d extra publisher outages (want %d)", self.completed, self.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"WEB-5","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(self.seed, 10), self.chaos, self.faults)
}

// Verifies a lease claim with the enrolled recipient's verified publisher key.
func requireUserWeb5SignedLease(t testing.TB, lease *socketsservice.SocketStoreListener, networkId sidecar.Id, publisherKey []byte, nameKey []byte) {
	t.Helper()
	signed := &bridge.Signed{}
	if err := proto.Unmarshal(lease.Registration.Claim, signed); err != nil {
		t.Fatalf("decode the publisher's signed lease claim: %v", err)
	}
	if err := bridge.VerifySigned(signed, sidecar.SocketRegistrationPurpose, bridge.SignedType_SIGNED_SOCKET_REGISTRATION,
		bridge.SignedKeyAlgEd25519, publisherKey); err != nil {
		t.Fatalf("verify the lease claim against the recipient's publisher key: %v", err)
	}
	claim := &protocol.SocketRegistrationClaim{}
	if err := proto.Unmarshal(signed.GetBody(), claim); err != nil {
		t.Fatalf("decode the verified private share claim: %v", err)
	}
	if !bytes.Equal(claim.GetNetworkId(), networkId.Bytes()) || !bytes.Equal(claim.GetListenId(), lease.Candidate.ListenId.Bytes()) ||
		claim.GetName() != "" || !bytes.Equal(claim.GetNameToken(), nameKey) ||
		claim.GetProtocol() != lease.Registration.Protocol || claim.GetAppMode() != lease.Registration.AppMode {
		t.Fatal("the publisher's signed lease claim does not bind the same private share address")
	}
}
