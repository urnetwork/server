//go:build sidecar_pending && sidecar_testhooks

package computet3

import (
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
)

// The broker's search ledger adapter and the booking worker use real SQL and
// Redis. The fixture supplies the authorization and settlement report at the
// adapter, and stops the booking goroutine at a witnessed transaction boundary.
func TestSearchBookingUninterruptedOnT3(t *testing.T) {
	runSearchBookingRecoveryT3(t, "", false)
}

func TestSearchBookingRecoversBeforeCommitWithRetainedRedisOnT3(t *testing.T) {
	runSearchBookingRecoveryT3(t, "compute_book.commit.before", false)
}

func TestSearchBookingRecoversAfterDropWithRetainedRedisOnT3(t *testing.T) {
	runSearchBookingRecoveryT3(t, "compute_book.drop.after", false)
}

func runSearchBookingRecoveryT3(t *testing.T, stop string, rebuild bool) {
	t.Helper()
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		ctx := t3.ctx
		const paid = int64(10_000_000_000)
		const fee = int64(12_000_000)
		const topUp = int64(1_000_000_000)
		credit := func(amount int64) *model.ComputeLot {
			t.Helper()
			answer, err := controller.ComputeCreditLot(t3.env, ctx, ledger.settings, &controller.ComputeCreditRequest{
				NetworkId: ledger.networkId, Kind: model.ComputeLotKindPurchase, Market: model.ComputeMarketGooglePlay,
				MarketRef: "search-booking-" + server.NewId().String(), AmountNanoUsd: amount,
			})
			if err != nil || answer == nil || !answer.Credited || !answer.Projected || answer.Lot == nil {
				t.Fatalf("credit %d nanoUSD: %+v, %v", amount, answer, err)
			}
			return answer.Lot
		}
		lot := credit(paid)
		minute := ledger.redisNow().Truncate(time.Minute)
		requestId := server.NewId()
		search := computeservice.NewComputeSearchLedger(t3.env, ledger.settings)
		hold := func(request *computeservice.ComputeSearchHoldRequest) *computeservice.ComputeSearchHoldAnswer {
			t.Helper()
			answer, err := search.Hold(ctx, request)
			if err != nil || answer == nil || answer.OpKey != request.OpKey {
				t.Fatalf("search hold %d: %+v, %v", request.Attempt, answer, err)
			}
			return answer
		}
		admit := func(attempt int16) *computeservice.ComputeSearchHoldRequest {
			t.Helper()
			opKey, _, err := controller.ComputeOpKeyForSearch(ledger.settings, ledger.networkId, requestId, attempt, minute)
			if err != nil {
				t.Fatal(err)
			}
			request := &computeservice.ComputeSearchHoldRequest{
				NetworkId: ledger.networkId, RequestId: requestId, Attempt: attempt, OpKey: opKey, Minute: minute,
				SidecarId: ledger.sidecarId, AgentId: &ledger.agentId, CatalogVersion: 3,
				Provider: computeservice.ComputeProviderCodeParallel, HoldNanoUsd: fee,
			}
			if answer := hold(request); !answer.Admitted || answer.Finished {
				t.Fatalf("search attempt %d was not admitted: %+v", attempt, answer)
			}
			return request
		}
		first, pending := admit(1), admit(2)
		checkProjection := func(stage string, settled, unsettled, holds, available int64) {
			t.Helper()
			got := ledger.read()
			if !got.Present || got.Marked || got.SettledNanoUsd != settled || got.UnsettledNanoUsd != unsettled ||
				got.HoldsNanoUsd != holds || got.AvailableNanoUsd() != available {
				t.Errorf("%s projection: present=%t marked=%t settled=%d unsettled=%d held=%d available=%d, want settled=%d unsettled=%d held=%d available=%d",
					stage, got.Present, got.Marked, got.SettledNanoUsd, got.UnsettledNanoUsd, got.HoldsNanoUsd, got.AvailableNanoUsd(),
					settled, unsettled, holds, available)
			}
		}
		checkProjection("admitted", paid, 0, 2*fee, paid-2*fee)
		report := &computeservice.ComputeSearchSettleRequest{
			NetworkId: ledger.networkId, OpKey: first.OpKey,
			Outcome: &model.ComputeOpOutcome{
				Units: model.ComputeUnits{Searches: 1}, AmountNanoUsd: fee, CostNanoUsd: 10_000_000, EndTime: minute, SettleTime: minute,
			},
		}
		settle := func(want controller.ComputeSettleState) {
			t.Helper()
			if state, err := search.Settle(ctx, report); err != nil || state != want {
				t.Fatalf("search settlement: %s, %v, want %s", state, err, want)
			}
		}
		settle(controller.ComputeSettleSettled)
		checkProjection("settled", paid, fee, fee, paid-2*fee)

		if stop == "" {
			if got := ledger.book(); got.BookedCount != 1 {
				t.Fatalf("uninterrupted booking: %+v", got)
			}
		} else {
			restore := computeT3StopAt(stop)
			defer restore()
			var bookErr error
			shard := model.ComputeOpShard(ledger.settings, ledger.networkId)
			computeT3RunStopped(func() {
				_, bookErr = controller.ComputeBook(t3.env, ctx, ledger.settings, shard)
			})
			if !restore() {
				t.Fatalf("booking did not reach %s: %v", stop, bookErr)
			}
			beforeCommit := stop == "compute_book.commit.before"
			wantState, wantSql := model.ComputeOpStateApplied, paid-fee
			if beforeCommit {
				wantState, wantSql = model.ComputeOpStateSettled, paid
			}
			op := ledger.op(first.OpKey)
			if op == nil || op.State != wantState || ledger.account().SettledNanoUsd != wantSql {
				t.Fatalf("%s SQL checkpoint: op=%+v, want state=%v balance=%d", stop, op, wantState, wantSql)
			}
			if stop == "compute_book.drop.after" {
				checkProjection("cut", paid-fee, 0, fee, paid-2*fee)
			} else {
				checkProjection("cut", paid, fee, fee, paid-2*fee)
			}
			if rebuild {
				ledger.rebuildFromLedger()
			}
			wantBooked := 0
			if beforeCommit {
				wantBooked = 1
			}
			if got := ledger.book(); got.BookedCount != wantBooked {
				t.Fatalf("restarted booking: %+v, want %d new charges", got, wantBooked)
			}
		}

		checkProjection("resumed booking", paid-fee, 0, fee, paid-2*fee)
		settle(controller.ComputeSettleRepeat)
		settle(controller.ComputeSettleRepeat)
		checkProjection("duplicate reports", paid-fee, 0, fee, paid-2*fee)
		if again := hold(first); again.Admitted || !again.Finished {
			t.Errorf("the finished search attempt took a new hold: %+v", again)
		}
		checkProjection("repeated admission", paid-fee, 0, fee, paid-2*fee)
		if got := ledger.book(); got.BookedCount != 0 {
			t.Errorf("repeated booking: %+v", got)
		}
		checkProjection("repeated booking", paid-fee, 0, fee, paid-2*fee)
		credit(topUp)
		checkProjection("next credit", paid-fee+topUp, 0, fee, paid-2*fee+topUp)

		if op := ledger.op(pending.OpKey); op == nil || op.State != model.ComputeOpStateOpen {
			t.Errorf("the other attempt lost its hold: %+v", op)
		}
		if state, err := search.Release(ctx, ledger.networkId, pending.OpKey); err != nil || state != controller.ComputeReleaseReleased {
			t.Fatalf("release the remaining hold: %s, %v", state, err)
		}
		checkProjection("remaining hold released", paid-fee+topUp, 0, 0, paid-fee+topUp)
		checkSearchBookingSpend(t3, ledger, first.OpKey, lot.LotId, minute, paid, fee, topUp)
	})
}

func checkSearchBookingSpend(t3 *computeT3, ledger *computeT3Ledger, opKey, lotId server.Id, minute time.Time, paid, fee, topUp int64) {
	t := t3.t
	t.Helper()
	if op := ledger.op(opKey); op == nil || op.State != model.ComputeOpStateApplied || op.Outcome == nil || op.Outcome.AmountNanoUsd != fee {
		t.Errorf("search row after recovery: %+v", op)
	}
	if settled := ledger.account().SettledNanoUsd; settled != paid-fee+topUp {
		t.Errorf("SQL settled=%d, want %d", settled, paid-fee+topUp)
	}
	if remaining := t3.queryInt("SELECT remaining_nano_usd FROM compute_lot WHERE lot_id = $1", lotId); remaining != paid-fee {
		t.Errorf("original lot remaining=%d, want %d", remaining, paid-fee)
	}
	if count := t3.queryInt("SELECT count(*) FROM compute_charge WHERE network_id = $1", ledger.networkId); count != 1 {
		t.Errorf("SQL charges=%d, want 1", count)
	}
	if amount := t3.queryInt("SELECT amount_nano_usd FROM compute_charge WHERE network_id = $1 AND charge_id = $2", ledger.networkId, opKey); amount != fee {
		t.Errorf("operation charge=%d, want %d", amount, fee)
	}
	if draw := t3.queryInt("SELECT amount_nano_usd FROM compute_charge_lot WHERE charge_id = $1 AND lot_id = $2", opKey, lotId); draw != fee {
		t.Errorf("operation draw=%d, want %d", draw, fee)
	}
	if count := t3.queryInt("SELECT coalesce(sum(searches), 0)::bigint FROM compute_charge_day WHERE network_id = $1 AND day = $2::date", ledger.networkId, minute.Format(time.DateOnly)); count != 1 {
		t.Errorf("daily searches=%d, want 1", count)
	}
	if amount := t3.queryInt("SELECT coalesce(sum(amount_nano_usd), 0)::bigint FROM compute_charge_total WHERE network_id = $1", ledger.networkId); amount != fee {
		t.Errorf("lifetime charge=%d, want %d", amount, fee)
	}
	if charged := ledger.counter(ledger.agentId, "c", model.ComputeBudgetAgent, model.ComputeBudgetPeriodDay, minute); charged != fee {
		t.Errorf("agent's daily charge=%d, want %d", charged, fee)
	}
	if reserved := ledger.counter(ledger.agentId, "r", model.ComputeBudgetAgent, model.ComputeBudgetPeriodDay, minute); reserved != 0 {
		t.Errorf("agent's reservation=%d after release, want 0", reserved)
	}
}
