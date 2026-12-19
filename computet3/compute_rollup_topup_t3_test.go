//go:build sidecar_pending

// Check x402 retention through the same daily rollup that retires deleted accounts.
package computet3

import (
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/model"
)

// A held payment and a payment whose projection is still present survive a sweep.
// Once released they must expire, even though neither has a charge partition.
func TestComputeRollupTopupRetention(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		type payment struct {
			networkId server.Id
			opKey     server.Id
			admitted  time.Time
		}
		admit := func() payment {
			t.Helper()
			ledger := newComputeT3Ledger(t3)
			ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(1), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)
			ledger.rebuildFromLedger()
			topup := &model.ComputeX402TopupRequest{
				NetworkId: ledger.networkId,
				SidecarId: ledger.sidecarId,
				ClientId:  server.NewId(),
				AgentId:   ledger.agentId,
				TopupId:   server.NewId(),
				Quantity:  1,
				Lines:     ledger.lines(),
			}
			answer, err := model.ComputeX402Topup(t3.env, t3.ctx, ledger.settings, topup)
			if err != nil || answer == nil || answer.Outcome != model.ComputeHoldTaken || answer.Time.IsZero() {
				t.Fatalf("x402 admission %v %v", answer, err)
			}
			return payment{networkId: ledger.networkId, opKey: topup.TopupId, admitted: answer.Time}
		}
		eligible, held, pending := admit(), admit(), admit()
		check := func(item payment, want int64) {
			t.Helper()
			got := t3.queryInt("SELECT count(*) FROM compute_op WHERE op_key = $1 AND network_id = $2 AND kind = $3",
				item.opKey, item.networkId, int16(model.ComputeChargeKindX402Topup))
			if got != want {
				t.Errorf("operation %s has %d rows, want %d", item.opKey, got, want)
			}
		}
		t3.mustExec("INSERT INTO abuse_legal_hold (network_id, case_id, part, place_time) VALUES ($1, $2, 0, $3)",
			held.networkId, server.NewId(), held.admitted)
		t3.mustExec("UPDATE compute_op SET projection_dropped = NULL WHERE op_key = $1", pending.opKey)

		// The cutoff is strict. The first payment survives at its exact deadline.
		limit := model.DefaultComputeLedgerSettings().ChargeRetention
		rollup := newComputeT3Rollup(t3, eligible.admitted.Add(limit))
		rollup.pass(nil)
		check(eligible, 1)
		check(held, 1)
		check(pending, 1)

		// Advance beyond every independent payment's deadline, regardless of admission order.
		latest := max(time.Duration(0), held.admitted.Sub(eligible.admitted), pending.admitted.Sub(eligible.admitted))
		rollup.clock.Advance(latest + time.Second)
		rollup.pass(nil)
		check(eligible, 0)
		check(held, 1)
		check(pending, 1)
		t3.mustExec("UPDATE abuse_legal_hold SET expire_time = $2 WHERE network_id = $1", held.networkId, rollup.clock.Now())
		t3.mustExec("UPDATE compute_op SET projection_dropped = true WHERE op_key = $1", pending.opKey)
		rollup.pass(nil)
		check(held, 0)
		check(pending, 0)
	})
}
