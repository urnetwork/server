//go:build sidecar_pending

// Exercise concurrent x402 top-ups and budget recovery after Redis loses its copy.
package computet3

import (
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/model"
)

// Two concurrent presentations count once, against the same budget as calls.
// Dropping Redis loses neither the debit nor a subsequent payee's refusal.
func TestComputeX402TopupChargesOnlyTheBudgetOnce(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		ledger := newComputeT3Ledger(t3)
		ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(1), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)
		ledger.rebuildFromLedger()
		ask := &model.ComputeX402TopupRequest{
			NetworkId: ledger.networkId, SidecarId: ledger.sidecarId, ClientId: server.NewId(), AgentId: ledger.agentId,
			TopupId: server.NewId(), Quantity: 1, Lines: ledger.lines(),
		}
		type result struct {
			answer *model.ComputeHoldResult
			err    error
		}
		results := make(chan result, 2)
		for range cap(results) {
			go func() {
				answer, err := model.ComputeX402Topup(t3.env, t3.ctx, ledger.settings, ask)
				results <- result{answer: answer, err: err}
			}()
		}
		first, second := <-results, <-results
		for _, got := range []result{first, second} {
			if got.err != nil || got.answer.Outcome != model.ComputeHoldTaken {
				t.Fatalf("payment admission %v %v", got.answer, got.err)
			}
		}
		if !first.answer.Time.Equal(second.answer.Time) {
			t.Fatal("duplicate retry received a second timestamp")
		}
		check := func(want int64) {
			t.Helper()
			if actual := ledger.counter(ledger.agentId, "c", model.ComputeBudgetAgent, model.ComputeBudgetPeriodDay, first.answer.Time); actual != want {
				t.Fatalf("agent day count %d, want %d", actual, want)
			}
			if balance := ledger.read(); balance.AvailableNanoUsd() != computeT3Usd(1) || balance.UnsettledNanoUsd != 0 || balance.HoldsNanoUsd != 0 {
				t.Fatalf("budget-only top-up touched the balance %+v", balance)
			}
		}
		check(computeT3Usd(5))
		ledger.rebuildFromLedger()
		check(computeT3Usd(5))
		another := *ask
		another.Quantity++
		if _, err := model.ComputeX402Topup(t3.env, t3.ctx, ledger.settings, &another); !errors.Is(err, model.ErrComputeOpArgs) {
			t.Fatalf("changed amount gave %v", err)
		}
		another.Quantity = 1
		another.TopupId = server.NewId()
		refused, err := model.ComputeX402Topup(t3.env, t3.ctx, ledger.settings, &another)
		if err != nil || refused.Outcome != model.ComputeHoldBudget || refused.Line != ask.Lines[0] {
			t.Fatalf("second payment must name the day's line %v %v", refused, err)
		}
		if call := ledger.holdCall(ledger.teeRequest(1)); call.Admitted {
			t.Fatal("call passed the agent's exhausted day budget")
		}
		claim := func(clientId server.Id, want bool) {
			t.Helper()
			got, err := model.ComputeX402TopupClaim(t3.env, t3.ctx, ask.NetworkId, clientId, ask.TopupId, computeT3Usd(5))
			if err != nil || got != want {
				t.Fatalf("claimed %t, want %t, error %v", got, want, err)
			}
		}
		claim(server.NewId(), false)
		claim(ask.ClientId, true)
		claim(ask.ClientId, false)
		if err := model.ComputeX402TopupVoid(t3.env, t3.ctx, ask.NetworkId, ask.TopupId); err != nil {
			t.Fatal(err)
		}
		if !ledger.read().Marked {
			t.Fatal("an undone top-up left stale counters readable")
		}
		ledger.rebuildFromLedger()
		check(0)
		claim(ask.ClientId, false)
	})
}
