//go:build sidecar_pending

// Entry 23's enclave month reserve on the private stack's PostgreSQL and Redis (DESIGN-SECOND-PASS.md §48.13, §48.17's
// compute_reserve kind 1; D-TIER-6, D-TIER-15; TIER-9 to TIER-11's ledger part; tier-month-reserve-shapes): a month
// moves its 720 hours out of what the projection and the balance route admit on, so model calls never reach it; the
// enclave's booked interval draws it, and nothing else does; ending it early returns the rest to the second; at
// suspension a running enclave with a month is held from it while one without is refused; and a chargeback takes what
// the balance lacks from the month.
package computet3

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/operator-core/coretest"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"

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

// Only the owning enclave may draw from its month. Ending it twice must release the remainder just once.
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

// An enclave stopped and started within one interval has one month: the second start opens the ended month again,
// takes back from the balance exactly what the stop returned, and its interval draws it (ENC-4).
func TestComputeEnclaveMonthStartedAgainInItsInterval(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		ledger := newComputeT3Ledger(t3)
		request := ledger.enclaveRequest(model.ComputeIntervalHoldRequested)
		month := int64(36_000 * 720)
		// the month and little more: a second whole month beside the first is not in the balance
		credit := month + 10_000
		ledger.credit(model.ComputeLotKindPurchase, credit, request.At.Add(-time.Hour), nil)
		ledger.rebuildFromLedger()

		made := ledger.enclaveMonth(&request)
		if !made.Made || made.Reserve == nil {
			t3.t.Fatalf("the month: %+v", made)
		}
		if hold := ledger.holdEnclaveInterval(&request); !hold.Admitted {
			t3.t.Fatalf("the interval: %+v, %+v", hold, hold.ComputeHoldAnswer)
		}
		ledger.settleEnclaveInterval(&request, 515)
		end, err := controller.ComputeEnclaveReserveEnd(t3.env, t3.ctx, ledger.settings, ledger.networkId, request.Source.EnclaveId)
		if err != nil || end == nil || end.ReturnedNanoUsd != month-5_150 {
			t3.t.Fatalf("the end: %+v, %v", end, err)
		}

		again := ledger.enclaveMonth(&request)
		if !again.Made || again.Unfunded || again.NeedNanoUsd != month-5_150 || again.Reserve == nil || again.Reserve.ReserveId != made.Reserve.ReserveId {
			t3.t.Fatalf("the month started again: %+v", again)
		}
		amount, drawn, returned, ended := ledger.enclaveMonthRow(made.Reserve.ReserveId)
		if amount != month || drawn != 5_150 || returned != 0 || ended {
			t3.t.Fatalf("the month open again: amount %d, drawn %d, returned %d, ended %v", amount, drawn, returned, ended)
		}
		if balance := ledger.balance(); balance.AvailableNanoUsd != credit-month {
			t3.t.Fatalf("the balance with the month open again: %+v, want %d", balance, credit-month)
		}
		ledger.rebuildFromLedger()
		ledger.checkEnclaveProjection(credit-month, 0, 0)

		// the next incarnation's interval draws the same month, and its end returns the rest once
		request.Source.Incarnation += 1
		if hold := ledger.holdEnclaveInterval(&request); !hold.Admitted {
			t3.t.Fatalf("the second incarnation's interval: %+v, %+v", hold, hold.ComputeHoldAnswer)
		}
		ledger.settleEnclaveInterval(&request, 100)
		if _, drawn, _, _ := ledger.enclaveMonthRow(made.Reserve.ReserveId); drawn != 6_150 {
			t3.t.Fatalf("the month after both incarnations' intervals: drawn %d", drawn)
		}
		end, err = controller.ComputeEnclaveReserveEnd(t3.env, t3.ctx, ledger.settings, ledger.networkId, request.Source.EnclaveId)
		if err != nil || end == nil || end.ReturnedNanoUsd != month-6_150 {
			t3.t.Fatalf("the second end: %+v, %v", end, err)
		}
		if balance := ledger.balance(); balance.AvailableNanoUsd != credit-6_150 {
			t3.t.Fatalf("the balance after the second end: %+v, want %d", balance, credit-6_150)
		}
	})
}

// A reserved month keeps its enclave running when suspension blocks an uncovered interval.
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

// The last of the floor goes before a review suspends the account: in its hour of grace, or still low where the reviews
// fell behind. A part of an interval cuts its enclave off, so only the enclave with neither a month nor the indexer's 72
// hours takes the part.
func TestComputeEnclaveGraceKeepsTheIndexerAndAReservedMonth(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		for _, state := range []model.ComputeAccountState{model.ComputeAccountStateLow, model.ComputeAccountStateGrace} {
			ledger := newComputeT3Ledger(t3)
			withMonth := ledger.enclaveRequest(model.ComputeIntervalHoldRunning)
			without := ledger.enclaveRequest(model.ComputeIntervalHoldRunning)
			indexer := ledger.enclaveRequest(model.ComputeIntervalHoldRunning)
			indexer.Indexer = true
			// $0.02592, one month of the price and nothing beside it
			ledger.credit(model.ComputeLotKindPurchase, 25_920_000, withMonth.At.Add(-time.Hour), nil)
			if made := ledger.enclaveMonth(&withMonth); !made.Made {
				t3.t.Fatalf("%s: the month: %+v", state, made)
			}
			t3.mustExec(`UPDATE compute_account SET state = $2, negative_floor_nano_usd = 2000, version = version + 1 WHERE network_id = $1`,
				ledger.networkId, int16(state))
			ledger.rebuildFromLedger()

			for _, whole := range []struct {
				label   string
				request *controller.ComputeIntervalHoldRequest
			}{{label: "the reserved month", request: &withMonth}, {label: "the indexer's grace", request: &indexer}} {
				held := ledger.holdEnclaveInterval(whole.request)
				if !held.Admitted || held.ReserveNanoUsd != 6_000 || held.BalanceLimited {
					t3.t.Fatalf("%s: %s did not hold its interval whole: %+v, %+v", state, whole.label, held, held.ComputeHoldAnswer)
				}
				// the next one meets the same floor
				if _, err := controller.ComputeReleaseInterval(t3.env, t3.ctx, ledger.settings, whole.request.Source, whole.request.At); err != nil {
					t3.t.Fatalf("%s: release %s's interval: %v", state, whole.label, err)
				}
			}
			cut := ledger.holdEnclaveInterval(&without)
			if !cut.Admitted || cut.ReserveNanoUsd != 2_000 || !cut.BalanceLimited || cut.AffordableSeconds != 200 {
				t3.t.Fatalf("%s: an enclave with neither ran past the floor: %+v, %+v", state, cut, cut.ComputeHoldAnswer)
			}
		}
	})
}

// A chargeback may reach the reserved month only for the part the balance cannot cover.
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

// A keeper reserves through the normal broker constructor. Reading and changing that same month through the
// registered API must respect its sponsor and never debit or refund it twice.
func TestComputeEnclaveMonthOnTheSponsorRoutes(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		coretest.SetGlobalEnv(t3.t, t3.env)
		month := 720 * computeT3EnclavePricePerHourNanoUsd
		fixture := newComputeT3Enclave(t3, 2*month)
		request := fixture.launch()
		request.Kept = true
		fixture.approveLaunch(request)
		if _, err := fixture.orchestrator.Create(t3.ctx, request); err != nil {
			t3.t.Fatal(err)
		}
		enclaveId := request.Spec.EnclaveId
		sidecarId, memberId := operator.Id(fixture.sidecarId), operator.Id(fixture.memberId)
		caller := &handler.ComputeApiCaller{
			Credential: handler.ComputeApiCredentialSidecar, NetworkId: fixture.networkId, SidecarId: &sidecarId,
			MemberId: &memberId, Role: bridge.MemberRole_MEMBER_ROLE_OWNER, Consented: true,
		}
		call := func(method string, on *bool, wantStatus int, answer any) {
			t3.t.Helper()
			for _, route := range handler.ComputeApiRoutes(nil) {
				if route.Method != method || route.Path != "/compute/reserve" {
					continue
				}
				var body []byte
				var query url.Values
				if on != nil {
					var err error
					body, err = json.Marshal(&handler.ComputeReserveChange{EnclaveId: &enclaveId, On: on})
					if err != nil {
						t3.t.Fatal(err)
					}
				} else {
					query = url.Values{"enclave_id": {enclaveId.String()}}
				}
				served := route.Serve(t3.ctx, caller, query, body)
				if served.Status != wantStatus {
					t3.t.Fatalf("%s status %d, want %d: %s", method, served.Status, wantStatus, served.Body)
				}
				if answer != nil {
					if err := json.Unmarshal(served.Body, answer); err != nil {
						t3.t.Fatal(err)
					}
				}
				return
			}
			t3.t.Fatalf("missing %s /compute/reserve", method)
		}
		initial := &handler.ComputeReserveListAnswer{}
		call(http.MethodGet, nil, http.StatusOK, initial)
		if len(initial.Reserves) != 1 || initial.Reserves[0].AmountNanoUsd != month || !initial.Reserves[0].Open {
			t3.t.Fatalf("keeper's automatic month: %+v", initial)
		}
		other := operator.Id(server.NewId())
		caller.SidecarId = &other
		call(http.MethodPost, new(false), http.StatusForbidden, nil)
		caller.SidecarId = &sidecarId
		again := &handler.ComputeReserveChangeAnswer{}
		call(http.MethodPost, new(true), http.StatusOK, again)
		if again.Reserve == nil || again.Reserve.ReserveId != initial.Reserves[0].ReserveId {
			t3.t.Fatalf("the same month was not kept: %+v", again)
		}
		off := &handler.ComputeReserveChangeAnswer{}
		call(http.MethodPost, new(false), http.StatusOK, off)
		if off.ReturnedNanoUsd <= 0 || off.ReturnedNanoUsd > month {
			t3.t.Fatalf("first release: %+v", off)
		}
		replay := &handler.ComputeReserveChangeAnswer{}
		call(http.MethodPost, new(false), http.StatusOK, replay)
		if replay.ReturnedNanoUsd != 0 {
			t3.t.Fatalf("replayed release: %+v", replay)
		}
		if t3.queryInt(`SELECT count(*) FROM compute_enclave WHERE enclave_id = $1 AND month_off`, enclaveId) != 1 {
			t3.t.Fatal("the person's off is not kept with the enclave")
		}
		final := &handler.ComputeReserveListAnswer{}
		call(http.MethodGet, nil, http.StatusOK, final)
		if len(final.Reserves) != 1 || final.Reserves[0].Open || final.Reserves[0].ReturnedNanoUsd != off.ReturnedNanoUsd {
			t3.t.Fatalf("released month: %+v", final)
		}
		// the statement lists the month reserved and what came back; a Member's lists neither
		statementOf := func(role bridge.MemberRole) *handler.ComputeStatementAnswer {
			t3.t.Helper()
			reader := *caller
			reader.Role = role
			for _, route := range handler.ComputeApiRoutes(nil) {
				if route.Method != http.MethodGet || route.Path != "/compute/statement" {
					continue
				}
				month := time.UnixMilli(final.Reserves[0].PeriodStartMs).UTC().Format("2006-01")
				served := route.Serve(t3.ctx, &reader, url.Values{"month": {month}}, nil)
				statement := &handler.ComputeStatementAnswer{}
				if err := json.Unmarshal(served.Body, statement); err != nil || served.Status != http.StatusOK {
					t3.t.Fatalf("statement status %d, %v: %s", served.Status, err, served.Body)
				}
				return statement
			}
			t3.t.Fatal("missing GET /compute/statement")
			return nil
		}
		statement := statementOf(bridge.MemberRole_MEMBER_ROLE_OWNER)
		if len(statement.Reserves) != 1 || *statement.Reserves[0] != *final.Reserves[0] {
			t3.t.Fatalf("the statement's reserved months: %+v, want %+v", statement.Reserves, final.Reserves[0])
		}
		if mine := statementOf(bridge.MemberRole_MEMBER_ROLE_MEMBER); len(mine.Reserves) != 0 {
			t3.t.Fatalf("a Member's statement lists the network's reserved months: %+v", mine.Reserves)
		}
	})
}

// A failed renewal leaves its predecessor discoverable. Run the same boundary again after repairing the
// period and verify one continuous successor, without a second refund or a second debit.
func TestComputeEnclaveMonthRenewalRollsBackAndRetries(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		month := 720 * computeT3EnclavePricePerHourNanoUsd
		fixture := newComputeT3Enclave(t3, 3*month)
		request := fixture.launch()
		request.Kept = true
		fixture.approveLaunch(request)
		if _, err := fixture.orchestrator.Create(t3.ctx, request); err != nil {
			t3.t.Fatal(err)
		}
		read := func() *model.ComputeReserve {
			t3.t.Helper()
			open, err := controller.ComputeEnclaveReserveOpen(t3.env, t3.ctx, fixture.networkId, request.Spec.EnclaveId)
			if err != nil || open == nil || open.PeriodEnd == nil {
				t3.t.Fatalf("open month: %+v, %v", open, err)
			}
			return open
		}
		first := read()
		clocked := newComputeT3Clocked(t3, *first.PeriodEnd)
		broken := *clocked.settings
		broken.MonthReserveTime = 0
		if _, err := controller.ComputeEnclaveReserveRenewRun(clocked.env, t3.ctx, &broken); err == nil {
			t3.t.Fatal("a zero-length renewal was accepted")
		}
		if same := read(); same.ReserveId != first.ReserveId || same.AmountNanoUsd != month {
			t3.t.Fatalf("failed renewal changed the open month: %+v", same)
		}
		result, err := controller.ComputeEnclaveReserveRenewRun(clocked.env, t3.ctx, clocked.settings)
		if err != nil || result.RenewedCount != 1 || result.EndedCount != 1 {
			t3.t.Fatalf("retry: %+v, %v", result, err)
		}
		next := read()
		if next.ReserveId == first.ReserveId || !next.PeriodStart.Equal(*first.PeriodEnd) || next.AmountNanoUsd != month || next.Source != model.ComputeReserveSourceBalanceRenewal {
			t3.t.Fatalf("successor: %+v", next)
		}
		result, err = controller.ComputeEnclaveReserveRenewRun(clocked.env, t3.ctx, clocked.settings)
		if err != nil || result.RenewedCount != 0 || result.EndedCount != 0 || read().ReserveId != next.ReserveId {
			t3.t.Fatalf("replay: %+v, %v", result, err)
		}
	})
}

// A purchase funds the next month once after a gap at the new price.
func TestComputeEnclaveMonthTopUpAfterUnfundedRenewal(t *testing.T) {
	testComputeEnclaveMonthTopUp(t, false)
}

// A sponsor who cancelled during the gap keeps the credit available.
func TestComputeEnclaveMonthCancelledBeforeTopUp(t *testing.T) {
	testComputeEnclaveMonthTopUp(t, true)
}

// An unaffordable next month leaves the balance available until new credit arrives.
func testComputeEnclaveMonthTopUp(t *testing.T, cancel bool) {
	t.Helper()
	computeT3RenewRegister()
	runComputeT3(t, func(t3 *computeT3) {
		month := 720 * computeT3EnclavePricePerHourNanoUsd
		fixture := newComputeT3Enclave(t3, 2*month)
		request := fixture.launch()
		request.Kept = true
		fixture.approveLaunch(request)
		if _, err := fixture.orchestrator.Create(t3.ctx, request); err != nil {
			t3.t.Fatal(err)
		}
		enclaveId := request.Spec.EnclaveId
		first, err := controller.ComputeEnclaveReserveOpen(t3.env, t3.ctx, fixture.networkId, enclaveId)
		if err != nil || first == nil || first.PeriodEnd == nil {
			t3.t.Fatalf("missing initial month: %+v, %v", first, err)
		}
		t3.mustExec(`UPDATE compute_enclave SET price_per_hour_nano_usd = $3
			WHERE network_id = $1 AND enclave_id = $2`, fixture.networkId, enclaveId, 3*computeT3EnclavePricePerHourNanoUsd)
		// Check the warning boundary, then repeat the pass before the month ends.
		clocked := newComputeT3Clocked(t3, first.PeriodEnd.Add(-3*24*time.Hour-time.Second))
		run := func() *controller.ComputeEnclaveReserveRenewResult {
			t3.t.Helper()
			result, err := controller.ComputeEnclaveReserveRenewRun(clocked.env, t3.ctx, clocked.settings)
			if err != nil {
				t3.t.Fatal(err)
			}
			return result
		}
		hints := computeT3Notifier.hintCount(fixture.networkId)
		if result := run(); result.WarnedCount != 0 || computeT3Notifier.hintCount(fixture.networkId) != hints {
			t3.t.Fatalf("early renewal warning: %+v", result)
		}
		clocked.clock.Advance(time.Second)
		for range 2 {
			if result := run(); result.WarnedCount != 1 || result.EndedCount != 0 {
				t3.t.Fatalf("three-day renewal warning: %+v", result)
			}
		}
		var notices []*controller.ComputeNotice
		func() {
			computeT3Notifier.stateLock.Lock()
			defer computeT3Notifier.stateLock.Unlock()
			for _, notice := range computeT3Notifier.notices[fixture.networkId] {
				if notice.Kind == controller.ComputeNoticeMonthReserveDue {
					notices = append(notices, notice)
				}
			}
		}()
		if len(notices) != 1 || computeT3Notifier.hintCount(fixture.networkId) <= hints {
			t3.t.Fatalf("expected one billing notice and device hints, got %d notices", len(notices))
		}
		notice := notices[0]
		if notice.RetryTime == nil || !notice.RetryTime.Equal(*first.PeriodEnd) || notice.AmountNanoUsd != 3*month ||
			notice.BalanceNanoUsd >= notice.AmountNanoUsd || len(notice.AtRiskEnclaveIds) != 1 || notice.AtRiskEnclaveIds[0] != enclaveId || notice.Indexer {
			t3.t.Fatalf("incorrect renewal details: %+v", notice)
		}
		clocked.clock.AdvanceTo(*first.PeriodEnd)
		if result := run(); result.UnfundedCount != 1 || result.RenewedCount != 0 || result.EndedCount != 1 {
			t3.t.Fatalf("unfunded: %+v", result)
		}
		if result := run(); result.UnfundedCount != 0 || result.RenewedCount != 0 || result.EndedCount != 0 {
			t3.t.Fatalf("retry without new credit: %+v", result)
		}
		clocked.clock.Advance(time.Hour)
		if cancel {
			cancelled, err := controller.ComputeEnclaveReserveEnd(clocked.env, t3.ctx, clocked.settings, fixture.networkId, enclaveId)
			if err != nil || cancelled.ReturnedNanoUsd != 0 {
				t3.t.Fatalf("cancel: %+v, %v", cancelled, err)
			}
		}
		clocked.purchase(fixture.networkId, computeT3Usd(10), nil)
		result := run()
		next, err := controller.ComputeEnclaveReserveOpen(clocked.env, t3.ctx, fixture.networkId, enclaveId)
		if err != nil || result.EndedCount != 0 || result.UnfundedCount != 0 {
			t3.t.Fatalf("after purchase: %+v, %v", result, err)
		}
		if cancel {
			if next != nil || result.RenewedCount != 0 {
				t3.t.Fatalf("cancelled renewal was funded: %+v, %+v", next, result)
			}
			return
		}
		if result.RenewedCount != 1 || next == nil || next.AmountNanoUsd != 3*month || !next.PeriodStart.Equal(clocked.clock.Now()) {
			t3.t.Fatalf("renewal at the new price: %+v, %+v", next, result)
		}
		if replay := run(); replay.RenewedCount != 0 || replay.EndedCount != 0 {
			t3.t.Fatalf("top-up replay: %+v", replay)
		}
	})
}
