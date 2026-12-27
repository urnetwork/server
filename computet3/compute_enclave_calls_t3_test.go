//go:build sidecar_pending

package computet3

// An agents' enclave's own calls through the real ledger (DESIGN-COMPUTE §9.4): they count to its sponsor on the row and
// to the enclave's own budget, which spans its incarnations, through the loss of the cache that counts them.

import (
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// §16.5's $5 day for a tagged sidecar: the first incarnation spends $3 and is lost, so the second has $2, whoever
// rebuilds the lost projection, and its sponsor's laptop keeps its own.
func TestComputeEnclaveBudgetSpansItsIncarnations(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(100))
		ledger := computeservice.NewComputeDirectLedger(t3.env, direct.settings)
		first, second, laptop := server.NewId(), server.NewId(), server.NewId()
		hold := func(sidecarId server.Id, amount float64, incarnationIds ...sidecar.Id) *computeservice.ComputeDirectHoldAnswer {
			t.Helper()
			memberId := sidecar.Id(direct.memberId)
			answer, err := ledger.Hold(t3.ctx, &computeservice.ComputeDirectHoldRequest{
				NetworkId: sidecar.Id(direct.networkId), RequestId: sidecar.NewId(), SidecarId: sidecar.Id(sidecarId), MemberId: &memberId,
				Tagged: sidecarId != laptop, IncarnationIds: incarnationIds, CatalogId: direct.catalogId, CatalogVersion: 3,
				Provider: computeservice.ComputeProviderCode(direct.providerId), PriceRead: 1764000000000,
				HoldNanoUsd: computeT3Usd(amount), CostliestNanoUsd: computeT3Usd(amount),
			})
			if err != nil {
				t.Fatal(err)
			}
			return answer
		}
		admit := func(label string, sidecarId server.Id, amount float64, incarnationIds ...sidecar.Id) server.Id {
			t.Helper()
			answer := hold(sidecarId, amount, incarnationIds...)
			if !answer.Admitted {
				t.Fatalf("%s was refused: %+v", label, answer.Refusal)
			}
			return server.Id(answer.OpKey)
		}
		// held is what an open call's reservation keeps, which may come back; budget what is spent for good
		refuse := func(label string, amount float64, reason controller.ComputeRefusalReason) {
			t.Helper()
			answer := hold(second, amount, sidecar.Id(first))
			if answer.Admitted || answer.Refusal == nil || answer.Refusal.Code != computeservice.ComputeRefusalInsufficientQuota ||
				answer.Refusal.Reason != string(reason) {
				t.Fatalf("%s: admitted %t, refusal %+v, want %s", label, answer.Admitted, answer.Refusal, reason)
			}
		}
		settle := func(opKey server.Id, amount float64) {
			t.Helper()
			direct.settleDirect(opKey, computeT3DirectReceipt{servedModelId: "glm-5.2", chargeNanoUsd: computeT3Usd(amount)})
		}

		opKey := admit("the first incarnation's $3", first, 3)
		if op := direct.op(opKey); op == nil || op.MemberId == nil || server.Id(*op.MemberId) != direct.memberId || server.Id(op.SidecarId) != first {
			t.Fatalf("the enclave's operation %+v", op)
		}
		settle(opKey, 3)
		if charged := direct.charged(first, model.ComputeBudgetTagged); charged != computeT3Usd(3) {
			t.Fatalf("the first incarnation was charged %d", charged)
		}
		refuse("a restarted enclave's $3 past the $2 left", 3, controller.ComputeRefusalBudget)
		open := admit("the restarted enclave's $1", second, 1, sidecar.Id(first))
		admit("the sponsor's laptop's $4", laptop, 4)

		mark := func() {
			t.Helper()
			if err := model.ComputeProjectionMarkRebuild(t3.env, t3.ctx, direct.networkId); err != nil {
				t.Fatal(err)
			}
		}
		// the laptop's call rebuilds the marked projection, and keeps what both incarnations count
		mark()
		admit("the laptop's rebuild", laptop, 0.5)
		if charged := direct.charged(first, model.ComputeBudgetTagged); charged != computeT3Usd(3) {
			t.Fatalf("the laptop's rebuild left the first incarnation %d", charged)
		}
		refuse("the enclave's $1.5 after the laptop's rebuild, its own $1 open", 1.5, controller.ComputeRefusalHeld)
		settle(open, 1)
		refuse("the enclave's $1.5 after the laptop's rebuild", 1.5, controller.ComputeRefusalBudget)
		// and the enclave's own call rebuilds before it reads what is left
		mark()
		refuse("the enclave's $1.5 after its own rebuild", 1.5, controller.ComputeRefusalBudget)
		last := admit("the enclave's last $1", second, 1, sidecar.Id(first))
		refuse("a cent past the day, the last $1 open", 0.01, controller.ComputeRefusalHeld)
		settle(last, 1)
		refuse("a cent past the day", 0.01, controller.ComputeRefusalBudget)
		if charged := direct.charged(laptop, model.ComputeBudgetDevice); charged != 0 {
			t.Fatalf("the laptop was charged %d with no call settled", charged)
		}
	})
}

// The scripts read what an enclave's other incarnations count where they check its cap, so no moment and no raise opens
// a second one: an incarnation's call not yet confirmed holds its room against the next's, and a cap a person raised is
// the whole enclave's. What stands beside a line is only read: nothing is reserved or charged to it.
func TestComputeEnclaveCapCountsWhatStandsBesideIt(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		network := newComputeT3Network(t3)
		network.rebuild(1, computeT3Usd(100), computeT3Usd(5), 0, model.ComputeAccountStateActive)
		first, second := server.NewId(), server.NewId()
		line := func(own server.Id, beside ...sidecar.Id) []*model.ComputeBudgetLine {
			day := computeT3DayLine(own, model.ComputeBudgetTagged, computeT3Usd(5))
			day.Beside = &model.ComputeBudgetBeside{SubjectIds: beside}
			return []*model.ComputeBudgetLine{day}
		}
		want := func(label string, got *model.ComputeHoldResult, outcome model.ComputeHoldOutcome) {
			t.Helper()
			if got.Outcome != outcome {
				t.Fatalf("%s: %s, want %s", label, got.Outcome, outcome)
			}
		}
		beside := sidecar.Id(first)

		// $3 of the day's $5 taken by the first incarnation and not confirmed: $3 more would pass the day
		open := server.NewId()
		want("the first incarnation's $3", network.hold(open, computeT3Usd(3), line(first)), model.ComputeHoldTaken)
		want("$3 beside an unconfirmed $3", network.hold(server.NewId(), computeT3Usd(3), line(second, beside)), model.ComputeHoldHeld)
		if network.confirm(open, first) != model.ComputeScriptConfirmed {
			t.Fatal("the first incarnation's call did not confirm")
		}
		want("$3 beside a confirmed $3", network.hold(server.NewId(), computeT3Usd(3), line(second, beside)), model.ComputeHoldHeld)
		if network.settle(open, computeT3Usd(3), time.Now(), nil, first) != model.ComputeScriptSettled {
			t.Fatal("the first incarnation's call did not settle")
		}
		want("$3 beside a spent $3", network.hold(server.NewId(), computeT3Usd(3), line(second, beside)), model.ComputeHoldBudget)

		// a person raises the day to $6: $3 is left of it, not $6
		outcome, err := model.ComputeProjectionRaise(t3.env, t3.ctx, network.settings, &model.ComputeBudgetRaise{
			NetworkId: network.networkId, ApprovalId: server.NewId(), SubjectId: second, Period: model.ComputeBudgetPeriodDay,
			AmountNanoUsd: computeT3Usd(6), CreateTime: network.redisNow(),
		})
		if err != nil || outcome != model.ComputeScriptRaised {
			t.Fatalf("the raise: %s %v", outcome, err)
		}
		want("$4 under a raise to $6", network.hold(server.NewId(), computeT3Usd(4), line(second, beside)), model.ComputeHoldBudget)
		last := server.NewId()
		want("$3 under a raise to $6", network.hold(last, computeT3Usd(3), line(second, beside)), model.ComputeHoldTaken)
		if network.confirm(last, second) != model.ComputeScriptConfirmed {
			t.Fatal("the raised call did not confirm")
		}
		now := network.redisNow()
		if reserved := network.counter(first, "r", model.ComputeBudgetTagged, model.ComputeBudgetPeriodDay, now); reserved != 0 {
			t.Errorf("the call reserved %d on the incarnation beside it", reserved)
		}
		if reserved := network.counter(second, "r", model.ComputeBudgetTagged, model.ComputeBudgetPeriodDay, now); reserved != computeT3Usd(3) {
			t.Errorf("the call reserved %d on its own", reserved)
		}
	})
}

// §6.7, §9.7: whose a charge is outlives its operation's row, which booking deletes within seconds of the call, so an
// enclave's dispute of its own call is known as its own before the booking and after it, and nobody else's ever is.
func TestComputeEnclaveOwnsItsBookedCharge(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		direct := newComputeT3Direct(t3)
		direct.fund(computeT3Usd(100))
		ledger := computeservice.NewComputeDirectLedger(t3.env, direct.settings)
		enclave, laptop := server.NewId(), server.NewId()
		call := func(sidecarId server.Id) server.Id {
			t.Helper()
			memberId := sidecar.Id(direct.memberId)
			answer, err := ledger.Hold(t3.ctx, &computeservice.ComputeDirectHoldRequest{
				NetworkId: sidecar.Id(direct.networkId), RequestId: sidecar.NewId(), SidecarId: sidecar.Id(sidecarId), MemberId: &memberId,
				Tagged: sidecarId == enclave, CatalogId: direct.catalogId, CatalogVersion: 3,
				Provider: computeservice.ComputeProviderCode(direct.providerId), PriceRead: 1764000000000,
				HoldNanoUsd: computeT3Usd(1), CostliestNanoUsd: computeT3Usd(1),
			})
			if err != nil || !answer.Admitted {
				t.Fatalf("the hold: %+v, %v", answer, err)
			}
			return server.Id(answer.OpKey)
		}
		require := func(label string, networkId server.Id, chargeId server.Id, want bool) {
			t.Helper()
			own, err := ledger.ChargedTo(t3.ctx, sidecar.Id(networkId), sidecar.Id(chargeId), sidecar.Id(enclave))
			if err != nil || own != want {
				t.Errorf("%s: the enclave's own %t, %v, want %t", label, own, err, want)
			}
		}
		own, laptops := call(enclave), call(laptop)
		for _, opKey := range []server.Id{own, laptops} {
			direct.settleDirect(opKey, computeT3DirectReceipt{servedModelId: "glm-5.2", chargeNanoUsd: computeT3Usd(1)})
		}
		require("its charge before the booking", direct.networkId, own, true)
		require("the laptop's charge before the booking", direct.networkId, laptops, false)

		if booked := direct.book(); booked.BookedCount != 2 {
			t.Fatalf("the booking: %+v", booked)
		}
		if direct.op(own) != nil || direct.op(laptops) != nil {
			t.Fatal("a booked call's row stands")
		}
		require("its booked charge", direct.networkId, own, true)
		require("the laptop's booked charge", direct.networkId, laptops, false)
		require("its booked charge, named by another network", server.NewId(), own, false)
		require("a charge nobody made", direct.networkId, server.NewId(), false)
	})
}
