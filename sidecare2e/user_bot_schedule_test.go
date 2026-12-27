//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A scheduled BOT run: its variant and seed, and in chaos mode one outage of the private EVS at the seed's checkpoint,
// which one of Dana's devices sees and recovers from with the same signed data.
package sidecare2e

import (
	"context"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"
)

// What the environment scheduled, and what the journey has done of it.
type userBotSchedule struct {
	caseName    string
	variant     string
	seed        string
	chaos       bool
	checkpoints []string
	checkpoint  string
	// the checkpoints passed, and the outages verified
	passed    []string
	faults    int
	completed bool
}

// The run's schedule, nil outside one. checkpoints name where the journey may meet the outage, in its order.
func readUserBotSchedule(t testing.TB, caseName string, variants []string, checkpoints []string) *userBotSchedule {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !chaosSet {
		return nil
	}
	variant, seedText := os.Getenv("SIDECAR_E2E_VARIANT"), os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || !slices.Contains(variants, variant) || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s's schedule requires a stack variant of %v, a canonical decimal seed and an explicit chaos mode", caseName, variants)
	}
	return &userBotSchedule{caseName: caseName, variant: variant, seed: seedText, chaos: chaos == "1", checkpoints: checkpoints,
		checkpoint: checkpoints[seed%uint64(len(checkpoints))]}
}

// Passes a checkpoint. read answers what one device reads there, afresh from EVS, which an outage must fail and a
// restart must answer alike.
func (self *userBotSchedule) at(ctx context.Context, t testing.TB, world *World, checkpoint string, read func(ctx context.Context) (string, error)) {
	t.Helper()
	if self == nil {
		return
	}
	self.passed = append(self.passed, checkpoint)
	if !self.chaos || self.checkpoint != checkpoint {
		return
	}
	bounded := func() (string, error) {
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return read(readCtx)
	}
	evs := world.Block(WorldBlockEvs)
	runCount := evs.RunCount()
	before, err := bounded()
	if err != nil || before == "" {
		t.Fatalf("%s's device could not read before the outage %s: %v", self.caseName, checkpoint, err)
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	if during, err := bounded(); err == nil {
		t.Fatalf("%s's device read %q afresh from a stopped EVS %s", self.caseName, during, checkpoint)
	}
	if _, available := evs.Status(); available {
		t.Fatalf("EVS came back by itself %s", checkpoint)
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	after, err := bounded()
	if err != nil || after != before || evs.RunCount() != runCount+1 {
		t.Fatalf("%s's device read %q after the outage %s, not %q: %v", self.caseName, after, checkpoint, before, err)
	}
	self.faults += 1
}

// The journey reached its end.
func (self *userBotSchedule) finish(t testing.TB) {
	t.Helper()
	if self == nil {
		return
	}
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	if !slices.Equal(self.passed, self.checkpoints) || self.faults != wantFaults {
		t.Fatalf("%s passed checkpoints %v with %d outages verified, not %v with %d", self.caseName, self.passed, self.faults, self.checkpoints, wantFaults)
	}
	self.completed = true
}

// The run's qualification, after the journey's own cleanups.
func (self *userBotSchedule) report(t testing.TB) {
	t.Helper()
	if self == nil || t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatalf("%s did not complete its scheduled journey", self.caseName)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
		self.caseName, self.variant, self.seed, self.chaos, self.faults)
}
