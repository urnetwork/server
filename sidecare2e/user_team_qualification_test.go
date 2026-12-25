//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The scheduled form of the team cases that name points where losing a service, the vault host or another, is worth
// having: the runner's seed picks one of them.
package sidecare2e

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"
)

// One scheduled run of a team case. Outside the runner it stops nothing and prints nothing. A case that runs its world
// in a process of its own is held to its points there, and the process that started it prints the line.
type userTeamQualification struct {
	name      string
	seed      string
	scheduled bool
	chaos     bool
	// this process only started the one the case runs in, or is that one
	parent bool
	child  bool
	// the checkpoint the seed picked, counted from 0
	at      int
	count   int
	reached int
	faults  int
	// the case ran to its end
	completed bool
}

// Reads the runner's request for the case name, whose journey reaches count points. childEnv names what tells a process
// of the case's own its parent, empty for a case that runs in the test's process.
func qualifyUserTeam(t *testing.T, name string, count int, childEnv string) *userTeamQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	run := &userTeamQualification{name: name, count: count}
	if childEnv != "" {
		run.child = os.Getenv(childEnv) == strconv.Itoa(os.Getppid())
		run.parent = !run.child
	}
	if legSet || variantSet || chaosSet {
		run.seed = os.Getenv(worldBurstSeedEnv)
		seed, err := strconv.ParseUint(run.seed, 10, 64)
		if leg != "stack" || variant != "hosted" || chaos != "0" && chaos != "1" || err != nil || strconv.FormatUint(seed, 10) != run.seed || count < 1 {
			t.Fatalf("%s runs on the hosted stack variant with an explicit chaos mode and a decimal seed", name)
		}
		run.scheduled, run.chaos, run.at = true, chaos == "1", int(seed%uint64(count))
	}
	t.Cleanup(func() { run.report(t) })
	return run
}

// The service a checkpoint takes away where what follows turns on api itself, which is no block of the world: its process
// ends and another starts on the same stores (T3World.RestartApi).
const userTeamApi = "api"

// The next point of the journey. Under chaos the point the seed picked restarts service, the one that what comes next
// turns on, on its stores, and the case goes on through it.
func (self *userTeamQualification) checkpoint(t testing.TB, world *World, service string) {
	t.Helper()
	index := self.reached
	self.reached++
	if !self.chaos || index != self.at {
		return
	}
	if err := func() error {
		if service == userTeamApi {
			return world.T3().RestartApi()
		}
		block := world.Block(service)
		if block == nil {
			return errors.New("the world does not run it")
		}
		runs := block.RunCount()
		if err := world.Restart(service); err != nil {
			return err
		}
		if block.RunCount() != runs+1 {
			return fmt.Errorf("it ran %d times before and %d after", runs, block.RunCount())
		}
		return nil
	}(); err != nil {
		t.Fatalf("%s seed %s: restart %s at checkpoint %d: %v", self.name, self.seed, service, index, err)
	}
	self.faults++
	t.Logf("%s seed %s: %s restarted at checkpoint %d", self.name, self.seed, service, index)
}

// One fault under chaos, none otherwise.
func (self *userTeamQualification) wantFaults() int {
	if self.chaos {
		return 1
	}
	return 0
}

// The case is over: every named point was reached, and the outage fell.
func (self *userTeamQualification) finish(t testing.TB) {
	t.Helper()
	if self.reached != self.count || self.faults != self.wantFaults() {
		t.Fatalf("%s reached %d of %d checkpoints with %d outages, want %d", self.name, self.reached, self.count, self.faults, self.wantFaults())
	}
	self.completed = true
}

// The runner reads exactly one line, after everything the case checks. A process the case started fails unless it
// finished, so one that passed met what its parent prints.
func (self *userTeamQualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.parent && !self.completed {
		t.Fatalf("%s ended before its last check", self.name)
	}
	if !self.scheduled || self.child {
		return
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.name, self.seed, self.chaos, self.wantFaults())
}
