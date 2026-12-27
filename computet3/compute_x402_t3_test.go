//go:build sidecar_pending

package computet3

// x402's compute credit on the private stack's PostgreSQL and Redis (AGENT-5, step 2; sidecar DESIGN-MCP.md §51.8;
// DESIGN-COMPUTE §48.8): a settlement delivered twice writes one lot of market x402 and moves the balance once; its
// reference in another network credits nothing; the check before payment holds the daily load and never the
// new-account limits; and the offer reads the balance admission reads.

import (
	"testing"
	"time"

	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The facilitator settles one payment twice: one lot, unique by its settlement, and the balance moved once.
func TestComputeX402CreditOnceBySettlement(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		clocked := newComputeT3Clocked(t3, time.Now().UTC())
		networkId := server.NewId()
		request := &controller.ComputeX402CreditRequest{
			NetworkId: networkId, SettlementId: "0xsynthetic_settlement_once", AmountNanoUsd: computeT3Usd(10),
		}
		first, err := controller.ComputeX402Credit(clocked.env, t3.ctx, clocked.settings, request)
		if err != nil {
			t.Fatal(err)
		}
		if !first.Credited || first.Lot.Market != model.ComputeMarketX402 || first.Lot.Kind != model.ComputeLotKindPurchase ||
			first.Lot.MarketRef != request.SettlementId || first.Account.SettledNanoUsd != computeT3Usd(10) {
			t.Fatalf("the first delivery: %+v %+v", first, first.Lot)
		}
		again, err := controller.ComputeX402Credit(clocked.env, t3.ctx, clocked.settings, request)
		if err != nil {
			t.Fatal(err)
		}
		if again.Credited || again.Lot.LotId != first.Lot.LotId {
			t.Fatalf("the second settlement: %+v", again)
		}
		if t3.queryInt(`SELECT count(*) FROM compute_lot WHERE network_id = $1`, networkId) != 1 ||
			t3.queryInt(`SELECT settled_nano_usd FROM compute_account WHERE network_id = $1`, networkId) != computeT3Usd(10) {
			t.Error("a second settlement credited again")
		}
		// an x402 lot names no payer
		if t3.queryInt(`SELECT count(*) FROM compute_payer_day`) != 0 {
			t.Error("an x402 credit counted to a payer")
		}
		// the same settlement in another network is no credit of it
		other := *request
		other.NetworkId = server.NewId()
		if _, err := controller.ComputeX402Credit(clocked.env, t3.ctx, clocked.settings, &other); err == nil {
			t.Error("another network's settlement credited")
		}
	})
}

// The check before payment holds the network's daily load ($1,500) and never a new account's limits ($100 a day),
// since a settled payment has no chargeback; and the offer reads the network's available balance.
func TestComputeX402CheckAndOffer(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		clocked := newComputeT3Clocked(t3, time.Now().UTC())
		networkId := server.NewId()

		// refused with a code while nothing can spend credit, and offered none
		computeT3SpendableOnce.Do(func() {
			controller.RegisterComputeSpendableService("computet3_test_spendable", computeT3SpendableSale)
		})
		closed, err := controller.ComputeX402Check(clocked.env, t3.ctx, clocked.settings, networkId, computeT3Usd(5))
		if err != nil || closed.Allowed || closed.Code() != string(controller.ComputeCheckoutRefusalSalesClosed) {
			t.Fatalf("a check while sales are closed: %+v %v", closed, err)
		}
		closedOffer, err := controller.ComputeX402OfferFor(clocked.env, t3.ctx, clocked.settings, &controller.ComputeX402OfferRequest{
			NetworkId: networkId, NeedNanoUsd: computeT3Usd(7),
		})
		if err != nil || closedOffer.Covered || closedOffer.Steps != 0 || closedOffer.ShortNanoUsd != computeT3Usd(7) ||
			closedOffer.Reason != string(controller.ComputeCheckoutRefusalSalesClosed) {
			t.Fatalf("an offer while sales are closed: %+v %v", closedOffer, err)
		}
		computeT3SpendableSale.open(networkId)

		// past a new account's $100 a day, still allowed
		for i := 0; i < 14; i += 1 {
			if _, err := controller.ComputeX402Credit(clocked.env, t3.ctx, clocked.settings, &controller.ComputeX402CreditRequest{
				NetworkId: networkId, SettlementId: "0xsynthetic_settlement_day_" + string(rune('a'+i)), AmountNanoUsd: computeT3Usd(100),
			}); err != nil {
				t.Fatal(err)
			}
		}
		answer, err := controller.ComputeX402Check(clocked.env, t3.ctx, clocked.settings, networkId, computeT3Usd(100))
		if err != nil {
			t.Fatal(err)
		}
		if !answer.Allowed {
			t.Fatalf("$1,500 in the day refused: %+v", answer.Breaches)
		}
		// one $5 step more passes the daily load
		answer, err = controller.ComputeX402Check(clocked.env, t3.ctx, clocked.settings, networkId, computeT3Usd(105))
		if err == nil {
			t.Fatalf("a $105 check was taken: %+v", answer)
		}
		if _, err := controller.ComputeX402Credit(clocked.env, t3.ctx, clocked.settings, &controller.ComputeX402CreditRequest{
			NetworkId: networkId, SettlementId: "0xsynthetic_settlement_day_last", AmountNanoUsd: computeT3Usd(100),
		}); err != nil {
			t.Fatal(err)
		}
		answer, err = controller.ComputeX402Check(clocked.env, t3.ctx, clocked.settings, networkId, computeT3Usd(5))
		if err != nil {
			t.Fatal(err)
		}
		if answer.Allowed || answer.Code() != "daily_limit" {
			t.Fatalf("past the daily load: %+v", answer)
		}

		// $1,500 available: a $1,507 need is short by $7, two steps
		offer, err := controller.ComputeX402OfferFor(clocked.env, t3.ctx, clocked.settings, &controller.ComputeX402OfferRequest{
			NetworkId: networkId, NeedNanoUsd: computeT3Usd(1507),
		})
		if err != nil {
			t.Fatal(err)
		}
		if offer.Covered || offer.Steps != 2 || offer.AmountNanoUsd != computeT3Usd(10) {
			t.Fatalf("the offer: %+v", offer)
		}
		offer, err = controller.ComputeX402OfferFor(clocked.env, t3.ctx, clocked.settings, &controller.ComputeX402OfferRequest{
			NetworkId: networkId, NeedNanoUsd: computeT3Usd(1000),
		})
		if err != nil || !offer.Covered {
			t.Fatalf("a covered need: %+v %v", offer, err)
		}
	})
}
