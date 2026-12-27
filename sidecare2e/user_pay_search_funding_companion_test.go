//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
)

const pay2SearchFundingChild = "PAY2_SEARCH_FUNDING_CHILD_COMPANION "

// This companion isolates the stock search ledger's funding decision from
// provider traffic. It is distinct from PAY-2's unbuilt enclave running meter.
func TestE2eUserPay2SearchFunding(t *testing.T) {
	run := readUserPayRun(t, "PAY-2", 1)
	closing := newPayStripeClose(t, "PAY-2")
	requireUserHomeDowngradePrivateNetwork(t)
	checked := false
	child, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		checkPay2SignedFundingBoundary(ctx, world, run, closing)
		closing.finish(ctx, world.t)
		checked = true
	})
	const witness = "terms_current=true promo_only_refusals=2 refused_rows=0 signed_captures=1 paid_search_debits=1 signed_refunds=1 promo_unchanged=true"
	if !ranChild {
		if !checked {
			t.Fatal("the search funding companion did not finish its assertions")
		}
		fmt.Println(pay2SearchFundingChild + witness)
		run.qualify(t, nil, false)
		return
	}
	matches := 0
	for line := range strings.SplitSeq(string(child), "\n") {
		if payload, ok := strings.CutPrefix(line, pay2SearchFundingChild); ok {
			if payload != witness {
				t.Fatal("the private child reported an invalid funding witness")
			}
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("the private child emitted %d funding witnesses, want one", matches)
	}
	t.Log("SIDECAR_PAY2_SEARCH_FUNDING_COMPANION " + witness)
	run.qualify(t, child, true)
}

// A search is refused while the promotion is all the Team has, and is paid once a card's pack is there. The promotion
// pays for none of it.
func checkPay2SignedFundingBoundary(ctx context.Context, world *computeLedgerStripeFixture, run *userPayRun, closing *caseClose) {
	t := world.t
	t.Helper()
	const termsVersion = 1
	publication := computemodel.ComputeTermsClauseText{
		Clause: computemodel.ComputeTermsClauseWebSearch, Version: termsVersion,
		Text: "Private search terms for the synthetic funding boundary.",
	}
	defer handler.InstallComputeTermsPublicationForTest(nil, publication)()
	settings := DefaultWorldTeamSettings()
	settings.Name = "pay2-search-funding"
	settings.OwnerDeviceCount, settings.ReposFirst = 2, true
	settings.OwnerDeviceSettings = world.configureStripeBuyer
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	note := closing.tierNote(ctx, t, team.WorldNetwork)
	payerDevice, readerDevice := team.Owner.Devices()[0], team.Owner.Devices()[1]
	payerId, readerId := payerDevice.Sidecar().Identity(), readerDevice.Sidecar().Identity()
	networkId := sidecar.Id(team.NetworkId)
	if payerId == nil || readerId == nil || payerId.NetworkId != networkId || readerId.NetworkId != networkId ||
		payerId.SidecarId == readerId.SidecarId || payerDevice.MemberId != team.Owner.MemberId || readerDevice.MemberId != team.Owner.MemberId {
		t.Fatal("the payer and independent reader must be distinct enrolled devices of the same Owner")
	}
	world.awaitApiProjection(ctx, payerDevice)
	world.awaitApiProjection(ctx, readerDevice)
	payer, reader := world.client(payerDevice), world.client(readerDevice)
	computeledger.RegisterComputeSpendableService(settings.Name, computeLedgerStripeBuyer{networkId: networkId})
	search := computeservice.NewComputeSearchLedger(world.env, world.settings)

	if accepted, err := search.ClauseAccepted(ctx, networkId); err != nil || accepted {
		t.Fatalf("the private Team should start without a projected search acceptance: %t, %v", accepted, err)
	}
	terms, err := payer.Terms(ctx)
	if err != nil || terms == nil || !terms.MayAccept || terms.WebSearchClause == nil ||
		terms.WebSearchClause.Version != termsVersion || terms.WebSearchClause.Text != publication.Text {
		t.Fatalf("the Owner did not read the current web search clause: %v", err)
	}
	if _, err := payer.AcceptTerms(ctx, termsVersion); err != nil {
		t.Fatalf("accept the exact offered web search clause through the mounted API: %v", err)
	}
	view, err := reader.Terms(ctx)
	if err != nil || view == nil {
		t.Fatalf("the second Owner device did not read the terms: %v", err)
	}
	want := &sidecar.ComputeTermsAcceptance{Clause: sidecar.ComputeTermsClauseWebSearch,
		Version: termsVersion, MemberId: team.Owner.MemberId, AcceptTime: world.clock.Now()}
	requireUserPay2TermsAcceptance(t, "independent Owner device", view, want, true)
	if accepted, err := search.ClauseAccepted(ctx, networkId); err != nil || !accepted {
		t.Fatalf("the stock payment gate cannot see the Owner's accepted search clause: %t, %v", accepted, err)
	}

	const promoValue = 5 * computeLedgerCredit
	const paidCredits = 10
	const paidValue = paidCredits * computeLedgerCredit
	const searchValue = 2 * computeLedgerCredit
	const refundValue = paidValue - searchValue
	promotionClock := world.clock.Now()
	expiry := promotionClock.Add(30 * 24 * time.Hour)
	campaign := world.promo(ctx, promoValue)
	run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
	if campaign == nil || campaign.Code == "" {
		t.Fatal("the operator did not issue a private campaign code")
	}
	redemption, err := payer.Redeem(ctx, campaign.Code)
	if err != nil || redemption == nil || redemption.LotId == (sidecar.Id{}) || redemption.CreditNanoUsd != promoValue ||
		!redemption.ExpireTime.Equal(expiry) {
		t.Fatalf("the mounted campaign endpoint did not credit the expected promotional lot: %v", err)
	}
	wallet := func(total, promo, held int64) *sidecar.ComputeBalance {
		t.Helper()
		balance, err := reader.Balance(ctx)
		if err != nil || balance == nil || balance.BalanceNanoUsd != total || balance.AvailableNanoUsd != total-held ||
			balance.PromoNanoUsd != promo || balance.HeldNanoUsd != held {
			t.Fatalf("second Owner's wallet was %+v, want total=%d promo=%d held=%d: %v", balance, total, promo, held, err)
		}
		return balance
	}
	assertLot := func(stamp time.Time, lotId sidecar.Id, kind sidecar.ComputeLotKind, market sidecar.ComputeMarket, amount, rest int64, expiration *time.Time) {
		t.Helper()
		statement, err := reader.Statement(ctx, stamp.UTC().Format("2006-01"))
		if err != nil || statement == nil {
			t.Fatalf("read the second Owner's statement: %v", err)
		}
		matches := 0
		for _, lot := range statement.Lots {
			if lot == nil || lot.LotId != lotId {
				continue
			}
			matches++
			if lot.Kind != kind || lot.Market != market || lot.AmountNanoUsd != amount || lot.RemainingNanoUsd != rest ||
				!lot.CreateTime.Equal(stamp) || (lot.ExpireTime == nil) != (expiration == nil) ||
				(expiration != nil && !lot.ExpireTime.Equal(*expiration)) || (expiration != nil && (lot.ReversedTime != nil || lot.LapsedNanoUsd != nil)) {
				t.Fatalf("the enrolled reader's statement showed an unexpected lot: %+v", lot)
			}
		}
		if matches != 1 {
			t.Fatalf("the reader found %d occurrences of the original lot, want one", matches)
		}
	}
	promoLot := func() {
		assertLot(promotionClock, redemption.LotId, sidecar.ComputeLotKindPromotion, sidecar.ComputeMarketPromotion,
			promoValue, promoValue, &expiry)
	}
	freshRequest := func() *computeservice.ComputeSearchHoldRequest {
		t.Helper()
		requestId := sidecar.NewId()
		key, minute, err := computeledger.ComputeOpKeyForSearch(world.settings, networkId, requestId, 1, world.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		return &computeservice.ComputeSearchHoldRequest{NetworkId: networkId, RequestId: requestId, Attempt: 1,
			OpKey: key, Minute: minute, SidecarId: payerId.SidecarId, MemberId: &payerDevice.MemberId,
			CatalogVersion: 3, Provider: computeservice.ComputeProviderCodeParallel, HoldNanoUsd: searchValue}
	}
	refusePromoOnly := func(request *computeservice.ComputeSearchHoldRequest) {
		t.Helper()
		before := wallet(promoValue, promoValue, 0)
		answer, err := search.Hold(ctx, request)
		if err != nil || answer == nil || answer.Admitted || answer.Finished || answer.OpKey != request.OpKey ||
			answer.Refusal == nil || answer.Refusal.Code != computeservice.ComputeRefusalInsufficientQuota ||
			answer.Refusal.Reason != string(computeledger.ComputeRefusalBalance) || answer.Refusal.RetryAfter != 0 {
			t.Fatalf("offer priced under the total wallet must refuse because the eligible paid balance is zero: %+v, %v", answer, err)
		}
		row, err := computemodel.ComputeOpGet(world.env, ctx, networkId, request.OpKey)
		if row != nil || !errors.Is(err, computemodel.ErrComputeOpNotFound) {
			t.Fatalf("the refused offer persisted an operation or could not be audited: %+v, %v", row, err)
		}
		if wallet(promoValue, promoValue, 0).Version != before.Version {
			t.Fatal("the refused offer changed the visible wallet version")
		}
		promoLot()
	}
	request := freshRequest()
	refusePromoOnly(request)
	world.book(ctx, networkId, 0)

	intent, paid := world.purchase(ctx, payer, &sidecar.ComputeCheckoutArgs{Credits: paidCredits})
	if paid == nil || paid.LotId == redemption.LotId {
		t.Fatal("the signed Stripe purchase must be a different lot")
	}
	world.checkCharge(intent, paidValue, 0)
	wallet(promoValue+paidValue, promoValue, 0)
	answer, err := search.Hold(ctx, request)
	if err != nil || answer == nil || !answer.Admitted || answer.Finished || answer.Refusal != nil || answer.OpKey != request.OpKey {
		t.Fatalf("the same ledger offer must hold only after signed paid funding: %+v, %v", answer, err)
	}
	wallet(promoValue+paidValue, promoValue, searchValue)
	// Drive the real ledger with a synthetic accounting outcome. This does
	// not call a search provider, issue a voucher, or represent a paid result.
	settle := &computeservice.ComputeSearchSettleRequest{NetworkId: networkId, OpKey: request.OpKey,
		Outcome: &computemodel.ComputeOpOutcome{AmountNanoUsd: searchValue, CostNanoUsd: searchValue / 2,
			Units: computemodel.ComputeUnits{Searches: 1}, EndTime: request.Minute, SettleTime: world.clock.Now()}}
	for _, want := range []computeledger.ComputeSettleState{computeledger.ComputeSettleSettled, computeledger.ComputeSettleRepeat} {
		if got, err := search.Settle(ctx, settle); err != nil || got != want {
			t.Fatalf("search ledger settlement returned %q, want %q: %v", got, want, err)
		}
	}
	world.book(ctx, networkId, 1)
	wallet(promoValue+refundValue, promoValue, 0)
	promoLot()
	assertLot(paid.CreateTime, paid.LotId, sidecar.ComputeLotKindPurchase, sidecar.ComputeMarketStripe, paidValue, refundValue, nil)

	refund, err := payer.Refund(ctx, paid.LotId)
	if err != nil || refund == nil || refund.LotId != paid.LotId || refund.RefundedNanoUsd != refundValue {
		t.Fatalf("the private refund did not pay back exactly the unspent paid balance: %+v, %v", refund, err)
	}
	beforeReplay := wallet(promoValue, promoValue, 0)
	deliverComputeStripeEvent(t, ctx, world.stripe, "charge.refunded")
	repeat, err := reader.Refund(ctx, paid.LotId)
	if err != nil || repeat == nil || *repeat != *refund || world.stripe.RequestCount("POST /v1/refunds") != 1 ||
		wallet(promoValue, promoValue, 0).Version != beforeReplay.Version {
		t.Fatalf("signed webhook and browser refund replay changed the existing refund: %+v, %v", repeat, err)
	}
	world.checkCharge(intent, paidValue, refundValue)
	refusePromoOnly(freshRequest())
	world.book(ctx, networkId, 0)
	assertLot(paid.CreateTime, paid.LotId, sidecar.ComputeLotKindPurchase, sidecar.ComputeMarketStripe, paidValue, 0, nil)
	charges, err := reader.Charges(ctx, "")
	if err != nil || charges == nil || charges.NextCursor != "" || len(charges.Charges) != 1 ||
		charges.Charges[0] == nil || charges.Charges[0].Charge == nil {
		t.Fatalf("second Owner did not see exactly one retained settled search row: %v", err)
	}
	charge := charges.Charges[0].Charge
	if charge.ChargeId != request.OpKey || charge.Kind != sidecar.ComputeChargeKindWebSearch || charge.SidecarId != payerId.SidecarId ||
		charge.MemberId == nil || *charge.MemberId != team.Owner.MemberId || charge.AmountNanoUsd != searchValue || charge.Units.Searches != 1 {
		t.Fatalf("the single search debit lost its actual device, member, operation or figures: %+v", charge)
	}
	closing.expectWallets(ctx, t, &payWallet{
		network: team.WorldNetwork, credited: promoValue + paidValue, givenBack: refundValue, files: []*caseRepoFile{note},
		kindSpent:  map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindWebSearch: searchValue},
		statements: []string{"repo_create(directory)", "sidecar_admit", "repo_create", "repo_grant"},
	})
}
