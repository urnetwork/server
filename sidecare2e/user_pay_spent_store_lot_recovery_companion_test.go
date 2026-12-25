//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const pay2SpentStoreMarker = "PAY2_SPENT_STORE_LOT_RECOVERY_COMPANION "
const pay2SpentStoreFacts = "store_refunded=1 self_serve_store_refused=true original_debits=1 original_draws=1 paid_backfills=1 promo_untouched=true stripe_captures=1 stripe_refunds=0"

// TestE2eUserPay2SpentStoreLot uses an enrolled Owner and a
// separate enrolled reader, the mounted signed App Store and Stripe handlers,
// and an ordinary Core compute client. The initial inference accounting
// outcome is synthetic and books through the real ledger. No model or enclave
// is invoked, and this is not the exact PAY-2 selector.
func TestE2eUserPay2SpentStoreLot(t *testing.T) {
	run := readUserPayRun(t, "PAY-2", 1)
	closing := newPayStripeClose(t, "PAY-2")
	requireLoopbackOnly(t, "the spent-store-lot fixture")
	complete := false
	child, parent := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		checkPay2SignedSpentStoreLotRecovery(ctx, world, run, closing)
		closing.finish(ctx, world.t)
		complete = true
	})
	if !parent {
		if !complete {
			t.Fatal("the private child did not complete the spent-store-lot assertions")
		}
		fmt.Println(pay2SpentStoreMarker + pay2SpentStoreFacts)
		run.qualify(t, nil, false)
		return
	}
	count := 0
	for line := range strings.SplitSeq(string(child), "\n") {
		if facts, found := strings.CutPrefix(line, pay2SpentStoreMarker); found {
			if facts != pay2SpentStoreFacts {
				t.Fatal("the child emitted an invalid spent-store-lot witness")
			}
			count++
		}
	}
	if count != 1 {
		t.Fatalf("private child emitted %d spent-store-lot witnesses, want one", count)
	}
	t.Log(pay2SpentStoreMarker + pay2SpentStoreFacts)
	run.qualify(t, child, true)
}

// Spends an App Store lot, has the store take it back, and lets the next card pack make the debt good. The promotion
// pays for none of it, and the store's lot cannot be refunded from the wallet.
func checkPay2SignedSpentStoreLotRecovery(ctx context.Context, world *computeLedgerStripeFixture, run *userPayRun, closing *caseClose) {
	t := world.t
	t.Helper()
	const teamName = "pay2-spent-store-lot"
	settings := DefaultWorldTeamSettings()
	settings.Name = teamName
	settings.OwnerDeviceCount, settings.ReposFirst = 2, true
	settings.OwnerDeviceSettings = world.configureStripeBuyer
	settings.Tags = nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatalf("enroll the private Team: %v", err)
	}
	note := closing.tierNote(ctx, t, team.WorldNetwork)
	owner, witness := team.Owner.Devices()[0], team.Owner.Devices()[1]
	ownerId, witnessId := owner.Sidecar().Identity(), witness.Sidecar().Identity()
	networkId := sidecar.Id(team.NetworkId)
	if ownerId == nil || witnessId == nil || ownerId.NetworkId != networkId || witnessId.NetworkId != networkId ||
		ownerId.SidecarId == witnessId.SidecarId || owner.MemberId != team.Owner.MemberId || witness.MemberId != team.Owner.MemberId {
		t.Fatal("the payer and reader must be distinct signed devices of the same Owner")
	}
	world.awaitApiProjection(ctx, owner)
	world.awaitApiProjection(ctx, witness)
	payer, reader := world.client(owner), world.client(witness)
	computeledger.RegisterComputeSpendableService(teamName, computeLedgerStripeBuyer{networkId: networkId})

	const originalAmount = userPayStoreTierCredits * computeLedgerCredit
	const spent = 3 * computeLedgerCredit
	const promoAmount = computeLedgerCredit
	const recoveredCredits = 10
	const recoveredAmount = recoveredCredits * computeLedgerCredit
	const captureRoute = "POST /v1/payment_intents/{id}/capture"
	const refundRoute = "POST /v1/refunds"
	apple := world.markets.AppStore
	marketSettings := computetest.DefaultFakeStoresSettings().AppStore
	product := sidecar.ComputeStoreProductId(sidecar.ComputeTierMini)
	defer handlers.Testing_InstallAppleComputeVerifier(apple.RootCertificate(), marketSettings.BundleId, marketSettings.AppAppleId,
		marketSettings.Environment, product)()
	notices := apple.Notifications()
	notices.SetEndpoint(world.apiOrigin()+"/apple/notification", world.apiClient())

	transaction, err := apple.Subscribe(&computetest.FakeApplePurchase{
		ProductId: product, SubscriptionGroupId: "urnetwork_pro", Payer: "pay2-spent-store-owner", AppAccountToken: team.NetworkId.String(),
		Price: 14_990,
	})
	if err != nil || transaction == nil || transaction.TransactionId == "" {
		t.Fatalf("buy Compute Mini in the local App Store: %v", err)
	}
	signed, err := apple.SignedTransaction(transaction.TransactionId)
	if err != nil || signed == "" {
		t.Fatalf("read the local store's signed purchase report: %v", err)
	}
	purchase := notices.Last("SUBSCRIBED/INITIAL_BUY")
	depositAt := world.clock.Now()
	deliverPay2SpentStoreNotice(ctx, t, notices, purchase)
	credited := readPay2SpentStoreWallet(ctx, world, reader, networkId, originalAmount, 0, sidecar.ComputeAccountStateActive, false)
	creditedLot := readPay2SpentStoreLot(ctx, t, reader, depositAt, sidecar.ComputeMarketAppStore)
	report := newUserPaySdkReporter(ctx, world, team.Owner.Root)
	report(&controller.VerifyAppleTransactionArgs{SignedTransaction: signed}, "app_store", sdk.SidecarComputeFinalizeFinish)
	deliverPay2SpentStoreNotice(ctx, t, notices, purchase)
	appleLot := readPay2SpentStoreLot(ctx, t, reader, depositAt, sidecar.ComputeMarketAppStore)
	if replay := readPay2SpentStoreWallet(ctx, world, reader, networkId, originalAmount, 0, sidecar.ComputeAccountStateActive, false); !reflect.DeepEqual(replay, credited) || !reflect.DeepEqual(appleLot, creditedLot) {
		t.Fatal("the SDK and signed initial purchase replay changed the credited wallet or lot")
	}
	if appleLot.Kind != sidecar.ComputeLotKindSubscription || appleLot.AmountNanoUsd != originalAmount ||
		appleLot.RemainingNanoUsd != originalAmount || appleLot.ReversedTime != nil || appleLot.ExpireTime != nil {
		t.Fatalf("the signed notification and SDK replay should credit one unmodified App Store lot: %+v", appleLot)
	}
	if world.stripe.RequestCount(captureRoute) != 0 || world.stripe.RequestCount(refundRoute) != 0 {
		t.Fatal("the App Store purchase reached the unrelated synthetic Stripe processor")
	}

	// Only the signed paid lot exists when this synthetic outcome is booked.
	debit := world.settleInference(ctx, owner, spent)
	world.book(ctx, networkId, 1)
	readPay2SpentStoreWallet(ctx, world, reader, networkId, originalAmount-spent, 0, sidecar.ComputeAccountStateActive, true)
	charge := readPay2SpentStoreCharge(ctx, t, reader)
	if charge.ChargeId != debit.OpKey || charge.SubjectRef == (sidecar.Id{}) || charge.Kind != sidecar.ComputeChargeKindInference ||
		charge.AmountNanoUsd != spent || charge.SidecarId != ownerId.SidecarId || charge.MemberId == nil || *charge.MemberId != owner.MemberId ||
		charge.Units.InputTokens != 100 || charge.Units.OutputTokens != 20 {
		t.Fatalf("the booked charge did not keep the original metered operation and admitted caller: %+v", charge)
	}
	spentLot := readPay2SpentStoreLot(ctx, t, reader, depositAt, sidecar.ComputeMarketAppStore)
	if spentLot.LotId != appleLot.LotId || spentLot.RemainingNanoUsd != originalAmount-spent || spentLot.ReversedTime != nil {
		t.Fatal("the synthetic debit did not draw from the original App Store credit")
	}
	checkPay2SpentStoreDraws(ctx, world, networkId, charge.ChargeId, spent, 0, appleLot.LotId)

	promoAt := world.clock.Now()
	promotion := world.promo(ctx, promoAmount)
	run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
	if promotion == nil || promotion.Code == "" {
		t.Fatal("the operator did not issue the private campaign")
	}
	redeemed, err := payer.Redeem(ctx, promotion.Code)
	if err != nil || redeemed == nil || redeemed.LotId == appleLot.LotId || redeemed.CreditNanoUsd != promoAmount ||
		!redeemed.ExpireTime.Equal(promoAt.Add(30*24*time.Hour)) {
		t.Fatalf("the Owner did not redeem one distinct 30-day campaign lot: %v", err)
	}
	promo := readPay2SpentStoreLot(ctx, t, reader, promoAt, sidecar.ComputeMarketPromotion)
	if promo.LotId != redeemed.LotId || promo.Kind != sidecar.ComputeLotKindPromotion || promo.AmountNanoUsd != promoAmount ||
		promo.RemainingNanoUsd != promoAmount || promo.ExpireTime == nil || !promo.ExpireTime.Equal(redeemed.ExpireTime) ||
		promo.ReversedTime != nil || promo.LapsedNanoUsd != nil {
		t.Fatal("the separate promotional lot did not match the signed redemption readback")
	}
	before := readPay2SpentStoreWallet(ctx, world, reader, networkId, originalAmount-spent+promoAmount, promoAmount,
		sidecar.ComputeAccountStateActive, true)
	selfServe, err := payer.Refund(ctx, appleLot.LotId)
	requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalNotRefundable)
	if after := readPay2SpentStoreWallet(ctx, world, reader, networkId, originalAmount-spent+promoAmount, promoAmount,
		sidecar.ComputeAccountStateActive, true); selfServe != nil || !reflect.DeepEqual(after, before) ||
		world.stripe.RequestCount(refundRoute) != 0 {
		t.Fatal("self-serve refusal of a store lot moved the wallet or reached the synthetic Stripe processor")
	}

	world.clock.Advance(time.Millisecond)
	reversedAt := world.clock.Now()
	if err := apple.Refund(transaction.TransactionId); err != nil {
		t.Fatalf("issue the signed local store refund: %v", err)
	}
	refund := notices.Last("REFUND")
	deliverPay2SpentStoreNotice(ctx, t, notices, refund)
	wantReversed := *spentLot
	wantReversed.RemainingNanoUsd = 0
	wantReversed.ReversedTime = &reversedAt
	readRetained := func() {
		t.Helper()
		if got := readPay2SpentStoreLot(ctx, t, reader, depositAt, sidecar.ComputeMarketAppStore); !reflect.DeepEqual(got, &wantReversed) {
			t.Fatal("the signed refund changed the original lot beyond its reversal and removed remainder")
		}
		if got := readPay2SpentStoreLot(ctx, t, reader, promoAt, sidecar.ComputeMarketPromotion); !reflect.DeepEqual(got, promo) {
			t.Fatal("the store refund or later funding spent or lapsed the separate promotion")
		}
		if got := readPay2SpentStoreCharge(ctx, t, reader); !reflect.DeepEqual(got, charge) {
			t.Fatal("the original inference charge changed after store reversal or new funding")
		}
	}
	negative := readPay2SpentStoreWallet(ctx, world, reader, networkId, promoAmount-spent, promoAmount,
		sidecar.ComputeAccountStateSuspended, true)
	if negative.Version <= before.Version {
		t.Fatal("the store refund did not advance the debt and suspension version")
	}
	if suspended, err := computeledger.ComputeChargebackSuspended(world.env, ctx, networkId); err != nil || suspended {
		t.Fatalf("the ordinary store refund became a chargeback hold: %v", err)
	}
	readRetained()
	checkPay2SpentStoreDraws(ctx, world, networkId, charge.ChargeId, spent, spent, appleLot.LotId)
	for _, notice := range []*computetest.FakeStoreNotification{refund, purchase} {
		deliverPay2SpentStoreNotice(ctx, t, notices, notice)
	}
	if replay := readPay2SpentStoreWallet(ctx, world, reader, networkId, promoAmount-spent, promoAmount,
		sidecar.ComputeAccountStateSuspended, true); !reflect.DeepEqual(replay, negative) {
		t.Fatal("the signed refund or old purchase replay changed the negative wallet")
	}
	readRetained()
	checkPay2SpentStoreDraws(ctx, world, networkId, charge.ChargeId, spent, spent, appleLot.LotId)

	// The new Stripe credit immediately backfills the debt, so the usual
	// purchase helper's assumption that the whole pack remains would be wrong.
	world.clock.Advance(time.Millisecond)
	recoveryAt := world.clock.Now()
	intent, err := world.pay(ctx, payer, &sidecar.ComputeCheckoutArgs{Credits: recoveredCredits}, "pay2-spent-store-stripe-card")
	if err != nil || intent == "" || world.stripe.RequestCount(captureRoute) != 1 || world.stripe.RequestCount(refundRoute) != 0 {
		t.Fatalf("fund the debt with one signed synthetic Stripe capture and no Stripe refund: %v", err)
	}
	world.checkCharge(intent, recoveredAmount, 0)
	recoveryLot := readPay2SpentStoreLot(ctx, t, reader, recoveryAt, sidecar.ComputeMarketStripe)
	if recoveryLot.LotId == appleLot.LotId || recoveryLot.LotId == promo.LotId || recoveryLot.Kind != sidecar.ComputeLotKindPurchase ||
		recoveryLot.AmountNanoUsd != recoveredAmount || recoveryLot.RemainingNanoUsd != recoveredAmount-spent || recoveryLot.ReversedTime != nil {
		t.Fatalf("the distinct Stripe lot did not backfill exactly the original debit: %+v", recoveryLot)
	}
	recovered := readPay2SpentStoreWallet(ctx, world, reader, networkId, recoveredAmount+promoAmount-spent, promoAmount,
		sidecar.ComputeAccountStateActive, true)
	if recovered.Version <= negative.Version {
		t.Fatal("the signed paid credit did not restore the active wallet")
	}
	readRetained()
	checkPay2SpentStoreDraws(ctx, world, networkId, charge.ChargeId, spent, 0, appleLot.LotId, recoveryLot.LotId)

	deliverPay2SpentStoreNotice(ctx, t, notices, refund)
	if err := world.deliverStripeObject(ctx, "payment_intent.succeeded", intent); err != nil {
		t.Fatalf("replay the exact signed Stripe success: %v", err)
	}
	if replay := readPay2SpentStoreWallet(ctx, world, reader, networkId, recoveredAmount+promoAmount-spent, promoAmount,
		sidecar.ComputeAccountStateActive, true); !reflect.DeepEqual(replay, recovered) {
		t.Fatal("signed events replay changed the covered wallet")
	}
	paidAgain := readPay2SpentStoreLot(ctx, t, reader, recoveryAt, sidecar.ComputeMarketStripe)
	if !reflect.DeepEqual(paidAgain, recoveryLot) || world.stripe.RequestCount(captureRoute) != 1 || world.stripe.RequestCount(refundRoute) != 0 {
		t.Fatal("signed replay created another capture, refund or paid lot change")
	}
	readRetained()
	checkPay2SpentStoreDraws(ctx, world, networkId, charge.ChargeId, spent, 0, appleLot.LotId, recoveryLot.LotId)
	world.book(ctx, networkId, 0)
	// the App Store took its lot back, so the promotion and the card's credit are what came in
	closing.expectWallets(ctx, t, &payWallet{
		network: team.WorldNetwork, credited: promoAmount + recoveredAmount, files: []*caseRepoFile{note},
		kindSpent:  map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: spent},
		statements: []string{"repo_create(directory)", "sidecar_admit", "repo_create", "repo_grant"},
		says:       []string{"state      " + string(sidecar.ComputeAccountStateActive)},
	})
}

func deliverPay2SpentStoreNotice(ctx context.Context, t testing.TB, notifications *computetest.FakeStoreNotifications, notice *computetest.FakeStoreNotification) {
	t.Helper()
	if notice == nil || notice.Id == "" {
		t.Fatal("the local App Store did not emit the expected signed notice")
	}
	if status, err := notifications.Deliver(ctx, notice.Id); err != nil || status != http.StatusOK {
		t.Fatalf("deliver the signed App Store %s notice: HTTP %d, %v", notice.Type, status, err)
	}
}

func readPay2SpentStoreLot(ctx context.Context, t testing.TB, client *sidecar.ComputeClient, stamp time.Time, market sidecar.ComputeMarket) *sidecar.ComputeLotRow {
	t.Helper()
	month := stamp.UTC().Format("2006-01")
	statement, err := client.Statement(ctx, month)
	if err != nil || statement == nil || statement.Month != month {
		t.Fatalf("the independent Owner did not read the expected statement: %v", err)
	}
	var matching *sidecar.ComputeLotRow
	for _, lot := range statement.Lots {
		if lot == nil || lot.Market != market {
			continue
		}
		if matching != nil || lot.LotId == (sidecar.Id{}) || !lot.CreateTime.Equal(stamp) {
			t.Fatalf("the independent Owner read a duplicate or wrong %s lot", market)
		}
		matching = lot
	}
	if matching == nil {
		t.Fatalf("the independent Owner read no %s lot", market)
	}
	return matching
}

func readPay2SpentStoreWallet(ctx context.Context, world *computeLedgerStripeFixture, client *sidecar.ComputeClient, networkId sidecar.Id,
	balance, promo int64, state sidecar.ComputeAccountState, warm bool) *sidecar.ComputeBalance {
	t := world.t
	t.Helper()
	wallet, err := client.Balance(ctx)
	if err != nil || wallet == nil || wallet.BalanceNanoUsd != balance || wallet.AvailableNanoUsd != balance || wallet.HeldNanoUsd != 0 ||
		wallet.PromoNanoUsd != promo || wallet.State != state {
		t.Fatalf("independent wallet = %+v, %v, want %d balance, %d promo, no holds and %s", wallet, err, balance, promo, state)
	}
	if warm {
		projection, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId)
		if err != nil || projection == nil || !projection.Present || projection.Marked || projection.Version != strconv.FormatUint(wallet.Version, 10) ||
			projection.State.String() != string(state) || projection.SettledNanoUsd != balance || projection.PromoNanoUsd != promo ||
			projection.HoldsNanoUsd != 0 || projection.UnsettledNanoUsd != 0 || projection.FloorNanoUsd != 0 || projection.AccruedNanoUsd != 0 {
			t.Fatalf("the warm admission projection does not agree with the independent wallet: %+v, %v", projection, err)
		}
	}
	return wallet
}

func readPay2SpentStoreCharge(ctx context.Context, t testing.TB, client *sidecar.ComputeClient) *sidecar.ComputeChargeRow {
	t.Helper()
	page, err := client.Charges(ctx, "")
	if err != nil || page == nil || page.NextCursor != "" || len(page.Charges) != 1 || page.Charges[0] == nil || page.Charges[0].Charge == nil {
		t.Fatalf("the independent Owner must read exactly one retained original charge: %v", err)
	}
	return page.Charges[0].Charge
}

func checkPay2SpentStoreDraws(ctx context.Context, world *computeLedgerStripeFixture, networkId, chargeId sidecar.Id,
	amount, uncovered int64, lotIds ...sidecar.Id) {
	t := world.t
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		draws, err := computemodel.ComputeChargeDrawsInTx(world.env, ctx, tx, []sidecar.Id{chargeId})
		if err != nil {
			return err
		}
		rows := draws[chargeId]
		if len(rows) != len(lotIds) {
			return fmt.Errorf("the original charge has %d draws, want %d", len(rows), len(lotIds))
		}
		for index, lotId := range lotIds {
			row := rows[index]
			if row == nil || row.ChargeId != chargeId || row.LotId != lotId || row.AmountNanoUsd != amount || row.DrawIndex != int16(index) {
				return fmt.Errorf("draw %d does not preserve the original operation, lot and exact amount", index)
			}
		}
		owed, err := computemodel.ComputeUncoveredChargesInTx(world.env, ctx, tx, networkId,
			world.clock.Now().Add(-world.settings.ChargeRetention), 2)
		if err != nil {
			return err
		}
		if uncovered == 0 && len(owed) == 0 {
			return nil
		}
		if uncovered != 0 && len(owed) == 1 && owed[0] != nil && owed[0].ChargeId == chargeId &&
			owed[0].Kind == computemodel.ComputeChargeKindInference && owed[0].UncoveredNanoUsd == uncovered && owed[0].LastDrawIndex == int16(len(lotIds)-1) {
			return nil
		}
		return fmt.Errorf("uncovered amount = %+v, want %d of the original operation", owed, uncovered)
	}, operator.DbIsolationRepeatableRead, operator.DbReadOnly)
	if err != nil {
		t.Fatal(err)
	}
}
