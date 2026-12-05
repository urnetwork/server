//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const (
	userPay1AfterPurchases  = "after the three purchases"
	userPay1AfterStatement  = "after the reconciled statement"
	userPay1AfterChargeback = "after the chargeback"
	userPay1ChildResult     = "SIDECAR_E2E_PAY1_CHILD_RESULT "
)

type userPay1Qualification struct {
	seed        string
	chaos       bool
	checkpoint  string
	storeFaults atomic.Int64
	completed   bool
	evidence    userPay1Evidence
}

type userPay1Evidence struct {
	Seed          string `json:"seed"`
	Checkpoint    string `json:"checkpoint"`
	ConfigVersion uint64 `json:"config_version"`
	Faults        int    `json:"faults"`
}

// A direct test can supply a seed by itself. The stock runner supplies the
// variant and chaos mode together and exercises one selected checkpoint.
func readUserPay1Qualification(t testing.TB) *userPay1Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("the PAY-1 schedule requires the default stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	checkpoints := [...]string{userPay1AfterPurchases, userPay1AfterStatement, userPay1AfterChargeback}
	return &userPay1Qualification{seed: seedText, chaos: chaos == "1", checkpoint: checkpoints[seed%uint64(len(checkpoints))]}
}

// Cleo reopens the exact signed configuration that supplies both device labels
// on the paid statement. Dana's authenticated balance read uses the live API
// and continues serving the same ledger state while the EVS instance is down.
func (self *userPay1Qualification) checkStatementNames(ctx context.Context, world *computeLedgerStripeFixture, checkpoint string,
	cleo *sidecart3.T3Device, pin *bridge.AuthPin, names []byte, dana *sidecar.ComputeClient) {
	if self == nil || checkpoint != self.checkpoint {
		return
	}
	t := world.t
	t.Helper()
	signed, err := cleo.Follower().VerifiedState().StateAt(pin)
	if err != nil || signed == nil || signed.Base().GetConfigVersion() == 0 {
		t.Fatalf("Cleo did not verify Dana's signed names base: %v", err)
	}
	base := signed.Base()
	configRepo, err := sidecar.IdFromBytes(signed.Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatalf("open the config repo named by Cleo's signed Team genesis: %v", err)
	}
	evsClient, err := cleo.EvsClient()
	if err != nil {
		t.Fatalf("open Cleo's enrolled EVS client: %v", err)
	}
	repo := evsClient.Repo(configRepo)
	read := func() (*sidecar.ConfigHead, uint64, [sha256.Size]byte, error) {
		// A new reader also reloads the file bytes from EVS. CurrentConfigHead
		// makes a fresh, authenticated ref request even when the device has a pin.
		reader, err := sidecar.NewEvsConfigHeadReader(&sidecar.EvsConfigHeadReaderArgs{Repo: repo})
		if err != nil {
			return nil, 0, [sha256.Size]byte{}, err
		}
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return reader.CurrentConfigHead(window)
	}
	verifyNames := func() {
		t.Helper()
		head, version, chain, err := read()
		if err != nil || head == nil || version != base.GetConfigVersion() || !bytes.Equal(chain[:], base.GetConfigHeadSha256()) {
			t.Fatalf("Cleo did not read the exact signed Team config ref %s: %v", checkpoint, err)
		}
		actual, err := head.ReadFile(sidecar.ConfigHeadNamesPath)
		if err != nil || !bytes.Equal(actual, names) {
			t.Fatalf("Cleo did not read the exact names used by Dana's statement %s: %v", checkpoint, err)
		}
	}
	verifyNames()
	self.evidence = userPay1Evidence{Seed: self.seed, Checkpoint: checkpoint, ConfigVersion: base.GetConfigVersion()}
	if !self.chaos {
		return
	}

	paid, err := dana.Balance(ctx)
	if err != nil || paid == nil || paid.Version == 0 {
		t.Fatalf("read the paid balance before the EVS outage %s: %v", checkpoint, err)
	}
	evs, gkm, compute := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm), world.Block(worldBlockComputeLedger)
	evsRun, gkmRun, computeRun := evs.RunCount(), gkm.RunCount(), compute.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the owned EVS block %s: %v", checkpoint, err)
	}
	head, version, chain, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if head != nil || version != 0 || chain != ([sha256.Size]byte{}) ||
		!ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("Cleo's fresh signed config read did not return a retryable EVS 503 %s: %v", checkpoint, err)
	}
	during, err := dana.Balance(ctx)
	if err != nil || !reflect.DeepEqual(during, paid) {
		t.Fatalf("Dana's paid balance changed while EVS was stopped %s: %v", checkpoint, err)
	}
	if _, up := evs.Status(); up || evs.RunCount() != evsRun || gkm.RunCount() != gkmRun || compute.RunCount() != computeRun {
		t.Fatal("the private outage did not stay confined to EVS during both enrolled reads")
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the owned EVS block %s: %v", checkpoint, err)
	}
	verifyNames()
	after, err := dana.Balance(ctx)
	if err != nil || !reflect.DeepEqual(after, paid) || evs.RunCount() != evsRun+1 ||
		gkm.RunCount() != gkmRun || compute.RunCount() != computeRun {
		t.Fatalf("the EVS restart did not preserve Dana's paid state and the other block runs %s: %v", checkpoint, err)
	}
	self.evidence.Faults++
}

// The Stripe child reports only after its real routes, market request checks,
// and fixture cleanup succeed. Only the parent emits the stock runner marker.
func (self *userPay1Qualification) report(t *testing.T, childOutput []byte, ranChild bool) {
	t.Helper()
	if self == nil || t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	valid := func(evidence userPay1Evidence) bool {
		return evidence.Seed == self.seed && evidence.Checkpoint == self.checkpoint &&
			evidence.ConfigVersion != 0 && evidence.Faults == wantFaults
	}
	if !ranChild {
		if !self.completed || !valid(self.evidence) || self.storeFaults.Load() != 0 {
			t.Fatal("the PAY-1 Stripe child did not finish the selected checkpoint and fault assertions")
		}
		payload, err := json.Marshal(self.evidence)
		if err != nil {
			t.Fatal(err)
		}
		// The Stripe helper's child suppresses successful testing logs.
		fmt.Printf("%s%s\n", userPay1ChildResult, payload)
		return
	}

	var evidence userPay1Evidence
	found := false
	for line := range strings.SplitSeq(string(childOutput), "\n") {
		payload, ok := strings.CutPrefix(line, userPay1ChildResult)
		if !ok {
			continue
		}
		if found || json.Unmarshal([]byte(payload), &evidence) != nil || !valid(evidence) {
			t.Fatal("the successful PAY-1 Stripe child returned a duplicate or invalid completion record")
		}
		found = true
	}
	if !found {
		t.Fatal("the successful PAY-1 Stripe child did not report the selected checkpoint")
	}
	if self.chaos {
		t.Logf("PAY-1 %s, Cleo saw retryable EVS HTTP 503 and recovered signed config version %d after one restart while Dana's live paid balance stayed the same",
			evidence.Checkpoint, evidence.ConfigVersion)
	} else {
		t.Logf("PAY-1 %s, Cleo verified the exact names for Dana's statement in signed config version %d",
			evidence.Checkpoint, evidence.ConfigVersion)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"PAY-1","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		evidence.Seed, self.chaos, evidence.Faults)
}
