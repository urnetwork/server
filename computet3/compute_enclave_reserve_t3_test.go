//go:build sidecar_pending

package computet3

// Entry 23's enclave month reserve on the private stack's PostgreSQL and Redis (DESIGN-SECOND-PASS.md §48.13, §48.17's
// compute_reserve kind 1; D-TIER-6, D-TIER-15; TIER-9 to TIER-11's ledger part; tier-month-reserve-shapes): a month
// moves its 720 hours out of what the projection and the balance route admit on, so model calls never reach it; the
// enclave's booked interval draws it, and nothing else does; ending it early returns the rest to the second; at
// suspension a running enclave with a month is held from it while one without is refused; and a chargeback takes what
// the balance lacks from the month.

import (
	"context"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The enclave's month of 720 hours at the request's price, its period from the interval's slot.
func (self *computeT3Ledger) enclaveMonth(request *controller.ComputeIntervalHoldRequest) *controller.ComputeEnclaveReserveAnswer {
	self.t3.t.Helper()
	answer, err := controller.ComputeEnclaveReserveMonth(self.t3.env, self.t3.ctx, self.settings, &controller.ComputeEnclaveReserveRequest{
		NetworkId: self.networkId, EnclaveId: request.Source.EnclaveId, PricePerHourNanoUsd: request.PricePerHourNanoUsd,
		Source: model.ComputeReserveSourcePerson, Renew: true, At: request.At.UTC().Truncate(self.settings.EnclaveInterval),
	})
	if err != nil || answer == nil {
		self.t3.t.Fatalf("the month: %+v, %v", answer, err)
	}
	return answer
}

// The enclave's month as compute_reserve holds it.
func (self *computeT3Ledger) enclaveMonthRow(reserveId server.Id) (amount int64, drawn int64, returned int64, ended bool) {
	self.t3.t.Helper()
	amount = self.t3.queryInt(`SELECT amount_nano_usd FROM compute_reserve WHERE reserve_id = $1`, reserveId)
	drawn = self.t3.queryInt(`SELECT drawn_nano_usd FROM compute_reserve WHERE reserve_id = $1`, reserveId)
	returned = self.t3.queryInt(`SELECT coalesce(returned_nano_usd, 0) FROM compute_reserve WHERE reserve_id = $1`, reserveId)
	ended = self.t3.queryInt(`SELECT count(*) FROM compute_reserve WHERE reserve_id = $1 AND end_time IS NOT NULL`, reserveId) == 1
	return amount, drawn, returned, ended
}

// An interval settled for seconds of the slot and booked.
func (self *computeT3Ledger) settleEnclaveInterval(request *controller.ComputeIntervalHoldRequest, seconds int64) {
	self.t3.t.Helper()
	start := request.At.UTC().Truncate(self.settings.EnclaveInterval)
	end := start.Add(self.settings.EnclaveInterval)
	answer, err := controller.ComputeSettleInterval(self.t3.env, self.t3.ctx, self.settings, &controller.ComputeIntervalSettleRequest{
		Source: request.Source, At: request.At, RunningFrom: end.Add(-time.Duration(seconds) * time.Second), RunningUntil: end.Add(time.Minute),
		PinnedRates: func(_ context.Context, _ *model.ComputeOp) (int64, int64, error) {
			return request.PricePerHourNanoUsd, request.PricePerHourNanoUsd * 3 / 5, nil
		},
	})
	if err != nil || answer == nil || answer.State != controller.ComputeSettleSettled {
		self.t3.t.Fatalf("the interval's settlement: %+v, %v", answer, err)
	}
	if booked := self.book(); booked.BookedCount != 1 {
		self.t3.t.Fatalf("the interval's booking: %+v", booked)
	}
}

func TestComputeEnclaveMonthIsDrawnByItsEnclaveAloneAndReturnedToTheSecond(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		ledger := newComputeT3Ledger(t3)
		request := ledger.enclaveRequest(model.ComputeIntervalHoldRequested)
		credit, month := int64(30_000_000), int64(36_000*720)
		ledger.credit(model.ComputeLotKindPurchase, credit, request.At.Add(-time.Hour), nil)
		ledger.rebuildFromLedger()

		type draw struct {
			reserveId, chargeId server.Id
			amount              int64
		}
		var drawsLock sync.Mutex
		draws := []draw{}
		controller.SetComputeReserveDrawRecorder(func(reserve *model.ComputeReserve, charge *model.ComputeCharge, amount int64) {
			drawsLock.Lock()
			defer drawsLock.Unlock()
			draws = append(draws, draw{reserveId: reserve.ReserveId, chargeId: charge.ChargeId, amount: amount})
		})
		t.Cleanup(func() { controller.SetComputeReserveDrawRecorder(nil) })

		made := ledger.enclaveMonth(&request)
		if !made.Made || made.Unfunded || made.NeedNanoUsd != month || made.Reserve == nil || made.Reserve.AmountNanoUsd != month {
			t3.t.Fatalf("the month: %+v", made)
		}
		if again := ledger.enclaveMonth(&request); again.Made || again.Reserve == nil || again.Reserve.ReserveId != made.Reserve.ReserveId {
			t3.t.Fatalf("a second ask reserved again: %+v", again)
		}
		reserveId := made.Reserve.ReserveId
		available := credit - month
		if balance := ledger.balance(); balance.AvailableNanoUsd != available || balance.BalanceNanoUsd != available {
			t3.t.Fatalf("the balance with a month: %+v, want %d", balance, available)
		}
		ledger.rebuildFromLedger()
		ledger.checkEnclaveProjection(available, 0, 0)

		// a model call can't reach the month
		if refused := ledger.holdCall(ledger.teeRequest(available + 1)); refused.Admitted {
			t3.t.Fatalf("a call past available reached the month: %+v", refused)
		}

		// the enclave's interval is drawn from the month at its booking
		hold := ledger.holdEnclaveInterval(&request)
		if !hold.Admitted || hold.ReserveNanoUsd != 6_000 {
			t3.t.Fatalf("the interval: %+v, %+v", hold, hold.ComputeHoldAnswer)
		}
		ledger.settleEnclaveInterval(&request, 515)
		amount, drawn, _, ended := ledger.enclaveMonthRow(reserveId)
		if amount != month || drawn != 5_150 || ended {
			t3.t.Fatalf("the month after one interval: amount %d, drawn %d, ended %v", amount, drawn, ended)
		}
		if len(draws) != 1 || draws[0].reserveId != reserveId || draws[0].chargeId != hold.OpKey || draws[0].amount != 5_150 {
			t3.t.Fatalf("the draws: %+v", draws)
		}
		if account := ledger.account(); account.SettledNanoUsd != credit-5_150 {
			t3.t.Fatalf("the account after the draw: %+v", account)
		}
		if balance := ledger.balance(); balance.AvailableNanoUsd != available {
			t3.t.Fatalf("the interval the month paid for moved available: %+v, want %d", balance, available)
		}
		ledger.checkEnclaveProjection(available, 0, 0)

		// a call's charge draws nothing from the month
		ledger.call(1_000, 900)
		if booked := ledger.book(); booked.BookedCount != 1 {
			t3.t.Fatalf("the call's booking: %+v", booked)
		}
		if _, drawn, _, _ := ledger.enclaveMonthRow(reserveId); drawn != 5_150 || len(draws) != 1 {
			t3.t.Fatalf("a call drew the month: drawn %d, %+v", drawn, draws)
		}

		// stopping early returns the rest to the second
		end, err := controller.ComputeEnclaveReserveEnd(t3.env, t3.ctx, ledger.settings, ledger.networkId, request.Source.EnclaveId)
		if err != nil || end == nil || end.ReturnedNanoUsd != month-5_150 {
			t3.t.Fatalf("the end: %+v, %v", end, err)
		}
		if _, drawn, returned, ended := ledger.enclaveMonthRow(reserveId); drawn != 5_150 || returned != month-5_150 || !ended {
			t3.t.Fatalf("the ended month: drawn %d, returned %d, ended %v", drawn, returned, ended)
		}
		if balance := ledger.balance(); balance.AvailableNanoUsd != credit-5_150-900 {
			t3.t.Fatalf("the balance after the end: %+v", balance)
		}
		ledger.rebuildFromLedger()
		ledger.checkEnclaveProjection(credit-5_150-900, 0, 0)
		if again, err := controller.ComputeEnclaveReserveEnd(t3.env, t3.ctx, ledger.settings, ledger.networkId, request.Source.EnclaveId); err != nil || again.ReturnedNanoUsd != 0 {
			t3.t.Fatalf("a second end returned again: %+v, %v", again, err)
		}
	})
}

func TestComputeEnclaveMonthHoldsAtSuspensionAndAMonthlessEnclaveStops(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		ledger := newComputeT3Ledger(t3)
		withMonth := ledger.enclaveRequest(model.ComputeIntervalHoldRunning)
		without := ledger.enclaveRequest(model.ComputeIntervalHoldRunning)
		ledger.credit(model.ComputeLotKindPurchase, 30_000_000, withMonth.At.Add(-time.Hour), nil)
		if made := ledger.enclaveMonth(&withMonth); !made.Made {
			t3.t.Fatalf("the month: %+v", made)
		}
		t3.mustExec(`UPDATE compute_account SET state = $2, version = version + 1 WHERE network_id = $1`,
			ledger.networkId, int16(model.ComputeAccountStateSuspended))
		ledger.rebuildFromLedger()

		if refused := ledger.holdEnclaveInterval(&without); refused.Admitted || !refused.BalanceLimited {
			t3.t.Fatalf("a monthless enclave ran at suspension: %+v, %+v", refused, refused.ComputeHoldAnswer)
		}
		held := ledger.holdEnclaveInterval(&withMonth)
		if !held.Admitted || held.ReserveNanoUsd != 6_000 || held.BalanceLimited {
			t3.t.Fatalf("the month did not hold its enclave at suspension: %+v, %+v", held, held.ComputeHoldAnswer)
		}
	})
}

func TestComputeChargebackTakesWhatTheBalanceLacksFromTheMonth(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		ledger := newComputeT3Ledger(t3)
		request := ledger.enclaveRequest(model.ComputeIntervalHoldRequested)
		month := int64(36_000 * 720)
		ledger.credit(model.ComputeLotKindPurchase, 10_000_000, request.At.Add(-2*time.Hour), nil)
		charged := ledger.credit(model.ComputeLotKindPurchase, 20_000_000, request.At.Add(-time.Hour), nil)
		made := ledger.enclaveMonth(&request)
		if !made.Made {
			t3.t.Fatalf("the month: %+v", made)
		}
		answer, err := controller.ComputeReverseLot(t3.env, t3.ctx, ledger.settings, &controller.ComputeReverseRequest{
			Market: model.ComputeMarketStripe, MarketRef: "ref_" + charged.String(), Chargeback: true,
		})
		if err != nil || answer == nil {
			t3.t.Fatalf("the chargeback: %+v, %v", answer, err)
		}
		// 10 left against a month of 25.92: the month keeps 10 of it, the cut 15.92 neither drawn nor returned
		amount, drawn, returned, ended := ledger.enclaveMonthRow(made.Reserve.ReserveId)
		if amount != 10_000_000 || drawn != 0 || returned != 0 || ended {
			t3.t.Fatalf("the month after the chargeback: amount %d (from %d), drawn %d, returned %d, ended %v", amount, month, drawn, returned, ended)
		}
		if balance := ledger.balance(); balance.BalanceNanoUsd != 0 || balance.State != model.ComputeAccountStateSuspended {
			t3.t.Fatalf("the balance after the chargeback: %+v", balance)
		}
		var reserve *model.ComputeReserve
		err = t3.db.Tx(t3.ctx, func(tx operator.DbTx) error {
			var err error
			reserve, err = model.ComputeEnclaveReserveOpenInTx(t3.env, t3.ctx, tx, ledger.networkId, request.Source.EnclaveId, false)
			return err
		})
		if err != nil || reserve == nil || reserve.LeftNanoUsd() != 10_000_000 {
			t3.t.Fatalf("the cut month still runs: %+v, %v", reserve, err)
		}
	})
}
