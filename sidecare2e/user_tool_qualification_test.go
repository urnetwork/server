//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// One scheduled run of a TOOL case.

package sidecare2e

import (
	"context"
	"os"
	"strconv"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/sidecart3"
)

// One scheduled run of a TOOL case, which prints its line once the case held.
type userToolQualification struct {
	caseId   string
	variant  string
	seed     uint64
	chaos    bool
	faults   int
	verified bool
}

// Reads the schedule's environment, nil for a run no schedule started. The
// line is printed after the case's own cleanups. planned is the variant the plan
// gives the case, which is default where it names none.
func readUserToolQualification(t *testing.T, caseId string, planned ...string) *userToolQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	want := "default"
	if len(planned) != 0 {
		want = planned[0]
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != want || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s's schedule takes the %s stack variant, an explicit chaos mode and a canonical decimal seed", caseId, want)
	}
	self := &userToolQualification{caseId: caseId, variant: want, seed: seed, chaos: chaos == "1"}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		wantFaults := 0
		if self.chaos {
			wantFaults = 1
		}
		if !self.verified || self.faults != wantFaults {
			t.Fatalf("%s verified=%t with %d hosted outages, want %d", caseId, self.verified, self.faults, wantFaults)
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
			caseId, self.variant, strconv.FormatUint(self.seed, 10), self.chaos, self.faults)
	})
	return self
}

// In a chaos run, cuts the hosted store between the run's last write and the
// other device's read of it, and brings it back once that read was refused. A
// case that met its fault before has none here.
func (self *userToolQualification) interruptRead(ctx context.Context, t testing.TB, world *World, reader *sidecar.SessionReader, vaultId, runId sidecar.Id) {
	t.Helper()
	if self == nil || !self.chaos || self.faults != 0 {
		return
	}
	interruptUserModelVault(ctx, t, world, reader, vaultId, runId, "before "+self.caseId+"'s signed read")
	self.faults += 1
}

// In a chaos run, puts fault on the world's requests while the person does what
// the case is about, in place of the cut store at its end. The func it returns
// ends it, and fails where no request met it.
func (self *userToolQualification) disturb(t testing.TB, world *World, fault sidecart3.T3ApiFault) (over func()) {
	t.Helper()
	if self == nil {
		return func() {}
	}
	run := &userVariantRun{Case: self.caseId, Seed: self.seed, Chaos: self.chaos}
	disturbed := run.Disturb(t, world, 0, 1, fault)
	return func() {
		t.Helper()
		disturbed()
		self.faults += run.faults
	}
}

// Which of the next count requests the run's seed picks for its fault, from 1.
func (self *userToolQualification) nth(count uint64) int {
	if self == nil {
		return 1
	}
	return 1 + int(self.seed%count)
}

// Marks the case's checks as held.
func (self *userToolQualification) hold() {
	if self != nil {
		self.verified = true
	}
}

// The case ran in a process of its own, which passed: its own report fails unless it held, with an outage under chaos
// and none without.
func (self *userToolQualification) ranInChild() {
	if self == nil {
		return
	}
	self.hold()
	if self.chaos {
		self.faults = 1
	}
}
