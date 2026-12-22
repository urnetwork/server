//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"os"
	"strconv"
	"testing"

	"github.com/urnetwork/sidecar"
)

// One scheduled run of a TOOL case, which prints its line once the case held.
type userToolQualification struct {
	caseId   string
	seed     uint64
	chaos    bool
	faults   int
	verified bool
}

// Reads the schedule's environment, nil for a run no schedule started. The
// line is printed after the case's own cleanups.
func readUserToolQualification(t *testing.T, caseId string) *userToolQualification {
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
		t.Fatalf("%s's schedule takes the default stack variant, an explicit chaos mode and a canonical decimal seed", caseId)
	}
	self := &userToolQualification{caseId: caseId, seed: seed, chaos: chaos == "1"}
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
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
			caseId, strconv.FormatUint(self.seed, 10), self.chaos, self.faults)
	})
	return self
}

// In a chaos run, cuts the hosted store between the run's last write and the
// other device's read of it, and brings it back once that read was refused.
func (self *userToolQualification) interruptRead(ctx context.Context, t testing.TB, world *World, reader *sidecar.SessionReader, vaultId, runId sidecar.Id) {
	t.Helper()
	if self == nil || !self.chaos {
		return
	}
	interruptUserModelVault(ctx, t, world, reader, vaultId, runId, "before "+self.caseId+"'s signed read")
	self.faults += 1
}

// Marks the case's checks as held.
func (self *userToolQualification) hold() {
	if self != nil {
		self.verified = true
	}
}
