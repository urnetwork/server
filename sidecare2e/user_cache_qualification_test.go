//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What CACHE-16 to CACHE-20 share: the scheduler's settings for a run, the case's shared close, and the qualification
// line after it.

package sidecare2e

import (
	"os"
	"strconv"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"
)

// What Dana's laptop shows of a case beside the app's view of its runs, which is cache21DeskView.
const (
	cacheRunSettings = "the app's models settings"
	cacheRunTerminal = "ur's terminal"
)

// The scheduler's settings for one of CACHE-16 to CACHE-20, all of which run as the stack leg's default variant. An
// ordinary run, with none of them set, checks the same case and adds no fault.
type cacheQualification struct {
	testCase string
	set      bool
	seed     uint64
	chaos    bool
	faults   int
}

// testCase's settings, refused where the scheduler gave only some of them or another leg's.
func cacheQualificationFor(t testing.TB, testCase string) *cacheQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return &cacheQualification{testCase: testCase}
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") || err != nil || seedText != strconv.FormatUint(seed, 10) {
		t.Fatalf("%s runs as the default stack variant, with an explicit chaos mode and a canonical decimal seed", testCase)
	}
	return &cacheQualification{testCase: testCase, set: true, seed: seed, chaos: chaos == "1"}
}

// Which of a case's count faults this run adds, chosen by its seed; -1 without chaos.
func (self *cacheQualification) fault(count uint64) int {
	if !self.chaos {
		return -1
	}
	return int(self.seed % count)
}

// Counts a fault the case added and recovered from.
func (self *cacheQualification) recovered() {
	self.faults++
}

// Where a case makes three of its closing checks itself, each a reason for the shared close to leave it out.
type cacheRunChecks struct {
	once   string
	money  string
	record string
}

// The case's shared close (INTEGRATION.md 10.3), made before its environment, its world and every folder of its own. The
// qualification line follows what the close finds, and is withheld by any of it.
func (self *cacheQualification) close(t *testing.T, checks *cacheRunChecks) *caseClose {
	t.Helper()
	t.Cleanup(func() { self.report(t) })
	closing := newCaseClose(t, self.testCase, nil)
	closing.leaveOut(checks.once, sidecartest.CaseCheckOnce)
	closing.leaveOut(checks.money, sidecartest.CaseCheckMoney)
	closing.leaveOut(checks.record, sidecartest.CaseCheckRecord)
	return closing
}

// Prints the case's qualification line, after its last assertion.
func (self *cacheQualification) report(t testing.TB) {
	t.Helper()
	if !self.set || t.Failed() || t.Skipped() {
		return
	}
	if self.chaos != (0 < self.faults) {
		t.Fatalf("%s ran with chaos %t and recovered from %d added faults", self.testCase, self.chaos, self.faults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.testCase, strconv.FormatUint(self.seed, 10), self.chaos, self.faults)
}
