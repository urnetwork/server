//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What PAY-5 to PAY-7 share beside their stories: the compute world that ends in the shared close (INTEGRATION.md 10.3),
// and the one additional fault a chaos run adds to each Also case.
package sidecare2e

import (
	"context"
	"testing"
	"time"
)

// Runs a case on the direct compute world and ends it in closing, with a private note in the buyer's store that no
// charge, treasury step or log may hold.
func runPayClosedCompute(t *testing.T, closing *caseClose, run func(context.Context, *directComputeWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newTierLedgerWorld(t, closing)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		closing.tierNote(ctx, t, world.addNetwork(ctx, "dana-note", 1, nil))
		run(ctx, newDirectComputeWorld(t, ctx, world))
		closing.finish(ctx, t)
	})
}

// Restarts the ledger's broker and waits until caller's device is admitted to the new one, once under chaos.
func (self *directComputeWorld) restartPayBroker(ctx context.Context, caller *directComputeCaller, qualification *tierQualification) {
	t := self.t
	t.Helper()
	broker := self.Block(worldBlockComputeLedger)
	runs := broker.RunCount()
	if err := self.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	self.awaitBroker(ctx)
	self.awaitCaller(ctx, caller.device)
	if broker.RunCount() != runs+1 {
		t.Fatalf("the broker's restart took it from run %d to %d", runs, broker.RunCount())
	}
	qualification.faults++
}

// Under chaos, restarts evs once.
func restartPayEvs(t testing.TB, world *World, qualification *tierQualification) {
	t.Helper()
	if !qualification.chaos {
		return
	}
	evs := world.Block(WorldBlockEvs)
	runs := evs.RunCount()
	if err := world.Restart(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	if evs.RunCount() != runs+1 {
		t.Fatalf("evs' restart took it from run %d to %d", runs, evs.RunCount())
	}
	qualification.faults++
}
