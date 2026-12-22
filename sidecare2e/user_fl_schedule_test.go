//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The scheduled runner's settings for FL-6 to FL-10, and the line each case
// prints once everything it checks has held.
package sidecare2e

import (
	"os"
	"slices"
	"strconv"
	"testing"
)

// One run of a case. Outside the schedule the seed is zero, nothing is
// interrupted and nothing is reported.
type userFlSchedule struct {
	scheduled bool
	caseId    string
	variant   string
	seed      uint64
	chaos     bool
	faults    int
}

func readUserFlSchedule(t testing.TB, caseId string, variants ...string) *userFlSchedule {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return &userFlSchedule{caseId: caseId, variant: variants[0]}
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || !slices.Contains(variants, variant) || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s scheduling requires one of the stack variants %v, an explicit chaos mode and a canonical decimal seed", caseId, variants)
	}
	return &userFlSchedule{scheduled: true, caseId: caseId, variant: variant, seed: seed, chaos: chaos == "1"}
}

// Which of count choices this seed takes.
func (self *userFlSchedule) pick(count int) int {
	return int(self.seed % uint64(count))
}

// Whether this run interrupts the person here. One interruption is enough for
// a run, so the first caller takes it.
func (self *userFlSchedule) interrupts() bool {
	return self.chaos && self.faults == 0
}

// Reports from the top-level test alone, after its worlds closed.
func (self *userFlSchedule) report(t *testing.T) {
	t.Helper()
	if !self.scheduled || t.Failed() || t.Skipped() {
		return
	}
	if self.chaos != (self.faults > 0) {
		t.Fatalf("%s observed %d faults with chaos %t", self.caseId, self.faults, self.chaos)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":"%d","chaos":%t,"faults":%d}`,
		self.caseId, self.variant, self.seed, self.chaos, self.faults)
}
