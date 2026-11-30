//go:build sidecar_pending

package computet3

// Searches in the ledger on the private stack's PostgreSQL and Redis, running the search path's real Lua (BAL-M13-02;
// DESIGN-COMPUTE §9.6, §9.7, §9.11, §9.13, §14.5, §21.5, §21.8, D-BAL-14; R2-08's search acceptance): attempts two and
// one settled in one minute, in reverse order and each reported twice, with attempt three lapsed, are exactly two
// charges; promotional credit alone holds no search, while it holds a call; a search's booking draws past the
// promotions; grace and suspension refuse a search; and the purge deletes searches' rows from 71 h 55 min, a refund's
// with its search's, the day and lifetime rows still counting them. The search cap's override is in
// server/sidecarctl's cmd_compute_search_cap_server_test.go, through the command.

import (
	"testing"
	"time"

	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// A search's price at the gateway's $0.01: $0.012 (§21.8).
var computeT3SearchPrice = computeT3Usd(0.012)

// Parallel's provider code (§4.6), as computeservice's provider table numbers it.
const computeT3ParallelCode = int16(8)

// One attempt of request's search, authorized at authorizedAt, as the broker's admission asks the ledger to hold it.
func (self *computeT3Ledger) searchRequest(requestId server.Id, attempt int16, authorizedAt time.Time) *controller.ComputeSearchHoldRequest {
	agentId := self.agentId
	return &controller.ComputeSearchHoldRequest{
		NetworkId: self.networkId, RequestId: requestId, Attempt: attempt, AuthorizedAt: authorizedAt,
		SidecarId: self.sidecarId, AgentId: &agentId, CatalogVersion: 3, Provider: computeT3ParallelCode,
		HoldNanoUsd: computeT3SearchPrice, Lines: self.lines(), Budgets: self.budgets(),
	}
}

func (self *computeT3Ledger) holdSearch(request *controller.ComputeSearchHoldRequest) *controller.ComputeHoldAnswer {
	self.t3.t.Helper()
	answer, err := controller.ComputeSearchHold(self.t3.env, self.t3.ctx, self.settings, request)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return answer
}

// An admitted attempt of request's search.
func (self *computeT3Ledger) admitSearch(requestId server.Id, attempt int16, authorizedAt time.Time) *controller.ComputeHoldAnswer {
	self.t3.t.Helper()
	answer := self.holdSearch(self.searchRequest(requestId, attempt, authorizedAt))
	if !answer.Admitted {
		self.t3.t.Fatalf("attempt %d was not admitted: %+v, finished %v", attempt, answer.Refusal, answer.Finished)
	}
	return answer
}

// The signer's report of a used authorization, as SRCH's settlement gives it: one search, its amount the hold, its cost
// the $0.01 paid, its end the authorization's minute.
func (self *computeT3Ledger) settleSearch(answer *controller.ComputeHoldAnswer) *controller.ComputeSettleAnswer {
	self.t3.t.Helper()
	settled, err := controller.ComputeSettle(self.t3.env, self.t3.ctx, self.settings, &controller.ComputeSettleRequest{
		NetworkId: self.networkId, OpKey: answer.OpKey, Path: model.ComputeHoldPathSearch,
		Outcome: &controller.ComputeOutcome{
			Units: model.ComputeUnits{Searches: 1}, AmountNanoUsd: computeT3SearchPrice, CostNanoUsd: computeT3Usd(0.01),
			EndTime: answer.StartTime, SettleTime: time.Now().UTC().Truncate(time.Minute),
		},
		Budgets: self.budgets(),
	})
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return settled
}

// A booked search of the network at authorizedAt, its key.
func (self *computeT3Ledger) bookedSearch(authorizedAt time.Time) server.Id {
	self.t3.t.Helper()
	answer := self.admitSearch(server.NewId(), 1, authorizedAt)
	if settled := self.settleSearch(answer); settled.State != controller.ComputeSettleSettled {
		self.t3.t.Fatalf("the search did not settle: %+v", settled)
	}
	self.book()
	return answer.OpKey
}

// Two attempts settled in one minute are two charges: attempt 2 then attempt 1, each report delivered twice, and
// attempt 3 lapsed and released, book exactly two charges in that minute, two searches in its day row and in the
// lifetime totals; the same attempt asked again holds nothing more, settled or released; a report after the booking
// books nothing.
func TestSearchAttemptsTwoAndOneInOneMinuteAreTwoCharges(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		now := time.Now().UTC()
		ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(10), now.Add(-time.Hour), nil)
		ledger.rebuildFromLedger()
		minute := now.Truncate(time.Minute)
		requestId := server.NewId()
		attempts := []*controller.ComputeHoldAnswer{}
		for attempt := int16(1); attempt <= 3; attempt += 1 {
			answer := ledger.admitSearch(requestId, attempt, minute.Add(time.Duration(attempt)*10*time.Second))
			if !answer.StartTime.Equal(minute) {
				t.Fatalf("attempt %d starts at %v, not its minute %v", attempt, answer.StartTime, minute)
			}
			if op := ledger.op(answer.OpKey); op == nil || op.State != model.ComputeOpStateOpen || op.Attempt == nil || *op.Attempt != attempt ||
				op.SubjectRef != requestId || op.Kind != model.ComputeChargeKindWebSearch {
				t.Fatalf("attempt %d's row: %+v", attempt, op)
			}
			attempts = append(attempts, answer)
		}
		if attempts[0].OpKey == attempts[1].OpKey || attempts[1].OpKey == attempts[2].OpKey {
			t.Fatal("two attempts share a key")
		}
		if projection := ledger.read(); projection.HoldsNanoUsd != 3*computeT3SearchPrice {
			t.Fatalf("holds %d after three attempts", projection.HoldsNanoUsd)
		}
		// reversed order, each report twice
		for _, answer := range []*controller.ComputeHoldAnswer{attempts[1], attempts[0]} {
			if settled := ledger.settleSearch(answer); settled.State != controller.ComputeSettleSettled {
				t.Fatalf("a report: %+v", settled)
			}
			if again := ledger.settleSearch(answer); again.State != controller.ComputeSettleRepeat {
				t.Fatalf("a repeated report: %+v", again)
			}
		}
		// attempt 3 lapsed: released, and a late report of it books nothing
		if state := ledger.release(attempts[2].OpKey); state != controller.ComputeReleaseReleased {
			t.Fatalf("the lapse: %s", state)
		}
		if late := ledger.settleSearch(attempts[2]); late.State != controller.ComputeSettleReleased {
			t.Fatalf("a report of the lapsed attempt: %+v", late)
		}
		// the same attempts asked again hold nothing more
		for _, index := range []int{0, 2} {
			again := ledger.holdSearch(ledger.searchRequest(requestId, int16(index+1), minute.Add(50*time.Second)))
			if again.Admitted || !again.Finished || again.OpKey != attempts[index].OpKey {
				t.Errorf("attempt %d asked again: %+v", index+1, again)
			}
		}
		if result := ledger.book(); result.BookedCount != 2 {
			t.Fatalf("the booking: %+v", result)
		}
		charges := t3.queryInt(`SELECT count(*) FROM compute_charge WHERE network_id = $1 AND kind = $2 AND start_time = $3`,
			ledger.networkId, int16(model.ComputeChargeKindWebSearch), minute)
		if charges != 2 {
			t.Errorf("%d charges in the minute, want 2", charges)
		}
		day := model.ComputeUtcDay(minute).Format(time.DateOnly)
		if searches := t3.queryInt(`SELECT sum(searches)::bigint FROM compute_charge_day WHERE network_id = $1 AND kind = $2 AND day = $3::date`,
			ledger.networkId, int16(model.ComputeChargeKindWebSearch), day); searches != 2 {
			t.Errorf("the day row counts %d searches", searches)
		}
		if count := t3.queryInt(`SELECT sum(count)::bigint FROM compute_charge_day WHERE network_id = $1 AND kind = $2 AND day = $3::date`,
			ledger.networkId, int16(model.ComputeChargeKindWebSearch), day); count != 2 {
			t.Errorf("the day row counts %d charges", count)
		}
		if searches := t3.queryInt(`SELECT sum(searches)::bigint FROM compute_charge_total WHERE network_id = $1 AND kind = $2`,
			ledger.networkId, int16(model.ComputeChargeKindWebSearch)); searches != 2 {
			t.Errorf("the lifetime totals count %d searches", searches)
		}
		if amount := t3.queryInt(`SELECT sum(amount_nano_usd)::bigint FROM compute_charge_total WHERE network_id = $1`, ledger.networkId); amount != 2*computeT3SearchPrice {
			t.Errorf("the lifetime totals charge %d", amount)
		}
		// the booked searches' rows are kept, applied, for the purge; a report after the booking books nothing
		for _, index := range []int{0, 1} {
			if op := ledger.op(attempts[index].OpKey); op == nil || op.State != model.ComputeOpStateApplied {
				t.Errorf("attempt %d's row after the booking: %+v", index+1, op)
			}
			if late := ledger.settleSearch(attempts[index]); late.State != controller.ComputeSettleRepeat {
				t.Errorf("attempt %d reported after the booking: %+v", index+1, late)
			}
		}
		if again := ledger.book(); again.BookedCount != 0 || again.AppliedCount != 0 {
			t.Errorf("a second booking: %+v", again)
		}
		if projection := ledger.read(); projection.HoldsNanoUsd != 0 || projection.UnsettledNanoUsd != 0 ||
			projection.SettledNanoUsd != computeT3Usd(10)-2*computeT3SearchPrice {
			t.Errorf("the projection after: %+v", projection)
		}
	})
}

// A network whose balance is promotional credit alone holds no search, which promotional credit never pays (§9.11),
// while the same credit holds a call; a purchase lets the search hold.
func TestSearchHoldRefusedWhenOnlyPromotionalCreditIsLeft(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		now := time.Now().UTC()
		expire := now.Add(10 * 24 * time.Hour)
		ledger.credit(model.ComputeLotKindPromotion, computeT3Usd(5), now.Add(-time.Hour), &expire)
		ledger.rebuildFromLedger()
		if projection := ledger.read(); projection.SettledNanoUsd != computeT3Usd(5) || projection.PromoNanoUsd != computeT3Usd(5) {
			t.Fatalf("the projection: %+v", projection)
		}
		answer := ledger.holdSearch(ledger.searchRequest(server.NewId(), 1, now))
		if answer.Admitted || answer.Refusal == nil || answer.Refusal.Reason != controller.ComputeRefusalBalance {
			t.Fatalf("a search on promotional credit: %+v", answer)
		}
		if op := ledger.op(answer.OpKey); op != nil {
			t.Errorf("a refused search wrote its row: %+v", op)
		}
		if call := ledger.holdCall(ledger.teeRequest(computeT3SearchPrice)); !call.Admitted {
			t.Fatalf("a call on promotional credit: %+v", call.Refusal)
		}
		ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(1), now.Add(-time.Minute), nil)
		ledger.rebuildFromLedger()
		if after := ledger.holdSearch(ledger.searchRequest(server.NewId(), 1, now)); !after.Admitted {
			t.Fatalf("a search after a purchase: %+v", after.Refusal)
		}
	})
}

// A search's booking draws past the promotions to the purchase, even with the promotion the first lot in §9.4's order;
// the promotion keeps what it had.
func TestSearchDrawsPassOverPromotions(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		now := time.Now().UTC()
		expire := now.Add(10 * 24 * time.Hour)
		promotionId := ledger.credit(model.ComputeLotKindPromotion, computeT3Usd(2), now.Add(-time.Hour), &expire)
		purchaseId := ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(5), now.Add(-2*time.Hour), nil)
		ledger.rebuildFromLedger()
		searchKey := ledger.bookedSearch(now)
		if drawn := t3.queryInt(`SELECT count(*) FROM compute_charge_lot WHERE charge_id = $1 AND lot_id = $2`, searchKey, promotionId); drawn != 0 {
			t.Error("the search drew the promotion")
		}
		if drawn := t3.queryInt(`SELECT coalesce(sum(amount_nano_usd), 0)::bigint FROM compute_charge_lot WHERE charge_id = $1 AND lot_id = $2`, searchKey, purchaseId); drawn != computeT3SearchPrice {
			t.Errorf("the search drew %d from the purchase", drawn)
		}
		if remaining := t3.queryInt(`SELECT remaining_nano_usd FROM compute_lot WHERE lot_id = $1`, promotionId); remaining != computeT3Usd(2) {
			t.Errorf("the promotion keeps %d", remaining)
		}
		if remaining := t3.queryInt(`SELECT remaining_nano_usd FROM compute_lot WHERE lot_id = $1`, purchaseId); remaining != computeT3Usd(5)-computeT3SearchPrice {
			t.Errorf("the purchase keeps %d", remaining)
		}
	})
}

// In grace a search is refused for the balance though the account still holds credit, and suspended likewise (§9.9).
func TestSearchRefusedInGrace(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		now := time.Now().UTC()
		ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(1), now.Add(-time.Hour), nil)
		for _, state := range []model.ComputeAccountState{model.ComputeAccountStateGrace, model.ComputeAccountStateSuspended} {
			t3.mustExec(`UPDATE compute_account SET state = $2, version = version + 1 WHERE network_id = $1`, ledger.networkId, int16(state))
			ledger.rebuildFromLedger()
			if projection := ledger.read(); projection.State != state || projection.SettledNanoUsd != computeT3Usd(1) {
				t.Fatalf("the projection: %+v", projection)
			}
			answer := ledger.holdSearch(ledger.searchRequest(server.NewId(), 1, now))
			if answer.Admitted || answer.Refusal == nil || answer.Refusal.Reason != controller.ComputeRefusalBalance {
				t.Errorf("a search in state %s: %+v", state, answer)
			}
		}
		// active again, it holds
		t3.mustExec(`UPDATE compute_account SET state = $2, version = version + 1 WHERE network_id = $1`, ledger.networkId, int16(model.ComputeAccountStateActive))
		ledger.rebuildFromLedger()
		if answer := ledger.holdSearch(ledger.searchRequest(server.NewId(), 1, now)); !answer.Admitted {
			t.Errorf("a search once active again: %+v", answer.Refusal)
		}
	})
}

// From 71 h 55 min a search's charge, its lot draws and its row go, booked or released, and a refund's with its
// search's; a search a minute younger stays; one whose refund is not yet booked waits for a later run, and stands as
// the oldest row, which the purge pages on past 72 hours; the day and lifetime rows still count every deleted charge.
func TestSearchRowsDeletableFrom71h55m(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		now := time.Now().UTC()
		ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(10), now.Add(-80*time.Hour), nil)
		ledger.rebuildFromLedger()
		old := now.Add(-72 * time.Hour).Truncate(time.Minute)
		booked := ledger.bookedSearch(old)
		younger := ledger.bookedSearch(now.Add(-71*time.Hour - 54*time.Minute))
		lapsed := ledger.admitSearch(server.NewId(), 1, old.Add(10*time.Second))
		if state := ledger.release(lapsed.OpKey); state != controller.ComputeReleaseReleased {
			t.Fatalf("the lapse: %s", state)
		}
		refunded := ledger.bookedSearch(old.Add(20 * time.Second))
		refund := func(chargeId server.Id) server.Id {
			networkId := ledger.networkId
			answer, err := controller.ComputeRefundCharge(t3.env, t3.ctx, ledger.settings, &controller.ComputeRefundChargeRequest{NetworkId: &networkId, ChargeId: chargeId})
			if err != nil || answer.Gone || !answer.Write.Written {
				t.Fatalf("the refund of %s: %+v, %v", chargeId, answer, err)
			}
			return controller.ComputeOpKeyForRefund(chargeId)
		}
		refundKey := refund(refunded)
		ledger.book()
		// a refund not yet booked: written after the last booking
		pending := ledger.bookedSearch(old.Add(30 * time.Second))
		pendingRefundKey := refund(pending)

		deleted, err := controller.ComputeDeleteSearchRows(t3.env, t3.ctx, ledger.settings, now.Add(-ledger.settings.SearchChargePurgeAge), 100)
		if err != nil {
			t.Fatal(err)
		}
		if deleted.DeletedCount != 3 || deleted.DeferredCount != 1 {
			t.Errorf("deleted %d, deferred %d: want the booked, the lapsed and the refunded searches, the pending one waiting", deleted.DeletedCount, deleted.DeferredCount)
		}
		if deleted.OldestTime == nil || !deleted.OldestTime.Equal(old) {
			t.Errorf("the oldest kept is %v, want the pending search's minute %v", deleted.OldestTime, old)
		}
		for label, opKey := range map[string]server.Id{"booked": booked, "lapsed": lapsed.OpKey, "refunded": refunded, "its refund": refundKey} {
			if op := ledger.op(opKey); op != nil {
				t.Errorf("the %s search's row stands: %+v", label, op)
			}
			if t3.queryInt(`SELECT count(*) FROM compute_charge WHERE charge_id = $1`, opKey) != 0 ||
				t3.queryInt(`SELECT count(*) FROM compute_charge_lot WHERE charge_id = $1`, opKey) != 0 {
				t.Errorf("the %s search's charge or draws stand", label)
			}
		}
		for label, opKey := range map[string]server.Id{"younger": younger, "pending": pending, "its pending refund": pendingRefundKey} {
			if op := ledger.op(opKey); op == nil {
				t.Errorf("the %s row went", label)
			}
		}
		if t3.queryInt(`SELECT count(*) FROM compute_charge WHERE charge_id = $1`, younger) != 1 ||
			t3.queryInt(`SELECT count(*) FROM compute_charge_lot WHERE charge_id = $1`, younger) == 0 {
			t.Error("the younger search's charge or draws went")
		}
		// the day and lifetime rows still count the four booked searches, the refund netted out
		if searches := t3.queryInt(`SELECT sum(searches)::bigint FROM compute_charge_day WHERE network_id = $1 AND kind = $2`,
			ledger.networkId, int16(model.ComputeChargeKindWebSearch)); searches != 4 {
			t.Errorf("the day rows count %d searches", searches)
		}
		if amount := t3.queryInt(`SELECT sum(amount_nano_usd)::bigint FROM compute_charge_total WHERE network_id = $1 AND kind = $2`,
			ledger.networkId, int16(model.ComputeChargeKindWebSearch)); amount != 3*computeT3SearchPrice {
			t.Errorf("the lifetime totals charge %d, want three searches net of the refund", amount)
		}
		// once its refund is booked, the pending search goes too, and nothing older stands
		ledger.book()
		again, err := controller.ComputeDeleteSearchRows(t3.env, t3.ctx, ledger.settings, now.Add(-ledger.settings.SearchChargePurgeAge), 100)
		if err != nil {
			t.Fatal(err)
		}
		if again.DeletedCount != 1 || again.DeferredCount != 0 || again.OldestTime == nil || !again.OldestTime.After(old) {
			t.Errorf("the second run: %+v", again)
		}
		if ledger.op(pending) != nil || ledger.op(pendingRefundKey) != nil {
			t.Error("the pending search or its refund stands after its refund was booked")
		}
	})
}
