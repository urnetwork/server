package controller

// Database tests of a plan paid with Gamma beside another Pro subscription. A
// plan the customer buys or claims is always taken (the owner, 2026-12-22): its
// term starts after the days already paid for, and the other plan's renewal is
// turned off. What Gamma charges by itself, a renewal or a seat upgrade, never
// pays for days another subscription pays for (the owner, 2026-11-11). The biller
// once skipped a Gamma renewal only when another market's window ran past the
// Gamma term's whole grace, so an App Store or Play month (its window ends a day
// after the store's expiry) or a Stripe subscription retrying its renewal was
// charged beside it, and a renewal intent made before the other subscription
// started was charged later. A renewal held back by another subscription starts
// where that one ended. Against the test database, the simulated chain and a fake
// Stripe.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// gammaOtherProTestWindow records a supporter window of another market, as
// that market's credit does: Stripe's invoice, the App Store's transaction or
// Play's purchase token.
func gammaOtherProTestWindow(t testing.TB, ctx context.Context, networkId server.Id, market string, start time.Time, end time.Time) {
	renewal := &model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          start,
		EndTime:            end,
		NetRevenue:         model.UsdToNanoCents(5),
		SubscriptionMarket: market,
	}
	switch market {
	case model.SubscriptionMarketGoogle:
		renewal.PurchaseToken = "play-" + server.NewId().String()
	default:
		renewal.TransactionId = market + "-" + server.NewId().String()
	}
	connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, renewal), nil)
}

func gammaOtherProTestSetAutoRenew(t testing.TB, clientSession *session.ClientSession, autoRenew bool) *GammaSettingsResult {
	settings, err := SetGammaSettings(&GammaSettingsArgs{AutoRenew: &autoRenew}, clientSession)
	connect.AssertEqual(t, err, nil)
	return settings
}

// The recurring markets another Pro subscription is billed in.
var gammaOtherProTestStores = []string{model.SubscriptionMarketApple, model.SubscriptionMarketGoogle, model.SubscriptionMarketStripe}

// Gamma renewal can be turned on beside a plan that renews in another store. It
// charges nothing while that one pays for the days
// (TestGammaRenewalSkipsATermAnotherProSubscriptionBills). Before, turning it on
// was refused.
func TestGammaRenewalCanBeTurnedOnBesideAnotherPlan(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		for _, market := range gammaOtherProTestStores {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "gammaonbeside"+market)
			gammaOtherProTestWindow(t, ctx, networkId, market, now.Add(-time.Hour), now.Add(30*24*time.Hour))
			connect.AssertEqual(t, gammaOtherProTestSetAutoRenew(t, clientSession, false).AutoRenew, false)
			on := gammaOtherProTestSetAutoRenew(t, clientSession, true)
			if on.Error != nil || !on.AutoRenew || !model.GetGammaAccount(ctx, networkId).AutoRenew {
				t.Fatalf("%s: Gamma renewal was not turned on beside a renewing subscription: %+v", market, on)
			}
		}
	})
}

// Gamma first, renewing: the customer then subscribes in the App Store, on
// Play, or a Stripe subscription is still retrying its renewal. Each window
// covers the end of the Gamma term without running past its grace. The biller
// renews nothing while it covers; once it ends, inside the Gamma term's grace,
// the renewal is charged and its term starts where the other one ended.
func TestGammaRenewalSkipsATermAnotherProSubscriptionBills(t *testing.T) {
	installSyntheticPro(t)
	for _, market := range gammaOtherProTestStores {
		t.Logf("market %s", market)
		server.DefaultTestEnv().Run(t, func(t testing.TB) {
			f := newGammaDbFixture(t)
			ctx := f.ctx
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "gammaotherbills")
			f.run()
			hotkey := gammaDeletedTestBuy(t, f, clientSession, &CreateGammaPaymentIntentArgs{Plan: model.SolanaPlanMonthly})
			connect.AssertEqual(t, gammaAccountRenews(model.GetGammaAccount(ctx, networkId)), true)
			paidBalance := f.sim.deposit(hotkey).balance

			gammaRenewal := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketGamma)
			termEnd := gammaRenewal.endTime.Add(-manualPaymentGracePeriod)
			otherEnd := termEnd.Add(20 * 24 * time.Hour)
			gammaOtherProTestWindow(t, ctx, networkId, market, termEnd.Add(-10*24*time.Hour), otherEnd)

			// the end of the Gamma term, while the other one covers it
			f.now = termEnd.Add(-30 * time.Minute)
			f.autoNow()
			f.run()
			connect.AssertEqual(t, gammaDbCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'renew'`, networkId), 0)
			connect.AssertEqual(t, len(f.sim.submitted), 0)
			f.now = termEnd.Add(10 * 24 * time.Hour)
			f.autoNow()
			f.run()
			connect.AssertEqual(t, gammaDbCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'renew'`, networkId), 0)
			connect.AssertEqual(t, len(f.sim.submitted), 0)
			connect.AssertEqual(t, f.sim.deposit(hotkey).balance, paidBalance)

			// it ended, inside the grace: the renewal starts where it ended
			f.now = otherEnd.Add(time.Hour)
			f.autoNow()
			f.run()
			connect.AssertEqual(t, len(f.sim.submitted), 1)
			f.sim.mine()
			f.run()
			connect.AssertEqual(t, gammaDbCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'renew' AND credited_at IS NOT NULL`, networkId), 1)
			renewed := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketGamma)
			connect.AssertEqual(t, renewed.count, 2)
			connect.AssertEqual(t, renewed.startTime, otherEnd)
			connect.AssertEqual(t, renewed.endTime, otherEnd.Add(30*24*time.Hour+manualPaymentGracePeriod))
			connect.AssertEqual(t, f.sim.deposit(hotkey).balance, paidBalance-gammaDeletedTestMonthlyPriceGam)
		})
	}
}

// A renewal made before another subscription started is not charged while
// that one covers the term it would buy, though the deposit can pay it.
func TestGammaOpenRenewalIsNotChargedOnceAnotherProSubscriptionStarts(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newGammaDbFixture(t)
		ctx := f.ctx
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "gammaopenrenewal")
		f.run()
		hotkey := gammaDeletedTestBuy(t, f, clientSession, &CreateGammaPaymentIntentArgs{Plan: model.SolanaPlanMonthly})
		coldkey := gammaTestAccount(t, gammaTestColdkey)
		gammaRenewal := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketGamma)
		termEnd := gammaRenewal.endTime.Add(-manualPaymentGracePeriod)

		// the renewal is made while the deposit is empty
		f.sim.setDeposit(hotkey, &gammaSimDeposit{coldkey: coldkey, balance: 0})
		f.now = termEnd.Add(-30 * time.Minute)
		f.autoNow()
		f.run()
		connect.AssertEqual(t, gammaDbCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'renew'`, networkId), 1)
		connect.AssertEqual(t, len(f.sim.submitted), 0)

		// an App Store subscription starts, then the customer mints
		gammaOtherProTestWindow(t, ctx, networkId, model.SubscriptionMarketApple, termEnd.Add(time.Hour), termEnd.Add(31*24*time.Hour))
		f.sim.setDeposit(hotkey, &gammaSimDeposit{coldkey: coldkey, balance: gammaDeletedTestDepositBalance})
		f.now = termEnd.Add(2 * time.Hour)
		f.run()
		f.run()
		connect.AssertEqual(t, len(f.sim.submitted), 0)
		connect.AssertEqual(t, gammaDbCount(t, ctx, `SELECT COUNT(*) FROM gamma_charge INNER JOIN gamma_payment_intent USING (intent_id) WHERE gamma_payment_intent.network_id = $1 AND gamma_payment_intent.purpose = 'renew'`, networkId), 0)
		f.sim.mine()
		f.run()
		connect.AssertEqual(t, f.sim.deposit(hotkey).balance, gammaDeletedTestDepositBalance)
	})
}

// A plan is sold for Gamma beside every other plan, charged and credited. Its term
// starts where the paid days of the other one end, and the other renewal is turned
// off, Gamma's own never. Before, the purchase was refused beside a plan that
// renews, and beside a prepaid TAO year it was never charged.
func TestGammaPlanIsSoldBesideAnotherPlan(t *testing.T) {
	installSyntheticPro(t)
	play := newPlayCancelFake(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newGammaDbFixture(t)
		ctx := f.ctx
		stripe := installOtherPlanStripe(t)
		states := otherPlanAppleStates(t)
		f.run()
		yes := true
		start, paidEnd := f.now.Add(-10*runningPlanTestDay), f.now.Add(20*runningPlanTestDay)
		paid := model.UsdToNanoCents(5)

		for _, entry := range []struct {
			name      string
			market    string
			revenue   model.NanoCents
			wantStart time.Time
			// makes the store's plan behind the window's handle
			plan func(handle string)
		}{
			{"a card plan", model.SubscriptionMarketStripe, paid, paidEnd, func(handle string) {
				stripe.set(handle, otherPlanTestSub("active", paidEnd, nil))
			}},
			{"a card trial", model.SubscriptionMarketStripe, 0, f.now, func(handle string) {
				stripe.set(handle, otherPlanTestSub("trialing", paidEnd, nil))
			}},
			{"a Google Play plan", model.SubscriptionMarketGoogle, paid, paidEnd, func(handle string) {
				play.subs[handle] = playCancelTestSubscription("SUBSCRIPTION_STATE_ACTIVE", &yes)
			}},
			{"an App Store plan", model.SubscriptionMarketApple, paid, paidEnd, func(handle string) {
				states[handle] = &subscriptionStoreState{Active: true, AutoRenew: &yes, EndTime: &paidEnd}
			}},
			{"a prepaid TAO year", model.SubscriptionMarketBittensor, paid, paidEnd, nil},
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "gammasold-"+server.NewId().String())
			handle := runningPlanWindow(t, ctx, networkId, entry.market, start, paidEnd, manualPaymentGracePeriod, entry.revenue)
			if entry.plan != nil {
				entry.plan(handle)
			}
			before := len(stripe.changes()) + len(play.cancelled)

			gammaDeletedTestBuy(t, f, clientSession, &CreateGammaPaymentIntentArgs{Plan: model.SolanaPlanMonthly})
			term := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketGamma)
			if term.count != 1 || !term.startTime.Equal(entry.wantStart) || term.endTime.Sub(term.startTime) != 30*runningPlanTestDay+manualPaymentGracePeriod {
				t.Fatalf("beside %s the Gamma month is %+v, want one from %s", entry.name, term, entry.wantStart)
			}
			connect.AssertEqual(t, otherPlanTestFullBalance(clientSession).GammaOtherPlan, (*CryptoOtherPlan)(nil))

			result := besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketGamma)
			connect.AssertEqual(t, gammaAccountRenews(model.GetGammaAccount(ctx, networkId)), true)
			balance := otherPlanTestFullBalance(clientSession)
			said := balance.GammaOtherPlan
			// the apps say "your crypto payment arrived" for this one
			connect.AssertEqual(t, balance.CryptoOtherPlan, (*CryptoOtherPlan)(nil))
			if balance.PaidTimeEnd == nil || !balance.PaidTimeEnd.Equal(term.endTime.Add(-manualPaymentGracePeriod)) {
				t.Fatalf("beside %s the next plan would start at %v, want the end of the Gamma month", entry.name, balance.PaidTimeEnd)
			}
			switch entry.market {
			case model.SubscriptionMarketBittensor:
				connect.AssertEqual(t, len(result.Plans), 0)
				connect.AssertEqual(t, said, (*CryptoOtherPlan)(nil))
				continue
			case model.SubscriptionMarketApple:
				connect.AssertEqual(t, len(stripe.changes())+len(play.cancelled), before)
				connect.AssertEqual(t, len(besidePlanTestPending(ctx, networkId)), 1)
			default:
				connect.AssertEqual(t, len(stripe.changes())+len(play.cancelled), before+1)
				connect.AssertEqual(t, len(besidePlanTestPending(ctx, networkId)), 0)
			}
			if said == nil || said.Store != entry.market || said.RenewalOff != (entry.market != model.SubscriptionMarketApple) {
				t.Fatalf("beside %s the balance says %+v", entry.name, said)
			}
		}
	})
}

// A Stripe subscription whose last window ended while Stripe still retries its
// renewal: a Gamma plan is sold, starts at its payment, since nothing is paid for
// any more, and the subscription is canceled, so that Stripe collects nothing for
// the same days. Before, the purchase was refused until Stripe gave up.
func TestGammaPlanEndsACardPlanStripeIsRetrying(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newGammaDbFixture(t)
		ctx := f.ctx
		stripe := installOtherPlanStripe(t)
		otherPlanAppleStates(t)
		f.run()
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "gammastriperetry")
		paidEnd := f.now.Add(-31 * runningPlanTestDay)
		handle := runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketStripe, f.now.Add(-61*runningPlanTestDay), paidEnd, manualPaymentGracePeriod, model.UsdToNanoCents(5))
		sub := stripe.set(handle, otherPlanTestSub(stripeSubscriptionStatusPastDue, paidEnd, nil))

		gammaDeletedTestBuy(t, f, clientSession, &CreateGammaPaymentIntentArgs{Plan: model.SolanaPlanMonthly})
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketGamma).startTime, f.now)
		besidePlanTestRun(t, ctx, networkId, model.SubscriptionMarketGamma)
		connect.AssertEqual(t, stripe.changes(), []string{sub + " now"})
	})
}

// A free account at its client limit is not upgraded with Gamma while another
// Pro subscription pays for now, though its entitlement does not show yet.
func TestGammaSeatUpgradeSkippedWhileAnotherProSubscriptionBills(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newGammaDbFixture(t)
		ctx := f.ctx
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "gammaseatbeside")
		f.run()
		gammaDeletedTestBuy(t, f, clientSession, &CreateGammaPaymentIntentArgs{ItemId: StripeItemData1Tib, Delivery: model.CryptoDeliveryCode})
		gammaOtherProTestWindow(t, ctx, networkId, model.SubscriptionMarketApple, f.now.Add(-time.Hour), f.now.Add(30*24*time.Hour))
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, networkId), false)

		connect.AssertEqual(t, model.NoteGammaSeatDemand(ctx, networkId, f.now), true)
		f.autoNow()
		f.run()
		connect.AssertEqual(t, gammaDbCount(t, ctx, `SELECT COUNT(*) FROM gamma_payment_intent WHERE network_id = $1 AND purpose = 'seat'`, networkId), 0)
		connect.AssertEqual(t, model.GetGammaAccount(ctx, networkId).SeatDemandAt == nil, true)
	})
}

// A Gamma plan the customer started before another subscription began is charged
// once the deposit pays it, and starts after that one's paid days. Before, it
// waited, and expired unpaid.
func TestGammaOpenPurchaseIsChargedBesideASubscriptionThatStartedSince(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newGammaDbFixture(t)
		ctx := f.ctx
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "gammaopenpurchase")
		f.run()
		intent := gammaDbIntent(t, clientSession, &CreateGammaPaymentIntentArgs{Plan: model.SolanaPlanYearly})
		connect.AssertEqual(t, intent.Error == nil, true)

		paidEnd := f.now.Add(30 * runningPlanTestDay)
		runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketStripe, f.now.Add(-time.Hour), paidEnd, manualPaymentGracePeriod, model.UsdToNanoCents(5))
		hotkey := gammaTestAccount(t, intent.DepositHotkey)
		f.sim.setDeposit(hotkey, &gammaSimDeposit{coldkey: gammaTestAccount(t, gammaTestColdkey), balance: gammaDeletedTestDepositBalance})
		f.run()
		connect.AssertEqual(t, len(f.sim.submitted), 1)
		f.sim.mine()
		f.run()
		connect.AssertEqual(t, gammaDbStatus(t, clientSession, intent).Status, gammaStatusPaid)
		connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketGamma).startTime, paidEnd)
	})
}
