package controller

// One free trial per card and per account, from the payment sheet to the paid plan
// (subscription_stripe_trial_rule.go, subscription_stripe_trial_question.go),
// against the test database and Redis and the synthetic Stripe of
// subscription_stripe_card_check_fake_test.go. Needs server.DefaultTestEnv.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A yearly payment sheet of the network, completed on the card with the fingerprint.
func addStripeTrialRuleSheet(fake *stripeCardCheckFake, network *stripeCardCheckDbNetwork, name string, fingerprint string) {
	addStripeCardCheckTrial(fake, network, name, true, "pass")
	fake.setCardFingerprint("pm_"+name, fingerprint)
	fake.setSubscriptionItem("sub_"+name, "si_"+name, "price_synthetic_yearly", 4000, "usd")
}

// The app's report of the refused trial, with the question.
func requireStripeTrialQuestion(t testing.TB, network *stripeCardCheckDbNetwork, name string) *StripeTrialQuestion {
	t.Helper()
	result, err := VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SubscriptionId: "sub_" + name}, network.clientSession)
	requireVerifyStatus(t, name, result, err, VerifyPurchaseStatusInvalid)
	if result.Error == nil || result.Error.Code != PurchaseErrorCodeTrialUsed || result.Error.Message != purchaseCardTrialUsedMessage {
		t.Fatalf("%s: the report says %+v, want trial_used", name, result.Error)
	}
	if result.TrialQuestion == nil {
		t.Fatalf("%s: the report asks nothing", name)
	}
	connect.AssertEqual(t, result.TrialQuestion.SubscriptionId, "sub_"+name)
	return result.TrialQuestion
}

// The rule from end to end. The first account's trial starts. The second account,
// with the same card entered again, gets no trial and no charge, and is asked; its
// yes pays once, also when it is sent again; and the report of the refused trial then
// answers for the paid plan. Nothing of the card is in the database, in Redis or in
// the log.
func TestStripeCardStartsOneFreeTrialAndASecondAccountIsAsked(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		fake := newStripeCardCheckFake(t)
		installStripeTrialRuleRedis(t)
		const fingerprint = "SyntheticCardA"
		log := captureStripeErrorTextTestLog(t, func() {
			first := newStripeCardCheckDbNetwork(t, ctx, "trialrulefirst")
			addStripeTrialRuleSheet(fake, first, "rulefirst", fingerprint)
			result, err := VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SubscriptionId: "sub_rulefirst"}, first.clientSession)
			requireVerifyStatus(t, "the first trial", result, err, VerifyPurchaseStatusCredited)
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, first.networkId), true)
			connect.AssertEqual(t, fake.metadata("sub_rulefirst")[stripeMetadataTrialCard], stripeTrialCardFirst)
			connect.AssertEqual(t, fake.metadata("sub_rulefirst")[stripeMetadataPaymentSheet], stripePaymentSheetAttached)

			second := newStripeCardCheckDbNetwork(t, ctx, "trialrulesecond")
			connect.AssertEqual(t, stripePurchaseTrialDays(ctx, second.networkId, model.PlanYearly, false), StripeSubscriptionTrialDays)
			addStripeTrialRuleSheet(fake, second, "rulesecond", fingerprint)
			// a webhook sees the card before the app reports it
			deliverStripeCardCheckEvent(t, ctx, "setup_intent.succeeded", stripeCardCheckSetupIntent(second.customerId, "pm_rulesecond"))
			question := requireStripeTrialQuestion(t, second, "rulesecond")
			connect.AssertEqual(t, *question.AmountDue, *stripeExactAmount(4000, "usd"))
			connect.AssertEqual(t, fake.status("sub_rulesecond"), "canceled")
			deliverStripeCardCheckEvent(t, ctx, "invoice.paid", stripeCardCheckInvoicePaid("in_rulesecond", second.customerId))
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, second.networkId), false)
			ledgerRows, renewalRows := stripeVerifyDbCounts(t, ctx, second.networkId, "in_rulesecond")
			connect.AssertEqual(t, ledgerRows, 0)
			connect.AssertEqual(t, renewalRows, 0)
			_, charged, _ := fake.plans()
			connect.AssertEqual(t, len(charged), 0)
			// an app that doesn't know the question is told to try again: its next
			// purchase is the plan without the free days
			connect.AssertEqual(t, stripePurchaseTrialDays(ctx, second.networkId, model.PlanYearly, false), 0)

			for range 2 {
				answered, err := StripeTrialAnswer(&StripeTrialAnswerArgs{
					SubscriptionId: question.SubscriptionId,
					Subscribe:      true,
					AmountDue:      question.AmountDue,
				}, second.clientSession)
				connect.AssertEqual(t, err, nil)
				if answered.Status != StripeTrialAnswerStatusSubscribed {
					t.Fatalf("answered %+v %+v, want subscribed", answered, answered.Error)
				}
				_, charged, _ = fake.plans()
				connect.AssertEqual(t, charged, []int64{4000})
				ledgerRows, renewalRows = stripeVerifyDbCounts(t, ctx, second.networkId, "in_plan1")
				connect.AssertEqual(t, ledgerRows, 1)
				connect.AssertEqual(t, renewalRows, 1)
			}
			connect.AssertEqual(t, model.IsProNetworkFresh(ctx, second.networkId), true)
			connect.AssertEqual(t, stripeTrialQuestionOpen(ctx, second.networkId), false)
			result, err = VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SubscriptionId: "sub_rulesecond"}, second.clientSession)
			requireVerifyStatus(t, "the refused trial after the yes", result, err, VerifyPurchaseStatusAlreadyCredited)
			connect.AssertEqual(t, result.InvoiceId, "in_plan1")
			if result.TrialQuestion != nil {
				t.Fatal("still asked after the yes")
			}
		})
		if places := stripeCardKeptIn(t, ctx, []string{fingerprint}); len(places) != 0 {
			t.Fatalf("the card is kept: %q", places)
		}
		if strings.Contains(log, fingerprint) {
			t.Fatalf("the log has the card: %s", log)
		}
		if !strings.Contains(log, "[stripe]card check: no free payment_sheet trial for subscription sub_rulesecond") {
			t.Fatalf("the refusal is not logged: %s", log)
		}
	})
}

// The yes that is paid while its answer is lost, and credited by nobody yet: the
// report of the refused trial credits the plan.
func TestStripeTrialReportCreditsAPlanWhoseAnswerWasLost(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		fake := newStripeCardCheckFake(t)
		installStripeTrialRuleRedis(t)
		network := newStripeCardCheckDbNetwork(t, ctx, "trialrulelost")
		addStripeTrialRuleSheet(fake, network, "rulelost", "SyntheticCardA")
		fake.setSubscriptionField("sub_rulelost", "status", "canceled")
		fake.setSubscriptionField("sub_rulelost", "canceled_at", server.NowUtc().Unix())
		fake.setSubscriptionField("sub_rulelost", "metadata", map[string]any{
			"network_id": network.networkId.String(), "plan": "yearly", "payment_sheet": "pending", "card_check": "trial_used",
		})
		trial, err := stripeReadRefusedTrial(ctx, "sub_rulelost", network.networkId)
		connect.AssertEqual(t, err, nil)
		_, err = trial.subscribe(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, network.networkId), false)

		result, err := VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SubscriptionId: "sub_rulelost"}, network.clientSession)
		requireVerifyStatus(t, "the lost answer", result, err, VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, result.InvoiceId, "in_plan1")
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, network.networkId), true)
	})
}

// A trial with Klarna, from the refusal to the plan paid on Stripe's page. The first
// page ends with a payment that was never confirmed. What Stripe says late about that
// plan gives nothing, and the second page's payment is credited once, by whichever
// comes first: Stripe's event, the customer's next yes or the app's report.
func TestStripeTrialPayPageCreditsThePaidPlanOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		fake := newStripeCardCheckFake(t)
		installStripeTrialRuleRedis(t)
		installStripeTrialPayPageUrls(t)
		network := newStripeCardCheckDbNetwork(t, ctx, "trialrulepage")
		addStripeTrialRuleSheet(fake, network, "rulepage", "")
		fake.addPaymentMethod("pm_rulepage", network.customerId, "klarna")
		report := func() *VerifyStorePurchaseResult {
			t.Helper()
			result, err := VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SubscriptionId: "sub_rulepage"}, network.clientSession)
			connect.AssertEqual(t, err, nil)
			return result
		}
		question := report().TrialQuestion
		if question == nil {
			t.Fatal("the report asks nothing")
		}
		connect.AssertEqual(t, question.Reason, StripeTrialQuestionReasonNoCard)
		yes := func() *StripeTrialAnswerResult {
			t.Helper()
			answered, err := StripeTrialAnswer(&StripeTrialAnswerArgs{
				SubscriptionId: question.SubscriptionId,
				Subscribe:      true,
				AmountDue:      question.AmountDue,
			}, network.clientSession)
			connect.AssertEqual(t, err, nil)
			return answered
		}
		requirePage := func(page string) {
			t.Helper()
			if answered := yes(); answered.Status != StripeTrialAnswerStatusConfirm || !strings.HasSuffix(answered.ConfirmUrl, "/cs_page"+page) {
				t.Fatalf("answered %+v %+v, want page %s", answered, answered.Error, page)
			}
		}
		requireCredits := func(invoiceId string, count int) {
			t.Helper()
			ledgerRows, renewalRows := stripeVerifyDbCounts(t, ctx, network.networkId, invoiceId)
			connect.AssertEqual(t, ledgerRows, count)
			connect.AssertEqual(t, renewalRows, count)
		}

		requirePage("1")
		requirePage("1")
		fake.payOnPage(1, "pm_rulepage", "requires_confirmation")
		connect.AssertEqual(t, stripeCheckoutCyclingExpire(ctx, "cs_page1"), nil)
		requirePage("2")
		connect.AssertEqual(t, fake.status("sub_page1"), "canceled")
		now := server.NowUtc()
		late := stripeCardCheckInvoicePaid("in_page1", network.customerId)
		late["total"] = 4000
		late["status"] = "void"
		deliverStripeCardCheckEvent(t, ctx, "invoice.payment_failed", late)
		deliverStripeCardCheckEvent(t, ctx, "invoice.voided", late)
		deleted := stripeDeletedTestSubscription("sub_page1", network.networkId, now, now, "cancellation_requested")
		stripeDeletedTestDeliver(t, ctx, "customer.subscription.deleted", deleted)
		requireCredits("in_page1", 0)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, network.networkId), false)
		requirePage("2")

		fake.payOnPage(2, "pm_rulepage", "succeeded")
		paid := stripeCardCheckInvoicePaid("in_page2", network.customerId)
		paid["total"] = 4000
		deliverStripeCardCheckEvent(t, ctx, "invoice.paid", paid)
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, network.networkId), true)
		connect.AssertEqual(t, yes().Status, StripeTrialAnswerStatusSubscribed)
		reported := report()
		connect.AssertEqual(t, reported.Status, VerifyPurchaseStatusAlreadyCredited)
		connect.AssertEqual(t, reported.InvoiceId, "in_page2")
		requireCredits("in_page1", 0)
		requireCredits("in_page2", 1)
		forms, charged, _ := fake.plans()
		connect.AssertEqual(t, len(forms), 0)
		connect.AssertEqual(t, charged, []int64{4000})
		connect.AssertEqual(t, len(fake.payPages()), 2)

		// Stripe's word that the page is complete counts it, and credits nothing more
		previousSkus := stripeSkusFunc
		stripeSkusFunc = func() map[string]*Sku {
			return map[string]*Sku{stripeTrialRuleFakeProProduct: {Supporter: true}}
		}
		t.Cleanup(func() { stripeSkusFunc = previousSkus })
		counts := stripeTrialPayPageCounts()
		deliverStripeCardCheckEvent(t, ctx, "checkout.session.completed", fake.payPage(2))
		connect.AssertEqual(t, counts(), map[string]float64{"klarna paid": 1})
		requireCredits("in_page2", 1)
	})
}

// A no leaves the free plan: nothing is charged, the card is gone, and the account
// may start over. The end of the refused trial is no canceled trial of an account
// that had one before.
func TestStripeTrialAnswerNoLeavesTheFreePlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fake := newStripeCardCheckFake(t)
		installStripeTrialRuleRedis(t)
		network := newStripeCardCheckDbNetwork(t, ctx, "trialruleno")
		addStripeTrialRuleTrial(t, fake, "earlier", "SyntheticCardA", map[string]string{stripeMetadataTrialCard: stripeTrialCardFirst})
		fake.addTrialCheckCharge("SyntheticCardA", "sub_earlier", server.NowUtc().Add(-48*time.Hour))
		addStripeTrialRuleSheet(fake, network, "ruleno", "SyntheticCardA")
		question := requireStripeTrialQuestion(t, network, "ruleno")

		other := newStripeCardCheckDbNetwork(t, ctx, "trialruleother")
		refused, err := StripeTrialAnswer(&StripeTrialAnswerArgs{SubscriptionId: question.SubscriptionId}, other.clientSession)
		connect.AssertEqual(t, err, nil)
		requireStripeTrialAnswerRefused(t, refused, PurchaseErrorCodeInvalidRequest)

		answered, err := StripeTrialAnswer(&StripeTrialAnswerArgs{SubscriptionId: question.SubscriptionId}, network.clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, answered.Status, StripeTrialAnswerStatusClosed)
		_, charged, _ := fake.plans()
		connect.AssertEqual(t, len(charged), 0)
		_, detached, _ := fake.writes()
		connect.AssertEqual(t, detached, []string{"pm_ruleno"})
		connect.AssertEqual(t, model.IsProNetworkFresh(ctx, network.networkId), false)
		connect.AssertEqual(t, stripePurchaseTrialDays(ctx, network.networkId, model.PlanYearly, false), StripeSubscriptionTrialDays)
		result, err := VerifyStripeCheckout(&VerifyStripeCheckoutArgs{SubscriptionId: "sub_ruleno"}, network.clientSession)
		requireVerifyStatus(t, "after the no", result, err, VerifyPurchaseStatusInvalid)
		if result.TrialQuestion != nil {
			t.Fatal("still asked after the no")
		}

		connect.AssertEqual(t, recordOutcomeEvent(ctx, network.networkId, model.EventPurchaseCompleted, map[string]any{"store": model.OnboardingStoreStripe, "plan": model.PlanYearly, "trial": true}, model.OnboardingStoreStripe), true)
		now := server.NowUtc()
		deleted := stripeDeletedTestSubscription("sub_ruleno", network.networkId, now, now.Add(14*24*time.Hour), "cancellation_requested")
		deleted["metadata"] = map[string]any{"network_id": network.networkId.String(), "plan": "yearly", "card_check": "trial_used"}
		stripeDeletedTestDeliver(t, ctx, "customer.subscription.deleted", deleted)
		connect.AssertEqual(t, model.HasOnboardingEvent(ctx, network.networkId, model.EventTrialCancelled), false)
	})
}

// The turn is one for the fleet: while one decision has it another waits, until it is
// given back, and what was taken over since is not given back by the one before.
func TestStripeTrialTurnIsTakenOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := defaultStripeTrialRuleSettings()
		settings.TurnPoll = time.Millisecond
		giveBack, err := stripeTakeTrialTurn(ctx, settings)
		connect.AssertEqual(t, err, nil)

		waitCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		_, err = stripeTakeTrialTurn(waitCtx, settings)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a second turn answered %v while the first was taken", err)
		}

		// the first one's turn ended by itself, and another took it
		server.Redis(ctx, func(r server.RedisClient) {
			ttl, err := r.PTTL(ctx, stripeTrialTurnRedisKey).Result()
			connect.AssertEqual(t, err, nil)
			if ttl <= 0 || settings.TurnTtl < ttl {
				t.Fatalf("the turn ends in %s, want within %s", ttl, settings.TurnTtl)
			}
			server.Raise(r.Del(ctx, stripeTrialTurnRedisKey).Err())
		})
		giveBackSecond, err := stripeTakeTrialTurn(ctx, settings)
		connect.AssertEqual(t, err, nil)
		giveBack()
		taken := func() bool {
			count := int64(0)
			server.Redis(ctx, func(r server.RedisClient) {
				value, err := r.Exists(ctx, stripeTrialTurnRedisKey).Result()
				server.Raise(err)
				count = value
			})
			return 0 < count
		}
		connect.AssertEqual(t, taken(), true)
		giveBackSecond()
		connect.AssertEqual(t, taken(), false)
	})
}

// Which network was asked is noted for a day, as the refused trial's id.
func TestStripeTrialQuestionNoteEndsByItself(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		notes := &redisStripeTrialQuestionNotes{}
		connect.AssertEqual(t, stripeTrialQuestionOpen(ctx, networkId), false)
		connect.AssertEqual(t, notes.set(ctx, networkId, "sub_noted", stripeTrialQuestionTime), nil)
		connect.AssertEqual(t, stripeTrialQuestionOpen(ctx, networkId), true)
		connect.AssertEqual(t, stripeTrialQuestionOpen(ctx, server.NewId()), false)
		subscriptionId, err := notes.get(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, subscriptionId, "sub_noted")
		server.Redis(ctx, func(r server.RedisClient) {
			ttl, err := r.PTTL(ctx, notes.key(networkId)).Result()
			connect.AssertEqual(t, err, nil)
			if ttl <= stripeTrialQuestionTime-time.Minute || stripeTrialQuestionTime < ttl {
				t.Fatalf("the note ends in %s, want a day", ttl)
			}
		})
		connect.AssertEqual(t, notes.clear(ctx, networkId), nil)
		connect.AssertEqual(t, stripeTrialQuestionOpen(ctx, networkId), false)
	})
}

// An account that had its free trial, at any store and long over, is offered none:
// the plan card's prices say why, and the payment sheet and Checkout charge the year
// at once. An account that paid without a trial is still offered one.
func TestStripeAccountThatHadItsTrialIsOfferedNone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installWinbackTestEnv(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		day := 24 * time.Hour
		start := server.NowUtc().Add(-90 * day)
		trialSheetCount := 0
		for name, entry := range map[string]struct {
			market  string
			length  time.Duration
			revenue model.NanoCents
			used    bool
		}{
			"no Pro before":       {"", 0, 0, false},
			"a trial at Stripe":   {model.SubscriptionMarketStripe, 14 * day, 0, true},
			"a trial at Play":     {model.SubscriptionMarketGoogle, 14 * day, 1_000_000, true},
			"a month paid before": {model.SubscriptionMarketStripe, 31 * day, model.UsdToNanoCents(5), false},
		} {
			networkId, clientSession := cardPlanTestNetwork(t, ctx, "accounttrial")
			if entry.market != "" {
				runningPlanWindow(t, ctx, networkId, entry.market, start, start.Add(entry.length), SubscriptionGracePeriod, entry.revenue)
			}
			wantDays, wantForm := StripeSubscriptionTrialDays, "14"
			if entry.used {
				wantDays, wantForm = 0, ""
			}
			prices, err := StripePrices("US", clientSession)
			connect.AssertEqual(t, err, nil)
			if prices.YearlyTrialDays != wantDays || prices.YearlyTrialUsed != entry.used {
				t.Fatalf("%s: the prices offer %d free days and say used = %t, want %d and %t", name, prices.YearlyTrialDays, prices.YearlyTrialUsed, wantDays, entry.used)
			}
			sheet := gammaCardTestSheet(t, clientSession)
			if sheet.Error != nil || sheet.TrialDays != wantDays {
				t.Fatalf("%s: the payment sheet has %d free days (%+v), want %d", name, sheet.TrialDays, sheet.Error, wantDays)
			}
			connect.AssertEqual(t, stripeEnv.lastSubscriptionForm().Get("trial_period_days"), wantForm)
			checkout := gammaCardTestCheckoutOf(t, clientSession, StripeItemProYearly)
			if checkout.Error != nil {
				t.Fatalf("%s: checkout was refused: %+v (unexpected stripe calls %v)", name, checkout.Error, stripeEnv.unexpected)
			}
			connect.AssertEqual(t, stripeEnv.lastCheckoutForm().Get("subscription_data[trial_period_days]"), wantForm)
			// only a trial leaves Link's own kind out: it names no card
			wantDisplay := ""
			if !entry.used {
				trialSheetCount += 1
				wantDisplay = "never"
			}
			connect.AssertEqual(t, stripeEnv.lastCheckoutForm().Get("wallet_options[link][display]"), wantDisplay)
			connect.AssertEqual(t, len(stripeEnv.setupIntentForms), trialSheetCount)
			if !entry.used {
				form := stripeEnv.setupIntentForms[trialSheetCount-1]
				connect.AssertEqual(t, len(form), 2)
				connect.AssertEqual(t, form.Get("payment_method_types[0]"), "card")
				connect.AssertEqual(t, form.Get("payment_method_types[1]"), "amazon_pay")
			}
		}
	})
}

// A trial's Checkout opens although Stripe refuses to hide Link: the session is made
// again without the wish, and with everything else.
func TestStripeTrialCheckoutOpensWhenLinkCantBeHidden(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		installWinbackTestEnv(t)
		stripeEnv := installWinbackStripeTestEnv(t)
		stripeEnv.refusesWalletOptions = true
		_, clientSession := cardPlanTestNetwork(t, context.Background(), "linkshown")
		checkout := gammaCardTestCheckoutOf(t, clientSession, StripeItemProYearly)
		if checkout.Error != nil || checkout.ClientSecret == "" {
			t.Fatalf("the trial's checkout did not open: %+v", checkout.Error)
		}
		connect.AssertEqual(t, len(stripeEnv.checkoutForms), 2)
		refused, made := stripeEnv.checkoutForms[0], stripeEnv.checkoutForms[1]
		connect.AssertEqual(t, refused.Get("wallet_options[link][display]"), "never")
		refused.Del("wallet_options[link][display]")
		connect.AssertEqual(t, made, refused)
		connect.AssertEqual(t, made.Get("subscription_data[trial_period_days]"), "14")
	})
}
