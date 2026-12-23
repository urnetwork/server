package controller

// The question after a refused free trial and its answer
// (subscription_stripe_trial_question.go), without a database: the synthetic Stripe
// of subscription_stripe_card_check_fake_test.go makes the paid plan. The flow with
// the database and Redis is in subscription_stripe_trial_rule_db_test.go.

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A network that was refused a trial on a card that had one before, and what its
// yes did in the database.
type stripeTrialQuestionTest struct {
	fake          *stripeCardCheckFake
	notes         *memoryStripeTrialQuestionNotes
	clientSession *session.ClientSession
	stateLock     sync.Mutex
	// the invoices credited, a repeated one again
	credited []string
	// the plans the trail names
	recorded []string
}

func newStripeTrialQuestionTest(t testing.TB, metadata map[string]string) *stripeTrialQuestionTest {
	t.Helper()
	self := &stripeTrialQuestionTest{fake: newStripeCardCheckFake(t), notes: installStripeTrialRuleMemory(t)}
	now := server.NowUtc()
	installStripeCardHoldTestHolder(t, newStripeCardHoldTestStore(now), nil, nil)
	installStripePurchaseTestAddresses(t)
	installStripePurchaseTestBudgets(t, now)
	previousRefusal, previousRecord, previousCredit := stripeTrialAnswerPlanRefusalFunc, stripeTrialAnswerRecordFunc, stripeTrialAnswerCreditFunc
	stripeTrialAnswerPlanRefusalFunc = func(clientSession *session.ClientSession, customerId string) string {
		if stripeCustomerSubscriptionBills(customerId) {
			return stripeAlreadySubscribedMessage
		}
		return ""
	}
	stripeTrialAnswerRecordFunc = func(ctx context.Context, networkId server.Id, change model.AccountChangeTrail) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.recorded = append(self.recorded, change.SubjectId)
	}
	stripeTrialAnswerCreditFunc = func(invoice *StripeEventInvoiceObject, clientSession *session.ClientSession) error {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.credited = append(self.credited, invoice.Id)
		return nil
	}
	t.Cleanup(func() {
		stripeTrialAnswerPlanRefusalFunc, stripeTrialAnswerRecordFunc, stripeTrialAnswerCreditFunc = previousRefusal, previousRecord, previousCredit
	})

	addStripeTrialRuleTrial(t, self.fake, "earlier", "SyntheticCardA", map[string]string{stripeMetadataTrialCard: stripeTrialCardFirst})
	self.fake.addTrialCheckCharge("SyntheticCardA", "sub_earlier", now.Add(-48*time.Hour))
	refused := addStripeTrialRuleTrial(t, self.fake, "refused", "SyntheticCardA", metadata)
	connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, refused), stripeTrialCardRefused)
	networkId, err := server.ParseId(refused.Metadata[stripeMetadataNetworkId])
	connect.AssertEqual(t, err, nil)
	self.clientSession = stripeVerifyTestSession(networkId)
	return self
}

func (self *stripeTrialQuestionTest) trial(t testing.TB) *stripeRefusedTrial {
	t.Helper()
	trial, err := stripeReadRefusedTrial(context.Background(), "sub_refused", self.clientSession.ByJwt.NetworkId)
	connect.AssertEqual(t, err, nil)
	if trial == nil {
		t.Fatal("the refused trial is not found")
	}
	return trial
}

func (self *stripeTrialQuestionTest) yes(t testing.TB) *StripeTrialAnswerResult {
	t.Helper()
	return self.trial(t).answerYes(stripeExactAmount(4000, "usd"), self.clientSession)
}

func (self *stripeTrialQuestionTest) requirePlans(t testing.TB, planCount int, charged ...int64) {
	t.Helper()
	forms, got, _ := self.fake.plans()
	if len(forms) != planCount || len(got) != len(charged) {
		t.Fatalf("Stripe made %d plans and charged %v, want %d plans and %v", len(forms), got, planCount, charged)
	}
	for i, amount := range charged {
		connect.AssertEqual(t, got[i], amount)
	}
}

func requireStripeTrialAnswerRefused(t testing.TB, result *StripeTrialAnswerResult, code string) {
	t.Helper()
	if result.Status != "" || result.Error == nil || result.Error.Code != code || result.Error.Message == "" {
		t.Fatalf("answered %+v %+v, want the error %s", result, result.Error, code)
	}
}

// The owner approved these words (2026-12-22); another wording needs a new yes.
func TestStripeTrialUsedTextIsTheApprovedOne(t *testing.T) {
	refusal := stripeCardCheckRefusalError(stripeCardCheckTrialUsed)
	connect.AssertEqual(t, refusal.Code, "trial_used")
	connect.AssertEqual(t, refusal.Message, "This card already had a free trial, so nothing was charged. Try again to subscribe without the free days.")
	refusal = stripeCardCheckRefusalError(stripeCardCheckAccountTrialUsed)
	connect.AssertEqual(t, refusal.Code, "trial_used")
	connect.AssertEqual(t, refusal.Message, "This account already had a free trial, so nothing was charged. Try again to subscribe without the free days.")
	refusal = stripeCardCheckRefusalError(stripeCardCheckNoCard)
	connect.AssertEqual(t, refusal.Code, "trial_needs_card")
	connect.AssertEqual(t, refusal.Message, "This isn't a card, so we didn't start a free trial. Nothing was charged.")
}

// A payment method that is not a card starts no trial and still pays: the question
// says why, and a yes makes the plan on it.
func TestStripeTrialQuestionOfAPaymentMethodThatIsNoCard(t *testing.T) {
	self := newStripeTrialQuestionTest(t, nil)
	stripeCardAuthorizationTrialPaying(t, self.fake, "nocard", map[string]string{
		stripeMetadataPlan:      model.PlanYearly,
		stripeMetadataNetworkId: self.clientSession.ByJwt.NetworkId.String(),
	}, "amazon_pay")
	self.fake.setSubscriptionItem("sub_nocard", "si_nocard", "price_synthetic_yearly", 4000, "usd")
	connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, readStripeTrialRuleTrial(t, "nocard")), stripeTrialCardRefused)
	trial, err := stripeReadRefusedTrial(context.Background(), "sub_nocard", self.clientSession.ByJwt.NetworkId)
	connect.AssertEqual(t, err, nil)
	question := trial.question(server.NowUtc())
	connect.AssertEqual(t, question.Reason, StripeTrialQuestionReasonNoCard)
	result := trial.answerYes(question.AmountDue, self.clientSession)
	connect.AssertEqual(t, result.Status, StripeTrialAnswerStatusSubscribed)
	self.requirePlans(t, 1, 4000)
	forms, _, _ := self.fake.plans()
	if !strings.Contains(forms[0], "default_payment_method=pm_nocard") {
		t.Fatalf("the plan is not paid with the payment method the customer chose: %s", forms[0])
	}
}

// An account that had its trial is asked the same question, for its own reason, and
// a yes charges the card it just entered.
func TestStripeTrialQuestionOfAnAccountThatHadItsTrial(t *testing.T) {
	self := newStripeTrialQuestionTest(t, nil)
	account := map[string]string{stripeMetadataNetworkId: self.clientSession.ByJwt.NetworkId.String()}
	addStripeTrialRuleTrial(t, self.fake, "attached", "SyntheticCardB", map[string]string{
		stripeMetadataNetworkId:    account[stripeMetadataNetworkId],
		stripeMetadataPaymentSheet: stripePaymentSheetAttached,
	})
	self.fake.addCheckedTrial("SyntheticCardB", "sub_attached", self.clientSession.ByJwt.NetworkId, server.NowUtc().Add(-48*time.Hour))
	again := addStripeTrialRuleTrial(t, self.fake, "again", "SyntheticCardC", account)
	connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, again), stripeTrialCardRefused)
	trial, err := stripeReadRefusedTrial(context.Background(), "sub_again", self.clientSession.ByJwt.NetworkId)
	connect.AssertEqual(t, err, nil)
	question := trial.question(server.NowUtc())
	connect.AssertEqual(t, question.Reason, StripeTrialQuestionReasonAccount)
	self.requirePlans(t, 0)
	result := trial.answerYes(question.AmountDue, self.clientSession)
	connect.AssertEqual(t, result.Status, StripeTrialAnswerStatusSubscribed)
	self.requirePlans(t, 1, 4000)
}

// The question names what a yes charges and what the plan renews for, and stays for
// a day: then, or once the card is gone or the answer was no, there is none.
func TestStripeTrialQuestionNamesTheCharge(t *testing.T) {
	self := newStripeTrialQuestionTest(t, nil)
	now := server.NowUtc()
	trial := self.trial(t)
	question := trial.question(now)
	if question == nil {
		t.Fatal("nothing is asked")
	}
	connect.AssertEqual(t, question.SubscriptionId, "sub_refused")
	connect.AssertEqual(t, question.Reason, StripeTrialQuestionReasonCard)
	connect.AssertEqual(t, question.Plan, model.PlanYearly)
	connect.AssertEqual(t, *question.AmountDue, SubscriptionPrice{AmountMicros: 40_000_000, Currency: "USD"})
	connect.AssertEqual(t, *question.RenewPrice, SubscriptionPrice{AmountMicros: 40_000_000, Currency: "USD"})
	canceledAt := time.Unix(trial.sub.CanceledAt, 0).UTC()
	connect.AssertEqual(t, *question.AnswerBefore, canceledAt.Add(24*time.Hour))
	self.requirePlans(t, 0)

	if trial.question(canceledAt.Add(24*time.Hour)) != nil {
		t.Fatal("still asked after a day")
	}
	trial.card = nil
	if trial.question(now) != nil {
		t.Fatal("still asked without the card")
	}
	other, err := stripeReadRefusedTrial(context.Background(), "sub_refused", server.NewId())
	connect.AssertEqual(t, err, nil)
	if other != nil {
		t.Fatal("another network reads the refused trial")
	}
	started, err := stripeReadRefusedTrial(context.Background(), "sub_earlier", server.NewId())
	connect.AssertEqual(t, err, nil)
	if started != nil {
		t.Fatal("a trial that started has a question")
	}
}

// The welcome offer stays: a yes charges the first year's price of the offer, and
// the plan renews for the full one.
func TestStripeTrialQuestionKeepsTheWelcomeOffer(t *testing.T) {
	config := model.OnboardingConfig{Enabled: true}
	config.Offer.PercentOff = 25
	config.Offer.ValidityDays = 7
	config.Offer.StripeCouponId = "synthetic_welcome"
	t.Cleanup(model.Testing_SetOnboardingConfig(&config))
	stripeCouponCache.Store("synthetic_welcome", "synthetic_welcome")
	t.Cleanup(func() { stripeCouponCache.Delete("synthetic_welcome") })

	self := newStripeTrialQuestionTest(t, map[string]string{stripeMetadataOnboardingOffer: "1"})
	question := self.trial(t).question(server.NowUtc())
	connect.AssertEqual(t, question.AmountDue.AmountMicros, int64(30_000_000))
	connect.AssertEqual(t, question.RenewPrice.AmountMicros, int64(40_000_000))

	requireStripeTrialAnswerRefused(t, self.yes(t), PurchaseErrorCodeQuoteExpired)
	self.requirePlans(t, 0)
	result := self.trial(t).answerYes(question.AmountDue, self.clientSession)
	connect.AssertEqual(t, result.Status, StripeTrialAnswerStatusSubscribed)
	self.requirePlans(t, 1, 3000)
	forms, _, _ := self.fake.plans()
	for _, want := range []string{"discounts[0][coupon]=synthetic_welcome", "metadata[onboarding_offer]=1"} {
		if !strings.Contains(forms[0], want) {
			t.Errorf("the plan %q lacks %s", forms[0], want)
		}
	}
}

// A regional price that the card doesn't pay is not asked for: the refused trial's
// price moves to the card's before the question.
func TestStripeTrialQuestionAsksTheCardsPrice(t *testing.T) {
	priceTierTestTiers(t)
	stripeTrialTierTestPrices(t)
	fake := newStripeCardCheckFake(t)
	installStripeTrialRuleMemory(t)
	addStripeTrialRuleTrial(t, fake, "earlier", "SyntheticCardA", map[string]string{stripeMetadataTrialCard: stripeTrialCardFirst})
	fake.addTrialCheckCharge("SyntheticCardA", "sub_earlier", server.NowUtc().Add(-48*time.Hour))
	addStripeTrialRuleTrial(t, fake, "refused", "SyntheticCardA", map[string]string{stripeMetadataPriceTier: priceTierTestRegional})
	fake.setCardCountry("pm_refused", "US")
	connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, readStripeTrialRuleTrial(t, "refused")), stripeTrialCardRefused)
	updates, _, _ := fake.writes()
	connect.AssertEqual(t, len(updates), 1)
	for _, want := range []string{
		"items[0][price]=price_standard_yearly",
		"proration_behavior=none",
		"metadata[price_tier]=standard",
		"metadata[card_check]=trial_used",
	} {
		if !strings.Contains(updates[0], want) {
			t.Errorf("the refusal %q lacks %s", updates[0], want)
		}
	}
}

// A yes makes one paid plan on the saved card, with no free days and nothing of a
// payment sheet, and charges it once: also when it is sent again, because it was
// tapped twice or its answer was lost.
func TestStripeTrialAnswerYesChargesOnce(t *testing.T) {
	self := newStripeTrialQuestionTest(t, map[string]string{stripeMetadataPriceTier: "standard"})
	connect.AssertEqual(t, stripeTrialQuestionOpen(context.Background(), self.clientSession.ByJwt.NetworkId), true)
	for range 3 {
		result := self.yes(t)
		if result.Status != StripeTrialAnswerStatusSubscribed || result.Error != nil {
			t.Fatalf("answered %+v %+v, want subscribed", result, result.Error)
		}
		self.requirePlans(t, 1, 4000)
	}
	forms, _, _ := self.fake.plans()
	for _, want := range []string{
		"customer=cus_refused",
		"default_payment_method=pm_refused",
		"items[0][price]=price_synthetic_yearly",
		"payment_behavior=allow_incomplete",
		"metadata[refused_trial]=sub_refused",
		"metadata[network_id]=" + self.clientSession.ByJwt.NetworkId.String(),
		"metadata[plan]=yearly",
		"metadata[price_tier]=standard",
	} {
		if !strings.Contains("&"+forms[0]+"&", "&"+want+"&") {
			t.Errorf("the plan %q lacks %s", forms[0], want)
		}
	}
	for _, unwanted := range []string{"trial", "payment_sheet", "card_check"} {
		if strings.Contains(strings.ReplaceAll(forms[0], "refused_trial", ""), unwanted) {
			t.Errorf("the plan %q has %s", forms[0], unwanted)
		}
	}
	for _, invoiceId := range self.credited {
		connect.AssertEqual(t, invoiceId, "in_plan1")
	}
	connect.AssertEqual(t, self.recorded, []string{"sub_plan1"})
	connect.AssertEqual(t, stripeTrialQuestionOpen(context.Background(), self.clientSession.ByJwt.NetworkId), false)
}

// Two taps at the same moment: whichever comes first, one plan and one charge, and
// both are told that they subscribed.
func TestStripeTrialAnswerTwoTapsChargeOnce(t *testing.T) {
	self := newStripeTrialQuestionTest(t, nil)
	results := make([]*StripeTrialAnswerResult, 2)
	answered := sync.WaitGroup{}
	// neither goes on before both saw that no plan bills yet, so both ask Stripe for
	// the plan
	looked := sync.WaitGroup{}
	looked.Add(len(results))
	refusal := stripeTrialAnswerPlanRefusalFunc
	stripeTrialAnswerPlanRefusalFunc = func(clientSession *session.ClientSession, customerId string) string {
		refused := refusal(clientSession, customerId)
		looked.Done()
		looked.Wait()
		return refused
	}
	for i := range results {
		// both read the question before either answers it
		trial := self.trial(t)
		answered.Add(1)
		go func() {
			defer answered.Done()
			results[i] = trial.answerYes(stripeExactAmount(4000, "usd"), self.clientSession)
		}()
	}
	answered.Wait()
	for _, result := range results {
		if result.Status != StripeTrialAnswerStatusSubscribed {
			t.Errorf("answered %+v %+v, want subscribed", result, result.Error)
		}
	}
	self.requirePlans(t, 1, 4000)

	// a later tap finds the first one's plan billing already
	stripeTrialAnswerPlanRefusalFunc = refusal
	late := self.trial(t)
	late.answers = nil
	connect.AssertEqual(t, late.answerYes(stripeExactAmount(4000, "usd"), self.clientSession).Status, StripeTrialAnswerStatusSubscribed)
	self.requirePlans(t, 1, 4000)
}

// Stripe says that another request makes the plan now: the second one waits for it.
func TestStripeTrialAnswerWaitsForTheOneInFlight(t *testing.T) {
	self := newStripeTrialQuestionTest(t, nil)
	self.fake.conflictPlans(1)
	connect.AssertEqual(t, self.yes(t).Status, StripeTrialAnswerStatusSubscribed)
	self.requirePlans(t, 1, 4000)
}

// The card is declined: the plan is ended so that nothing takes the payment later,
// and the customer is told. Another yes is a new try, and pays.
func TestStripeTrialAnswerDeclinedCard(t *testing.T) {
	self := newStripeTrialQuestionTest(t, nil)
	self.fake.answerPlanPayment("pm_refused", "insufficient_funds")
	requireStripeTrialAnswerRefused(t, self.yes(t), PurchaseErrorCodeCardDeclined)
	self.requirePlans(t, 1)
	_, _, voided := self.fake.plans()
	connect.AssertEqual(t, voided, []string{"in_plan1"})
	connect.AssertEqual(t, self.fake.status("sub_plan1"), "canceled")
	connect.AssertEqual(t, len(self.credited), 0)
	// the customer can pay another way too: the next sheet has no free days
	connect.AssertEqual(t, stripeTrialQuestionOpen(context.Background(), self.clientSession.ByJwt.NetworkId), true)

	self.fake.answerPlanPayment("pm_refused", "")
	connect.AssertEqual(t, self.yes(t).Status, StripeTrialAnswerStatusSubscribed)
	self.requirePlans(t, 2, 4000)
}

// A declined payment whose invoice can't be ended may still be paid on Stripe's page:
// the customer is told that it isn't known.
func TestStripeTrialAnswerDeclinedAndNotEnded(t *testing.T) {
	self := newStripeTrialQuestionTest(t, nil)
	self.fake.answerPlanPayment("pm_refused", "insufficient_funds")
	self.fake.failRoute("POST /v1/invoices/in_plan1/void", http.StatusInternalServerError)
	requireStripeTrialAnswerRefused(t, self.yes(t), PurchaseErrorCodePaymentUnknown)
	connect.AssertEqual(t, self.fake.status("sub_plan1"), "incomplete")
}

// The bank wants the customer to confirm: Stripe's page is the answer, again for a
// repeated yes, and once confirmed the plan runs. A no ends it unpaid.
func TestStripeTrialAnswerConfirmedAtTheBank(t *testing.T) {
	self := newStripeTrialQuestionTest(t, nil)
	self.fake.answerPlanPayment("pm_refused", "confirm")
	for range 2 {
		result := self.yes(t)
		connect.AssertEqual(t, result.Status, StripeTrialAnswerStatusConfirm)
		connect.AssertEqual(t, result.ConfirmUrl, "https://invoice.stripe.com/i/in_plan1")
		self.requirePlans(t, 1)
	}
	self.fake.confirmPlan("sub_plan1")
	connect.AssertEqual(t, self.yes(t).Status, StripeTrialAnswerStatusSubscribed)
	self.requirePlans(t, 1, 4000)
	connect.AssertEqual(t, self.credited, []string{"in_plan1"})

	other := newStripeTrialQuestionTest(t, nil)
	other.fake.answerPlanPayment("pm_refused", "confirm")
	connect.AssertEqual(t, other.yes(t).Status, StripeTrialAnswerStatusConfirm)
	connect.AssertEqual(t, other.trial(t).answerNo(other.clientSession).Status, StripeTrialAnswerStatusClosed)
	_, _, voided := other.fake.plans()
	connect.AssertEqual(t, voided, []string{"in_plan1"})
	connect.AssertEqual(t, other.fake.status("sub_plan1"), "canceled")
	other.requirePlans(t, 1)
	_, detached, _ := other.fake.writes()
	connect.AssertEqual(t, detached, []string{"pm_refused"})
}

// A no charges nothing and lets the card go. A yes afterwards starts nothing: the
// customer starts over.
func TestStripeTrialAnswerNo(t *testing.T) {
	self := newStripeTrialQuestionTest(t, nil)
	for range 2 {
		connect.AssertEqual(t, self.trial(t).answerNo(self.clientSession).Status, StripeTrialAnswerStatusClosed)
		_, detached, _ := self.fake.writes()
		connect.AssertEqual(t, detached, []string{"pm_refused"})
	}
	connect.AssertEqual(t, stripeTrialQuestionOpen(context.Background(), self.clientSession.ByJwt.NetworkId), false)
	if self.trial(t).question(server.NowUtc()) != nil {
		t.Fatal("still asked after the no")
	}
	requireStripeTrialAnswerRefused(t, self.yes(t), PurchaseErrorCodeStartFailed)
	self.requirePlans(t, 0)
}

// A no that comes after a yes whose answer was lost: the plan is paid for and stays,
// and so does its card.
func TestStripeTrialAnswerNoAfterALostYes(t *testing.T) {
	self := newStripeTrialQuestionTest(t, nil)
	connect.AssertEqual(t, self.yes(t).Status, StripeTrialAnswerStatusSubscribed)
	connect.AssertEqual(t, self.trial(t).answerNo(self.clientSession).Status, StripeTrialAnswerStatusSubscribed)
	connect.AssertEqual(t, self.fake.status("sub_plan1"), "active")
	_, detached, _ := self.fake.writes()
	connect.AssertEqual(t, len(detached), 0)
}

// Stripe refuses the plan: nothing was charged, and the customer can try again.
// Stripe doesn't answer: that isn't known.
func TestStripeTrialAnswerWhenStripeFails(t *testing.T) {
	for status, code := range map[int]string{
		http.StatusBadRequest:          PurchaseErrorCodeStartFailed,
		http.StatusInternalServerError: PurchaseErrorCodePaymentUnknown,
	} {
		self := newStripeTrialQuestionTest(t, nil)
		self.fake.failRoute("POST /v1/subscriptions", status)
		requireStripeTrialAnswerRefused(t, self.yes(t), code)
		self.requirePlans(t, 0)
	}
}

// The questions nobody answered: the sweep lets a card go a day after its refusal,
// once, and leaves younger ones and a card that another plan of the customer charges.
func TestStripeSweepLetsTheCardsOfOldQuestionsGo(t *testing.T) {
	self := newStripeTrialQuestionTest(t, nil)
	ctx := context.Background()
	canceledAt := time.Unix(self.trial(t).sub.CanceledAt, 0)
	sweep := func(now time.Time, want int) {
		t.Helper()
		closedCount, err := stripeSweepTrialQuestions(ctx, now, 100)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, closedCount, want)
	}
	sweep(canceledAt.Add(23*time.Hour), 0)
	_, detached, _ := self.fake.writes()
	connect.AssertEqual(t, len(detached), 0)
	sweep(canceledAt.Add(25*time.Hour), 1)
	sweep(canceledAt.Add(26*time.Hour), 0)
	_, detached, _ = self.fake.writes()
	connect.AssertEqual(t, detached, []string{"pm_refused"})

	paying := newStripeTrialQuestionTest(t, nil)
	connect.AssertEqual(t, paying.yes(t).Status, StripeTrialAnswerStatusSubscribed)
	closedCount, err := stripeSweepTrialQuestions(ctx, canceledAt.Add(25*time.Hour), 100)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, closedCount, 1)
	_, detached, _ = paying.fake.writes()
	connect.AssertEqual(t, len(detached), 0)

	bounded := newStripeTrialQuestionTest(t, nil)
	closedCount, err = stripeSweepTrialQuestions(ctx, canceledAt.Add(25*time.Hour), 1)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, closedCount, 0)
	_, detached, _ = bounded.fake.writes()
	connect.AssertEqual(t, len(detached), 0)
}
