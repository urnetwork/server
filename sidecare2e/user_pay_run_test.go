//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// One scheduled run of a PAY case, and the line a case in a child process hands its parent.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// The line an isolated child prints for its parent, whose log alone the stock runner reads.
const userPayChildResult = "SIDECAR_E2E_PAY_CHILD_RESULT "

// One run of a scheduled PAY test: its seed picks the checkpoint where the full cadence adds one fault.
type userPayRun struct {
	caseId     string
	seed       string
	chaos      bool
	checkpoint int
	faults     int
	// whether the stock runner started it
	scheduled bool
}

// Reads the stock runner's settings for a test with checkpoints places for a fault. A test run by itself adds none.
func readUserPayRun(t testing.TB, caseId string, checkpoints int) *userPayRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	self := &userPayRun{caseId: caseId, checkpoint: -1}
	if !legSet && !variantSet && !chaosSet {
		return self
	}
	self.seed = os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(self.seed, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != self.seed {
		t.Fatalf("%s's schedule requires the default stack variant, a canonical decimal seed and an explicit chaos mode", caseId)
	}
	self.scheduled, self.chaos = true, chaos == "1"
	if self.chaos {
		self.checkpoint = int(seed % uint64(checkpoints))
	}
	return self
}

// Runs fault where the full cadence's seed chose this checkpoint. The assertions after it hold as they do without it.
func (self *userPayRun) at(checkpoint int, fault func()) {
	if checkpoint == self.checkpoint {
		fault()
		self.faults++
	}
}

// Stops the named block and starts it again on the same stores, as a deploy does.
func (self *computeLedgerWorld) restartBlock(name string) {
	self.t.Helper()
	block := self.Block(name)
	if block == nil {
		self.t.Fatalf("the world runs no %s to restart", name)
	}
	runs := block.RunCount()
	if err := self.Restart(name); err != nil {
		self.t.Fatalf("restart %s: %v", name, err)
	}
	if block.RunCount() != runs+1 {
		self.t.Fatalf("%s runs for the %d. time after its restart, not the %d.", name, block.RunCount(), runs+1)
	}
}

// Logs the qualification after the test's last assertion. A test that ran in an isolated child reads the child's
// faults from its output.
func (self *userPayRun) qualify(t *testing.T, childOutput []byte, ranChild bool) {
	t.Helper()
	if !self.scheduled || t.Failed() || t.Skipped() {
		return
	}
	if ranChild {
		found := false
		for line := range strings.SplitSeq(string(childOutput), "\n") {
			payload, ok := strings.CutPrefix(line, userPayChildResult)
			if !ok {
				continue
			}
			if found || json.Unmarshal([]byte(payload), &self.faults) != nil {
				t.Fatalf("%s's child reported its faults twice or out of shape: %q", self.caseId, payload)
			}
			found = true
		}
		if !found {
			t.Fatalf("%s's child reported no result", self.caseId)
		}
	}
	want := 0
	if self.chaos {
		want = 1
	}
	if self.faults != want {
		t.Fatalf("%s added %d faults, want %d", self.caseId, self.faults, want)
	}
	parent := strconv.Itoa(os.Getppid())
	if os.Getenv(computeLedgerStripeChildEnv) == parent || os.Getenv(computeBudgetChildEnv) == parent {
		fmt.Printf("%s%d\n", userPayChildResult, self.faults)
		return
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.caseId, self.seed, self.chaos, self.faults)
}

// Dana's purchase in Monero in PAY-1, set where the build can point the server's coin rates at a stand-in
// (user_pay1_coin_test.go). It runs before the world opens, since the server reads its coin policy once.
var newUserPay1Coin func(t *testing.T) func(ctx context.Context, world *computeLedgerStripeFixture, dana, cleo *sidecar.ComputeClient,
	invoice func() *sidecar.ComputeInvoice)
