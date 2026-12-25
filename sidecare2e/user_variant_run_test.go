//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// One scheduled run of a case on a variant, and the line the stock runner takes as its proof.

package sidecare2e

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The variants, as SIDECAR_E2E_VARIANT and scheduled-tests.txt name them.
const (
	userVariantHosted = "hosted"
	userVariantStore  = "store"
	userVariantIsland = "island"
)

// One scheduled run of a case on a variant, for the line the stock runner takes as its proof. It is reported once the
// journey ended well, with the faults the run added on its seed: none on a plain run, at least one with chaos.
type userVariantRun struct {
	Case    string
	Variant string
	Seed    uint64
	Chaos   bool

	faults    int
	completed bool
}

// The run the environment names, or a plain one of served's first variant where it names none. Call it on the case's
// own *testing.T: its report waits for every cleanup of the world.
func newUserVariantRun(t *testing.T, name string, served ...string) *userVariantRun {
	t.Helper()
	self, scheduled := readUserVariantRun(t, name, served...)
	if scheduled {
		t.Cleanup(func() { self.report(t) })
	}
	return self
}

// The run the environment names, which reports nothing itself, and whether it is a scheduled one: for a case that runs
// in a process of its own, whose parent reports it (ranInChild).
func readUserVariantRun(t testing.TB, name string, served ...string) (*userVariantRun, bool) {
	t.Helper()
	self := &userVariantRun{Case: name, Variant: os.Getenv("SIDECAR_E2E_VARIANT")}
	if self.Variant == "" {
		self.Variant = served[0]
	}
	if !slices.Contains(served, self.Variant) {
		t.Fatalf("%s runs on %s, not on %q", name, strings.Join(served, ", "), self.Variant)
	}
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !chaosSet {
		return self, false
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || (chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("a scheduled %s needs the stack leg, an explicit chaos mode and a canonical decimal seed", name)
	}
	self.Seed, self.Chaos = seed, chaos == "1"
	return self, true
}

// Counts faults this run added and saw act.
func (self *userVariantRun) AddFaults(acted int) {
	self.faults += acted
}

// The journey reached its end.
func (self *userVariantRun) Complete() {
	self.completed = true
}

// Prints the line the schedule reads, once the run has passed.
func (self *userVariantRun) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed || (0 < self.faults) != self.Chaos {
		t.Fatalf("%s on %s ended with completed %t and %d faults, chaos %t", self.Case, self.Variant, self.completed, self.faults, self.Chaos)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
		userCaseOf(self.Case), self.Variant, strconv.FormatUint(self.Seed, 10), self.Chaos, self.faults)
}

var userCaseName = regexp.MustCompile(`^[A-Z]+-[0-9]+`)

// The planned case of a test that names itself after one, as "SCOPE-6-uninstall" does. The runner knows the case alone.
func userCaseOf(name string) string {
	if planned := userCaseName.FindString(name); planned != "" {
		return planned
	}
	return name
}
