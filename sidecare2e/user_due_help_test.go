//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DUE-22's helping work on a person's own device.
package sidecare2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

// What one helper may read, and the size of each file it finds, more than it
// can read before the test stops it. A file is all holes, so it takes no room.
const due22AheadBytes = int64(1) << 40

// DUE-22, helping work. While a model elsewhere answers Sam's agent, the laptop
// reads the agent's own files ahead, on a thread that takes only what nobody
// uses. At serious heat it stops though the model has not answered, and it
// begins again beside the next call once the laptop is cool. It is gone before
// the answer is used.
func TestE2eUserDue22Helps(t *testing.T) {
	run := parStockRunFor(t, "DUE-22", 2)
	closing := newParCaseClose(t, "DUE-22", "PAR-9 holds a seller's charges to its calls. This case asks what the laptop does beside one")
	settings := defaultDueHostSettings("laptop")
	// A volume of no stated speed holds no read back, and a helper counts what
	// it may read against the memory that is free.
	settings.BytesPerSecond, settings.Memory, settings.Available = 0, 4*due22AheadBytes, 3*due22AheadBytes
	laptop := newDueHost(settings)
	laptop.set(func(sample *sidecar.HarnessHostSample) { sample.Load = .1 })
	// The Harness looks at the laptop on a clock of its own, and only that one moves. On the laptop's, a step of five
	// seconds under a read of its settings is a store silent for more than three, and then a model elsewhere "needs a
	// connection" (DESIGN-COMPUTE 7.10).
	clock := newParClock()
	withParSellers(t, closing, 4*time.Minute, func(t testing.TB, ctx context.Context, sellers *parSellers) {
		sellers.acknowledge(ctx, t, directFixtureDisclosure)
		agent := sellers.open(t, "sam-notes", `,"tools":["read","rg"]`)
		// The second read proves that the first was handed on.
		read := func(change func(*sidecar.HarnessHostSample)) {
			t.Helper()
			laptop.set(change)
			for range 2 {
				count := laptop.measureCount()
				clock.advance(sidecar.DefaultHarnessSettings().Hosts.SampleInterval)
				laptop.awaitMeasure(ctx, t, count)
			}
		}
		awaitAsked := func(what string, stall *computetest.ScriptedStall) {
			t.Helper()
			select {
			case <-stall.Reached():
			case <-ctx.Done():
				t.Fatalf("%s never reached the seller: %v", what, ctx.Err())
			}
		}
		ask := func(label string, during func()) {
			t.Helper()
			before, answer := sellers.counts(), sellers.canary("DUE-22 "+label+" answer")
			look := parSellerTurn("", 20)
			look.Deltas, look.ToolCalls = nil, []*computetest.ScriptedToolCall{{Id: "due22-" + label, Name: "read", Arguments: `{"path":"index.txt"}`}}
			look, looking := parSellerHeld(look)
			defer looking.Release()
			turn, held := parSellerHeld(parSellerTurn(answer, 200))
			defer held.Release()
			sellers.engy.Script(look, turn)
			sellers.prompt(t, agent, "Where is the needle? "+sellers.canary("DUE-22 "+label+" prompt"))
			// The laptop's clock moves only once the seller has the request: the ask reads Sam's settings before that, and
			// a store with no answer for seconds of that clock counts as silent.
			awaitAsked("the "+label+" look", looking)
			// Nothing helps before the laptop was measured, which it is only
			// while a run is under way. The clock moves only while a call is
			// with the model, never under what the run asks before one.
			awaitParStall(ctx, t, looking, "the "+label+" look")
			read(func(*sidecar.HarnessHostSample) {})
			looking.Release()
			sellers.events.await(ctx, t, "the "+label+" look at the index", agent.Id(), 1, func(event *sidecar.HarnessEvent) bool {
				var id string
				return event.Type == sidecar.HarnessEventToolExecutionEnd && event.Decode("toolCallId", &id) && id == "due22-"+label
			})
			awaitParStall(ctx, t, held, "the "+label+" call")
			due22AwaitLowered(ctx, t, "the helper beside the "+label+" call", due22Later, 1)
			awaitAsked("the "+label+" answer", held)
			// It reads on past the next look at the laptop.
			read(func(*sidecar.HarnessHostSample) {})
			due22AwaitLowered(ctx, t, "the helper beside the "+label+" call, later on", due22Later, 1)
			during()
			held.Release()
			sellers.answered(ctx, t, agent, answer, parEngyModel)
			sellers.checkCalls(t, "the "+label+" calls", before, 2, 0)
			if threads := due22Lowered(t); len(threads) != 0 {
				t.Fatalf("after the %s answer something still ran lowered: %+v", label, threads)
			}
		}

		workspace := checkUserBotFileWorkspace(t, sellers.workspace, true)
		if err := os.WriteFile(filepath.Join(workspace, "index.txt"), []byte("The needle is in the notes.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// One file for each call: a helper goes on where the last one stopped,
		// and does not read a file again.
		for i := range 4 {
			path := filepath.Join(workspace, fmt.Sprintf("notes-%d.txt", i))
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, due22AheadBytes); err != nil {
				t.Fatal(err)
			}
		}
		// Under chaos the call the helper works beside is first turned away, so it is asked for again.
		allowed := run.meets(t, sellers.world, userRefusedAuthorization())
		ask("warm", func() {
			read(func(sample *sidecar.HarnessHostSample) { sample.Thermal = "serious" })
			due22AwaitNone(ctx, t, "serious heat")
			if !agent.Running() {
				t.Fatal("the model had answered before the helper stopped")
			}
			read(func(sample *sidecar.HarnessHostSample) { sample.Thermal = "nominal" })
		})
		allowed()
		// Or the answer to its settlement is lost, and it is settled once however often it is asked for.
		settled := run.meets(t, sellers.world, userLostBrokerAnswer(1, "/v1/infer/settle"))
		ask("cool", func() {})
		settled()
		sellers.checkServices(t)
		sellers.finishCase(ctx, t, closing, nil)
		if run != nil {
			run.completed = true
		}
	}, func(extension *directComputeExtension) {
		extension.laptop = func(settings *sidecar.SidecarSettings) {
			if settings.Harness == nil {
				settings.Harness = sidecar.DefaultHarnessSettings()
			}
			parHarnessClock(clock)(settings)
			settings.Harness.SetHostMeterForTest(laptop)
			settings.Harness.Hosts.PrefetchBytes = due22AheadBytes
		}
	})
}

// The next point of the case, as checkpoint, where the run's fault meets a request of the case's own instead of cutting
// EVS. The func it returns ends the fault, which must have acted by then.
func (self *parStockRun) meets(t testing.TB, world *World, fault sidecart3.T3ApiFault) (over func()) {
	t.Helper()
	if self == nil {
		return func() {}
	}
	index := self.reached
	self.reached++
	if !self.chaos || self.seed%uint64(self.checkpoints) != uint64(index) {
		return func() {}
	}
	run := &userVariantRun{Case: self.caseName, Chaos: true}
	ended := run.Disturb(t, world, 0, 1, fault)
	return func() {
		t.Helper()
		ended()
		self.cuts++
	}
}
