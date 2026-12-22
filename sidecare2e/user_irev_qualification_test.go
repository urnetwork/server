//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The scheduled form of the delivery-review cases: the runner's seed picks
// where one real vault-host outage falls, and each case names the points
// where an outage is worth having.
package sidecare2e

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// One scheduled run of a case. Outside the runner it injects nothing and
// prints nothing, and the case's own checks are the same either way.
type userReviewQualification struct {
	name string
	// the stack variant the case's row names
	variant   string
	seed      string
	scheduled bool
	chaos     bool
	// the checkpoint the seed picked, counted from 0
	at      int
	count   int
	reached int
	faults  int
	// the case ran to its end
	completed bool
}

// Reads the runner's request for the case name, whose journey reaches
// checkpointCount points, and reports once the whole test has passed.
func qualifyUserReview(t *testing.T, name string, checkpointCount int) *userReviewQualification {
	t.Helper()
	return qualifyUserReviewOn(t, name, "default", checkpointCount)
}

// The same for a case whose row names another variant.
func qualifyUserReviewOn(t *testing.T, name string, planned string, checkpointCount int) *userReviewQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	run := &userReviewQualification{name: name, variant: planned, count: checkpointCount}
	if !legSet && !variantSet && !chaosSet {
		return run
	}
	run.seed = os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(run.seed, 10, 64)
	if leg != "stack" || variant != planned || chaos != "0" && chaos != "1" || err != nil || strconv.FormatUint(seed, 10) != run.seed || checkpointCount < 1 {
		t.Fatalf("%s runs on the %s stack variant with an explicit chaos mode and a decimal seed", name, planned)
	}
	run.scheduled, run.chaos, run.at = true, chaos == "1", int(seed%uint64(checkpointCount))
	t.Cleanup(func() { run.report(t) })
	return run
}

// The next point of the journey. Under chaos the point the seed picked
// restarts the vault host on its stores, and the case goes on through it.
func (self *userReviewQualification) checkpoint(t testing.TB, world *World) {
	t.Helper()
	index := self.reached
	self.reached++
	if !self.chaos || index != self.at {
		return
	}
	block := world.Block(WorldBlockEvs)
	if block == nil {
		t.Fatalf("%s has no vault host to interrupt", self.name)
	}
	runs := block.RunCount()
	if err := world.Restart(WorldBlockEvs); err != nil {
		t.Fatalf("%s seed %s: restart the vault host at checkpoint %d: %v", self.name, self.seed, index, err)
	}
	if block.RunCount() != runs+1 {
		t.Fatalf("%s seed %s: the vault host did not restart at checkpoint %d", self.name, self.seed, index)
	}
	self.faults++
	t.Logf("%s seed %s: the vault host restarted at checkpoint %d", self.name, self.seed, index)
}

// The case is over: every named point was reached, and the outage fell.
func (self *userReviewQualification) finish(t testing.TB) {
	t.Helper()
	want := 0
	if self.chaos {
		want = 1
	}
	if self.reached != self.count || self.faults != want {
		t.Fatalf("%s reached %d of %d checkpoints with %d outages, want %d", self.name, self.reached, self.count, self.faults, want)
	}
	self.completed = true
}

// The runner reads exactly one line, after everything the case checks.
func (self *userReviewQualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatalf("%s ended before its last check", self.name)
	}
	// A further test names itself after its case, as in "TMPL-7 refused", and the runner knows the case.
	name, _, _ := strings.Cut(self.name, " ")
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
		name, self.variant, self.seed, self.chaos, self.faults)
}
