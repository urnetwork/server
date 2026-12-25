//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// One scheduled run of a TIER sheet case, whose work a Stripe child does and whose line its parent prints.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

const userTierSheetChildResult = "SIDECAR_E2E_TIER_SHEET_CHILD_RESULT "

// One scheduled run of a tier sheet case. A Stripe child does the work and its parent prints the marker, so the
// child hands over what it reached as evidence.
type userTierSheetQualification struct {
	caseName    string
	seed        string
	chaos       bool
	checkpoints []string
	selected    string
	evidence    userTierSheetEvidence
}

// What a Stripe child tells its parent of the run.
type userTierSheetEvidence struct {
	Case   string   `json:"case"`
	Seed   string   `json:"seed"`
	Passed []string `json:"passed"`
	Fault  string   `json:"fault,omitempty"`
}

// Reads the stock runner's schedule, or nil where the test runs by itself. The seed picks the one checkpoint where a
// chaos run takes the compute broker down.
func readUserTierSheetQualification(t testing.TB, caseName string, checkpoints ...string) *userTierSheetQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	text := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(text, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") || err != nil ||
		strconv.FormatUint(seed, 10) != text || len(checkpoints) == 0 {
		t.Fatalf("the %s schedule takes the default stack variant, a canonical decimal seed and an explicit chaos mode", caseName)
	}
	return &userTierSheetQualification{
		caseName: caseName, seed: text, chaos: chaos == "1", checkpoints: checkpoints,
		selected: checkpoints[seed%uint64(len(checkpoints))],
		evidence: userTierSheetEvidence{Case: caseName, Seed: text},
	}
}

// Records a checkpoint the case reached. A chaos run stops the compute broker at the selected one: the person's
// balance and plans keep reading the same from the API while it is down and after it is back. rejoin waits for a
// broker the caller owns to take calls again.
func (self *userTierSheetQualification) checkpoint(ctx context.Context, world *computeLedgerWorld, name string, client *sidecar.ComputeClient, rejoin func()) {
	if self == nil {
		return
	}
	t := world.t
	t.Helper()
	index := len(self.evidence.Passed)
	if len(self.checkpoints) <= index || self.checkpoints[index] != name {
		t.Fatalf("%s reached %q out of order after %v", self.caseName, name, self.evidence.Passed)
	}
	self.evidence.Passed = append(self.evidence.Passed, name)
	if !self.chaos || name != self.selected {
		return
	}
	read := func(moment string) (*sidecar.ComputeBalance, *sidecar.ComputeTiers) {
		t.Helper()
		balance, err := client.Balance(ctx)
		if err != nil || balance == nil {
			t.Fatalf("%s: read the balance %s the broker stop at %q: %v", self.caseName, moment, name, err)
		}
		tiers, err := client.Tiers(ctx)
		if err != nil || tiers == nil {
			t.Fatalf("%s: read the plans %s the broker stop at %q: %v", self.caseName, moment, name, err)
		}
		return balance, tiers
	}
	same := func(moment string, balance, otherBalance *sidecar.ComputeBalance, tiers, otherTiers *sidecar.ComputeTiers) {
		t.Helper()
		if balance.BalanceNanoUsd != otherBalance.BalanceNanoUsd || balance.HeldNanoUsd != otherBalance.HeldNanoUsd ||
			balance.Version != otherBalance.Version || !reflect.DeepEqual(tiers.Period, otherTiers.Period) {
			t.Fatalf("%s: the broker stop at %q changed the account %s: %+v and %+v", self.caseName, name, moment, balance, otherBalance)
		}
	}
	balance, tiers := read("before")
	block := world.Block(worldBlockComputeLedger)
	runs := block.RunCount()
	if err := world.Stop(worldBlockComputeLedger); err != nil {
		t.Fatalf("%s: stop the compute broker at %q: %v", self.caseName, name, err)
	}
	if _, up := block.Status(); up {
		t.Fatalf("%s: the compute broker still serves after its stop at %q", self.caseName, name)
	}
	downBalance, downTiers := read("during")
	same("while it was down", balance, downBalance, tiers, downTiers)
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatalf("%s: start the compute broker after %q: %v", self.caseName, name, err)
	}
	if rejoin != nil {
		rejoin()
	}
	backBalance, backTiers := read("after")
	same("after it came back", balance, backBalance, tiers, backTiers)
	if block.RunCount() != runs+1 {
		t.Fatalf("%s: the compute broker ran %d times across one stop", self.caseName, block.RunCount()-runs)
	}
	self.evidence.Fault = name
}

// Prints the runner's one marker, from the child's evidence where a Stripe child did the work.
func (self *userTierSheetQualification) report(t *testing.T, childOutput []byte, ranChild bool) {
	t.Helper()
	if self == nil || t.Failed() || t.Skipped() {
		return
	}
	valid := func(evidence *userTierSheetEvidence) bool {
		wantFault := ""
		if self.chaos {
			wantFault = self.selected
		}
		return evidence.Case == self.caseName && evidence.Seed == self.seed && evidence.Fault == wantFault &&
			slices.Equal(evidence.Passed, self.checkpoints)
	}
	if !ranChild {
		if !valid(&self.evidence) {
			t.Fatalf("%s did not pass its checkpoints: %+v", self.caseName, self.evidence)
		}
		payload, err := json.Marshal(self.evidence)
		if err != nil {
			t.Fatal(err)
		}
		// the parent reads this line from the child's output, where a passing test's log is not printed
		fmt.Printf("%s%s\n", userTierSheetChildResult, payload)
		return
	}
	evidence := &userTierSheetEvidence{}
	found := 0
	for line := range strings.SplitSeq(string(childOutput), "\n") {
		payload, ok := strings.CutPrefix(line, userTierSheetChildResult)
		if !ok {
			continue
		}
		found += 1
		if err := json.Unmarshal([]byte(payload), evidence); err != nil {
			t.Fatalf("read the %s child's evidence: %v", self.caseName, err)
		}
	}
	if found != 1 || !valid(evidence) {
		t.Fatalf("the %s child gave %d results, the last %+v", self.caseName, found, evidence)
	}
	faults := 0
	if self.chaos {
		faults = 1
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.caseName, self.seed, self.chaos, faults)
}
