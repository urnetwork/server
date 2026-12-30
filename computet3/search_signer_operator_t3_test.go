//go:build sidecar_pending

package computet3

// What an operator does to the signer from outside its process (searchsigner's operator.go), and each search engine's
// own share of a day, on PostgreSQL's rows.

import (
	"math/big"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// An engine that makes an address for each search is closed until an operator records a facilitator, and again once it
// is forgotten; the operator reads what was signed today and what stopped the signer, and clears that stop, by its name,
// once settlement has read to it and while the platform's stop stands.
func TestSearchSignerOperatorOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		world := newT3SearchSigner(t3)
		defer world.base.Close()
		defer func() { world.signer.Close() }()
		// past the chain's first block, whose number is no other than that of a signer that read none
		world.base.Mine(1)
		world.settle()
		finalized, _, _ := world.base.Heads()
		operator := searchsigner.NewSearchSignerOperator(t3.db, world.clock)
		state, err := operator.State(t3.ctx)
		if err != nil || state.ChainsStopped || state.WatcherStop != "" || len(state.Facilitators) != 0 || !state.FloatTime.IsZero() || !state.ListsStale {
			t.Fatalf("a new signer reads %+v (%v)", state, err)
		}
		payTo := sidecar.WebSearchAddress(computetest.NewFakeEvmKey("searchsigner t3", "payee").Address())
		if response, _ := world.sign("early", "early", payTo); response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_ENGINE_CLOSED {
			t.Fatalf("with no facilitator a sign answered %s", response.GetRefusal())
		}
		facilitator := sidecar.WebSearchAddress(computetest.NewFakeEvmKey("searchsigner t3", "facilitator").Address())
		if err := operator.AddFacilitator(t3.ctx, facilitator); err != nil {
			t.Fatal(err)
		}
		if response, signed := world.sign("one", "one", payTo); signed == nil {
			t.Fatalf("with a facilitator a sign answered %s", response.GetRefusal())
		}
		state, err = operator.State(t3.ctx)
		if err != nil || state.OpenValue != 10_000 || state.TodayValues[sidecar.WebSearchEngineParallel] != 10_000 || state.TodayValues[sidecar.WebSearchEngineBrave] != 0 ||
			len(state.Facilitators) != 1 || state.Facilitators[0] != facilitator || state.FinalizedBlock != finalized || state.FinalizedBlockTime.IsZero() {
			t.Fatalf("after one sign the operator reads %+v (%v)", state, err)
		}
		for _, held := range []bool{true, false} {
			if removed, err := operator.RemoveFacilitator(t3.ctx, facilitator); err != nil || removed != held {
				t.Fatalf("a facilitator forgotten answered %t (%v), want %t", removed, err, held)
			}
		}
		if response, _ := world.sign("late", "late", payTo); response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_ENGINE_CLOSED {
			t.Fatalf("with the facilitator forgotten a sign answered %s", response.GetRefusal())
		}
		if err := operator.AddFacilitator(t3.ctx, facilitator); err != nil {
			t.Fatal(err)
		}

		// a transfer the signer can't explain stops it; the operator reads which, and clears it once
		stranger := computetest.NewFakeEvmKey("searchsigner t3", "stranger")
		if _, err := world.base.Transfer(computetest.FakeEvmAddress(world.payer), stranger.Address(), big.NewInt(1)); err != nil {
			t.Fatal(err)
		}
		if result, err := world.signer.Watch(t3.ctx); err != nil || !result.Stopped {
			t.Fatalf("the watcher answered %+v (%v)", result, err)
		}
		if state, err = operator.State(t3.ctx); err != nil || state.WatcherStop != searchsigner.SearchSignerAlarmPayerTransfer {
			t.Fatalf("after the watcher's stop the operator reads %+v (%v)", state, err)
		}
		clear := func(title string, block uint64, want bool) {
			t.Helper()
			if cleared, err := operator.ClearWatcherStop(t3.ctx, searchsigner.SearchSignerAlarmPayerTransfer, block); err != nil || cleared != want {
				t.Fatalf("%s: clearing the stop answered %t (%v)", title, cleared, err)
			}
		}
		if answer, err := world.signer.OperatorStop(t3.ctx, 1); err != nil || !answer.GetAutomaticStop() {
			t.Fatalf("the platform's stop answered %v (%v)", answer, err)
		}
		clear("before settlement read to it", state.StopBlock, false)
		if result := world.settle(); !result.Stopped {
			t.Fatalf("settlement answered %+v", result)
		}
		if state, err = operator.State(t3.ctx); err != nil || state.FinalizedBlock < state.StopBlock || !state.ChainsStopped {
			t.Fatalf("after settlement the operator reads %+v (%v)", state, err)
		}
		clear("another block's", state.StopBlock+1, false)
		if cleared, err := operator.ClearWatcherStop(t3.ctx, searchsigner.SearchSignerAlarmNonceUnknown, state.StopBlock); err != nil || cleared {
			t.Fatalf("another reason's: clearing the stop answered %t (%v)", cleared, err)
		}
		if _, err := world.signer.OperatorStop(t3.ctx, 2); err != nil {
			t.Fatal(err)
		}
		clear("with the platform running", state.StopBlock, false)
		if _, err := world.signer.OperatorStop(t3.ctx, 3); err != nil {
			t.Fatal(err)
		}
		clear("the stop that stands", state.StopBlock, true)
		clear("again", state.StopBlock, false)
		// a running signer holds the stop until it starts again, and none signs until the platform runs
		if response, _ := world.sign("running", "running", payTo); response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_STOPPED {
			t.Fatalf("a running signer answered %s", response.GetRefusal())
		}
		world.signer.Close()
		world.start()
		if response, _ := world.sign("restarted", "restarted", payTo); response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_STOPPED {
			t.Fatalf("a signer restarted under the platform's stop answered %s", response.GetRefusal())
		}
		if _, err := world.signer.OperatorStop(t3.ctx, 4); err != nil {
			t.Fatal(err)
		}
		if response, signed := world.sign("resumed", "resumed", payTo); signed == nil {
			t.Fatalf("a restarted signer answered %s", response.GetRefusal())
		}
	})
}

// One engine's own cap for a day closes it alone: past it that engine's signs are refused and add nothing to the day.
func TestSearchSignerEngineDayCapOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		world := newT3SearchSigner(t3)
		defer world.base.Close()
		defer func() { world.signer.Close() }()
		world.signer.Close()
		world.settings.SearchEngines[sidecar.WebSearchEngineParallel].DayMaxValue = 15_000
		world.start()
		if err := world.signer.AddFacilitator(t3.ctx, sidecar.WebSearchAddress(computetest.NewFakeEvmKey("searchsigner t3", "facilitator").Address())); err != nil {
			t.Fatal(err)
		}
		world.settle()
		payTo := sidecar.WebSearchAddress(computetest.NewFakeEvmKey("searchsigner t3", "payee").Address())
		if response, signed := world.sign("one", "one", payTo); signed == nil {
			t.Fatalf("a sign under the cap answered %s", response.GetRefusal())
		}
		if response, _ := world.sign("two", "two", payTo); response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_ENGINE_CLOSED {
			t.Fatalf("a sign past the engine's cap answered %s", response.GetRefusal())
		}
		if value := t3.queryInt(`SELECT issued_value FROM search_signer_engine_day WHERE engine = $1`, sidecar.WebSearchEngineParallel); value != 10_000 {
			t.Fatalf("the engine's day holds %d", value)
		}
		if value := t3.queryInt(`SELECT issued_value FROM search_signer_day`); value != 10_000 {
			t.Fatalf("the day holds %d", value)
		}
	})
}
