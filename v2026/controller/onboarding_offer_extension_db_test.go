// SPDX-License-Identifier: MPL-2.0

package controller

// The welcome offer on the browser extension's Pro step (owner, 2026-12-22): the
// same offer the onboarding shows, issued by the same call with surface
// "extension", in every arm of the in-app offer experiment. The call records that
// the step was reached, and the experiment's readout leaves the network out.

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
)

// The events the network's extension step recorded.
func extensionOfferEvents(ctx context.Context, networkId server.Id) []*model.OnboardingEvent {
	events := []*model.OnboardingEvent{}
	for _, event := range model.ListOnboardingEvents(ctx, networkId, 0) {
		if event.Name == model.EventOfferExtensionExposed {
			events = append(events, event)
		}
	}
	return events
}

// Moves the network's offer back in time, so that it has expired.
func expireWelcomeOffer(ctx context.Context, networkId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_onboarding_offer
				SET issued_at = $2, expires_at = $3
				WHERE network_id = $1
			`,
			networkId,
			server.NowUtc().Add(-6*24*time.Hour),
			server.NowUtc().Add(-24*time.Hour),
		))
	})
}

// The extension gets the offer in both arms, also where the apps are refused,
// once per network and never again after it expired. Each network's first call
// records the step with the network's arm and whether an offer was shown; the
// country rule holds as in the apps.
func TestExtensionWelcomeOfferIsIssuedInEveryArm(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		setAppleOfferReaderTestConfig(t)
		experiment := resultsFunnelTestExperiment()
		model.Onboarding().Experiments = []*model.OnboardingExperiment{experiment}

		newNetwork := func(variant string, country string) (server.Id, server.Id) {
			networkId := resultsFunnelTestNetworkIn(experiment, variant)
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("extensionoffer%s", networkId), userId)
			createWelcomeOfferSignupRow(ctx, networkId, country)
			return networkId, userId
		}
		issue := func(networkId server.Id, userId server.Id, surface string) *OnboardingOfferIssueResult {
			return issueWelcomeOfferFrom(t, ctx, networkId, userId, "", surface)
		}
		assertRecorded := func(name string, networkId server.Id, variant string, shows bool) {
			events := extensionOfferEvents(ctx, networkId)
			if len(events) != 1 {
				t.Errorf("%s: %d events, want 1", name, len(events))
				return
			}
			if event := events[0]; event.Experiment != experiment.Id || event.Variant != variant || event.Props["shows"] != shows {
				t.Errorf("%s: event %s/%s %v, want %s/%s shows %t", name, event.Experiment, event.Variant, event.Props, experiment.Id, variant, shows)
			}
		}

		for _, variant := range []string{"control", model.ExperimentVariantHoldout} {
			networkId, userId := newNetwork(variant, welcomeOfferAllowedTestCountry)
			if variant == model.ExperimentVariantHoldout {
				inApp := issue(networkId, userId, model.OnboardingOfferSurfaceIntroStep)
				if inApp.Error == nil || inApp.Offer != nil {
					t.Errorf("the app's holdout was answered %s, want a refusal", welcomeOfferAnswerJson(t, inApp))
				}
			}
			if n := len(extensionOfferEvents(ctx, networkId)); n != 0 {
				t.Errorf("%s: %d events before the extension asked", variant, n)
			}

			first := issue(networkId, userId, model.OnboardingOfferSurfaceExtension)
			if first.Error != nil || first.Offer == nil || !first.Created || first.Offer.State != model.OnboardingOfferStateActive || first.Offer.PercentOff != 25 {
				t.Errorf("%s: answered %s, want a new welcome offer", variant, welcomeOfferAnswerJson(t, first))
				continue
			}
			if offer := model.GetOnboardingOffer(ctx, networkId); offer == nil || offer.Surface != model.OnboardingOfferSurfaceExtension || offer.IssuedBy != model.OnboardingOfferIssuedByInApp {
				t.Errorf("%s: stored offer %+v, want one from the extension", variant, offer)
			}
			assertRecorded(variant, networkId, variant, true)

			again := issue(networkId, userId, model.OnboardingOfferSurfaceExtension)
			if again.Offer == nil || again.Created || !again.Offer.ExpiresAt.Equal(first.Offer.ExpiresAt) {
				t.Errorf("%s, asked again: answered %s, want the same offer", variant, welcomeOfferAnswerJson(t, again))
			}

			expireWelcomeOffer(ctx, networkId)
			expired := issue(networkId, userId, model.OnboardingOfferSurfaceExtension)
			if expired.Offer == nil || expired.Created || expired.Offer.State != model.OnboardingOfferStateExpired {
				t.Errorf("%s, after it expired: answered %s, want the expired offer", variant, welcomeOfferAnswerJson(t, expired))
			}
			// the network's first answer stays
			assertRecorded(variant+" after it expired", networkId, variant, true)

			// an offer from elsewhere had expired before the extension's step
			oldId, oldUserId := newNetwork(variant, welcomeOfferAllowedTestCountry)
			if _, created, err := IssueOnboardingOfferByEmail(appleOfferReaderSession(t, ctx, oldId, oldUserId, "", ""), oldId, model.PriceTierStandard); err != nil || !created {
				t.Fatalf("%s: could not issue the offer by email: created %t, err %v", variant, created, err)
			}
			expireWelcomeOffer(ctx, oldId)
			old := issue(oldId, oldUserId, model.OnboardingOfferSurfaceExtension)
			if old.Offer == nil || old.Created || old.Offer.State != model.OnboardingOfferStateExpired {
				t.Errorf("%s, an old offer: answered %s, want the expired offer", variant, welcomeOfferAnswerJson(t, old))
			}
			assertRecorded(variant+", an old offer", oldId, variant, false)

			// no offer where its country rule refuses one or knows no country
			for _, country := range []string{"IR", ""} {
				name := fmt.Sprintf("%s, country %q", variant, country)
				refusedId, refusedUserId := newNetwork(variant, country)
				refused := issue(refusedId, refusedUserId, model.OnboardingOfferSurfaceExtension)
				if refused.Error == nil || refused.Offer != nil || model.GetOnboardingOffer(ctx, refusedId) != nil {
					t.Errorf("%s: answered %s, want a refusal", name, welcomeOfferAnswerJson(t, refused))
				}
				assertRecorded(name, refusedId, variant, false)
			}
		}
	})
}

// The extension's calls have a budget of their own: an address that spent it can
// still start a card checkout, which shares the apps' offer budget.
func TestExtensionWelcomeOfferCallsLeaveTheCheckoutBudget(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		setAppleOfferReaderTestConfig(t)
		networkId, userId := newWelcomeOfferSignupNetwork(ctx, welcomeOfferAllowedTestCountry)
		clientSession := appleOfferReaderSession(t, ctx, networkId, userId, "", "")
		issue := func(surface string) error {
			_, err := OnboardingOfferIssue(&OnboardingOfferIssueArgs{Surface: surface}, clientSession)
			return err
		}
		for i := 0; i < model.ExtensionOfferAddressLimit; i += 1 {
			if err := issue(model.OnboardingOfferSurfaceExtension); err != nil {
				t.Fatalf("call %d: %v", i+1, err)
			}
		}
		if err := issue(model.OnboardingOfferSurfaceExtension); err == nil || !strings.HasPrefix(err.Error(), "429 ") {
			t.Errorf("the call past the extension's budget answered %v, want a 429", err)
		}
		if err := model.CheckOnboardingRateLimit(clientSession, model.OnboardingOfferRateLimit); err != nil {
			t.Errorf("a checkout from the same address: %v", err)
		}
		if err := issue(model.OnboardingOfferSurfaceIntroStep); err != nil {
			t.Errorf("an app's offer from the same address: %v", err)
		}
	})
}

// The first year costs the same however the extension's user pays: the card
// form's prices, Checkout's discount and a coin's quote agree at both price
// tiers while the offer can be redeemed, and all ask the full year's price once
// it expired or was used. The network is in the in-app experiment's holdout.
func TestExtensionWelcomeOfferCostsTheSameEveryWayToPay(t *testing.T) {
	installSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		setAppleOfferReaderTestConfig(t)
		experiment := resultsFunnelTestExperiment()
		model.Onboarding().Experiments = []*model.OnboardingExperiment{experiment}
		priceTierTestTiers(t)
		cryptoTestResetLimiters()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		addresses := installPriceTierDbAddresses(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		couponId := model.Onboarding().Offer.StripeCouponId
		stripeEnv.setCouponPercentOff(couponId, 25)
		stripeCouponCache.Delete(couponId)
		t.Cleanup(func() { stripeCouponCache.Delete(couponId) })

		// the first year's price each way to pay
		assertFirstYear := func(name string, clientSession *session.ClientSession, yearlyUsd float64, firstYearUsd float64) {
			discounted := firstYearUsd != yearlyUsd

			prices, err := StripePrices("", clientSession)
			if err != nil || prices.Error != nil {
				t.Fatalf("%s: prices %+v, err %v", name, prices, err)
			}
			cardUsd := prices.YearlyUsd
			if prices.OfferEligible {
				if prices.OnboardingCouponId != couponId {
					t.Errorf("%s: the prices name coupon %q, want %q", name, prices.OnboardingCouponId, couponId)
				}
				cardUsd = prices.YearlyUsd * (1 - stripeEnv.couponPercentOff(prices.OnboardingCouponId)/100)
			}
			if prices.OfferEligible != discounted || prices.YearlyUsd != yearlyUsd || 0.005 < math.Abs(cardUsd-firstYearUsd) {
				t.Errorf("%s: the card's first year is %g of %g (offer %t), want %g of %g", name, cardUsd, prices.YearlyUsd, prices.OfferEligible, firstYearUsd, yearlyUsd)
			}

			checkout, err := StripeCreateCheckoutSession(&StripeCreateCheckoutSessionArgs{ItemId: StripeItemProYearly, UiMode: "embedded", RedirectOnCompletion: "never"}, clientSession)
			if err != nil || checkout.Error != nil {
				t.Fatalf("%s: checkout %+v, err %v (unexpected stripe calls %v)", name, checkout, err, stripeEnv.unexpected)
			}
			form := stripeEnv.lastCheckoutForm()
			connect.AssertEqual(t, form.Get("line_items[0][price]"), prices.YearlyPriceId)
			checkoutUsd := yearlyUsd
			if coupon := form.Get("discounts[0][coupon]"); coupon != "" {
				checkoutUsd = yearlyUsd * (1 - stripeEnv.couponPercentOff(coupon)/100)
			}
			if 0.005 < math.Abs(checkoutUsd-firstYearUsd) {
				t.Errorf("%s: Checkout's first year is %g, want %g", name, checkoutUsd, firstYearUsd)
			}

			quote, err := CryptoPaymentQuote(&CryptoPaymentQuoteArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearlyOnboarding}, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			if !discounted {
				if quote.Error == nil || quote.Error.Code != PurchaseErrorCodeOfferUnavailable {
					t.Errorf("%s: a coin's first year at the offer: %+v, want no offer", name, quote)
				}
				quote, err = CryptoPaymentQuote(&CryptoPaymentQuoteArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}, clientSession)
				if err != nil {
					t.Fatal(err)
				}
			}
			if quote.Error != nil || 0.005 < math.Abs(quote.PriceUsd-firstYearUsd) {
				t.Errorf("%s: a coin's first year is %g (%+v), want %g", name, quote.PriceUsd, quote.Error, firstYearUsd)
			}
		}

		for _, tier := range []struct {
			country      string
			yearlyUsd    float64
			firstYearUsd float64
		}{
			{country: "US", yearlyUsd: 40, firstYearUsd: 30},
			{country: "IN", yearlyUsd: 4, firstYearUsd: 3},
		} {
			for _, end := range []string{"expired", "redeemed"} {
				networkId := resultsFunnelTestNetworkIn(experiment, model.ExperimentVariantHoldout)
				userId := server.NewId()
				clientId := server.NewId()
				model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("extensionprice%s", networkId), userId)
				createWelcomeOfferSignupRow(ctx, networkId, tier.country)
				addresses[networkId] = tier.country
				clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, ClientId: &clientId})
				// from its own address: one address starts a limited number of trials a day
				clientSession.ClientAddress = fmt.Sprintf("[2001:db8:%x::1]:443", len(addresses))

				assertFirstYear(tier.country+" before the offer", clientSession, tier.yearlyUsd, tier.yearlyUsd)

				result, err := OnboardingOfferIssue(&OnboardingOfferIssueArgs{Surface: model.OnboardingOfferSurfaceExtension}, clientSession)
				if err != nil || result.Offer == nil || result.Offer.FirstYearUsd != tier.firstYearUsd || result.Offer.RegularYearUsd != tier.yearlyUsd {
					t.Fatalf("%s: the offer %+v, err %v, want %g of %g", tier.country, result, err, tier.firstYearUsd, tier.yearlyUsd)
				}
				assertFirstYear(tier.country+" with the offer", clientSession, tier.yearlyUsd, tier.firstYearUsd)

				if end == "expired" {
					expireWelcomeOffer(ctx, networkId)
				} else if !model.RedeemOnboardingOffer(ctx, networkId, model.OnboardingStoreStripe, server.NowUtc()) {
					t.Fatalf("%s: could not redeem the offer", tier.country)
				}
				assertFirstYear(tier.country+", offer "+end, clientSession, tier.yearlyUsd, tier.yearlyUsd)
			}
		}
	})
}

// A network whose extension reached the offer counts in no arm of the in-app offer
// experiment, in neither kind of row; every other experiment and the funnel still
// count it.
func TestBuildOnboardingResultsRowsLeavesOutTheExtensionsNetworks(t *testing.T) {
	experiment := resultsFunnelTestExperiment()
	introStep := resultsFunnelTestExperiment()
	introStep.Id = "offer_intro_step_test"
	introStep.Surface = model.ExperimentSurfaceOfferIntroStep
	other := resultsFunnelTestExperiment()
	other.Id = "reminder_test"
	other.Surface = model.ExperimentSurfaceReengageReminder
	config := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{experiment, introStep, other}}
	cohortAt := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)

	cohort := []*model.NetworkOnboarding{}
	facts := map[server.Id]*onboarding.NetworkFacts{}
	for _, variant := range []string{"control", model.ExperimentVariantHoldout} {
		for _, extension := range []bool{false, false, true} {
			row := &model.NetworkOnboarding{NetworkId: resultsFunnelTestNetworkIn(experiment, variant), CreatedAt: cohortAt, Platform: "android", Path: "b"}
			cohort = append(cohort, row)
			f := &onboarding.NetworkFacts{CohortAt: cohortAt, FirstEventAt: map[string]time.Time{
				model.EventOfferScreenEligible: cohortAt.Add(time.Minute),
			}}
			if extension {
				f.FirstEventAt[model.EventOfferExtensionExposed] = cohortAt.Add(time.Hour)
			}
			facts[row.NetworkId] = f
		}
	}

	exposures := map[string]int{}
	for _, r := range buildOnboardingResultsRows(config, cohort, facts, cohortAt.Add(9*24*time.Hour)) {
		exposures[r.Experiment] += r.Exposures
		if r.Experiment == experiment.Id || r.Experiment == experiment.Id+"@exposed" {
			exposures[r.Experiment+"/"+r.Variant] += r.Exposures
		}
	}
	for _, id := range []string{experiment.Id, experiment.Id + "@exposed"} {
		for _, variant := range []string{"control", model.ExperimentVariantHoldout} {
			connect.AssertEqual(t, exposures[id+"/"+variant], 2)
		}
	}
	connect.AssertEqual(t, exposures[introStep.Id], 4)
	connect.AssertEqual(t, exposures[other.Id], 6)
	connect.AssertEqual(t, exposures[ResultsExperimentAll], 6)
}
