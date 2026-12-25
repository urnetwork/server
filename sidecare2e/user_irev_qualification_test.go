//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The scheduled form of the delivery-review cases: the runner's seed picks
// where one real vault-host outage falls, and each case names the points
// where an outage is worth having.
package sidecare2e

import (
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/server/sidecart3"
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

// Whether the run's fault falls on the next point of the journey, for a case that makes its own there.
func (self *userReviewQualification) falls() bool {
	index := self.reached
	self.reached++
	return self.chaos && index == self.at
}

// The next point of the journey, as checkpoint, where the run's fault meets a request of the case's own instead of the
// vault host. The func it returns ends the fault, which must have acted by then.
func (self *userReviewQualification) disturb(t testing.TB, world *World, fault sidecart3.T3ApiFault) (over func()) {
	t.Helper()
	if !self.falls() {
		return func() {}
	}
	return self.put(t, world, fault)
}

// Puts the run's one fault on the world's requests from now on.
func (self *userReviewQualification) put(t testing.TB, world *World, fault sidecart3.T3ApiFault) (over func()) {
	t.Helper()
	run := &userVariantRun{Case: self.name, Chaos: true}
	ended := run.Disturb(t, world, 0, 1, fault)
	return func() {
		t.Helper()
		ended()
		self.faults++
	}
}

// The next point of the journey, as checkpoint, where the run's fault loses the answer to ask, a request to path that api
// serves whole. Whoever sent it heard nothing and asks again: status and body are what they are told then. Without the fault
// here lost is false and nothing was asked.
func (self *userReviewQualification) loseAnswer(t testing.TB, world *World, path string, ask func() (status int, body []byte, err error)) (status int, body []byte, lost bool) {
	t.Helper()
	if !self.falls() {
		return 0, nil, false
	}
	over := self.put(t, world, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: path, Count: 1})
	if status, _, err := ask(); err == nil {
		t.Fatalf("%s: POST %s was answered HTTP %d, and the fault loses that answer", self.name, path, status)
	}
	over()
	status, body, err := ask()
	if err != nil {
		t.Fatalf("%s: POST %s asked again: %v", self.name, path, err)
	}
	return status, body, true
}
