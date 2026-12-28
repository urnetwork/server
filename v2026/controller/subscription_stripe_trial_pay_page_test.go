package controller

// A yes to the question after a refused free trial, when the way to pay is not a card
// (subscription_stripe_trial_pay_page.go), without a database. The synthetic Stripe
// hands a payment with a saved one back unconfirmed, as Stripe's sandbox did.

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Where Stripe's page sends the customer afterwards.
func installStripeTrialPayPageUrls(t testing.TB) {
	previousUrls := stripeCheckoutUrls
	stripeCheckoutUrls = func() StripeCheckoutUrls {
		return StripeCheckoutUrls{
			SuccessUrl: "https://ur.io/checkout/success?session_id={CHECKOUT_SESSION_ID}",
			CancelUrl:  "https://ur.io/checkout/cancel",
		}
	}
	t.Cleanup(func() { stripeCheckoutUrls = previousUrls })
}

// A network whose trial was refused because it would be paid with kind.
type stripeTrialPayPageTest struct {
	*stripeTrialQuestionTest
	kind string
}

func newStripeTrialPayPageTest(t testing.TB, kind string, metadata map[string]string) *stripeTrialPayPageTest {
	t.Helper()
	self := &stripeTrialPayPageTest{stripeTrialQuestionTest: newStripeTrialQuestionTest(t, nil), kind: kind}
	allMetadata := map[string]string{
		stripeMetadataPlan:      model.PlanYearly,
		stripeMetadataNetworkId: self.clientSession.ByJwt.NetworkId.String(),
	}
	for name, value := range metadata {
		allMetadata[name] = value
	}
	stripeCardAuthorizationTrialPaying(t, self.fake, "nocard", allMetadata, kind)
	self.fake.setSubscriptionItem("sub_nocard", "si_nocard", "price_synthetic_yearly", 4000, "usd")
	connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, readStripeTrialRuleTrial(t, "nocard")), stripeTrialCardRefused)
	return self
}

func (self *stripeTrialPayPageTest) trial(t testing.TB) *stripeRefusedTrial {
	t.Helper()
	trial, err := stripeReadRefusedTrial(context.Background(), "sub_nocard", self.clientSession.ByJwt.NetworkId)
	connect.AssertEqual(t, err, nil)
	if trial == nil {
		t.Fatal("the refused trial is not found")
	}
	return trial
}

func (self *stripeTrialPayPageTest) yes(t testing.TB) *StripeTrialAnswerResult {
	t.Helper()
	trial := self.trial(t)
	amountDue := stripeExactAmount(4000, "usd")
	if question := trial.question(server.NowUtc()); question != nil {
		amountDue = question.AmountDue
	}
	return trial.answerYes(amountDue, self.clientSession)
}

func (self *stripeTrialPayPageTest) no(t testing.TB) *StripeTrialAnswerResult {
	t.Helper()
	return self.trial(t).answerNo(self.clientSession)
}

// The answer is the page numbered count, and nothing was charged for it: no plan was
// asked of Stripe, so none is left that could take a payment beside the page.
func (self *stripeTrialPayPageTest) requirePage(t testing.TB, result *StripeTrialAnswerResult, count string) {
	t.Helper()
	if result.Status != StripeTrialAnswerStatusConfirm || result.ConfirmUrl != "https://checkout.stripe.com/c/pay/cs_page"+count || result.Error != nil {
		t.Fatalf("%s: answered %+v %+v, want page %s", self.kind, result, result.Error, count)
	}
	self.requirePlans(t, 0)
}

func (self *stripeTrialPayPageTest) requirePages(t testing.TB, count int) {
	t.Helper()
	if forms := self.fake.payPages(); len(forms) != count {
		t.Fatalf("%s: Stripe made %d pages, want %d: %v", self.kind, len(forms), count, forms)
	}
}

// How the counts of the pages moved since the last call, as "kind result".
func stripeTrialPayPageCounts() func() map[string]float64 {
	before := map[string]float64{}
	read := func() map[string]float64 {
		moved := map[string]float64{}
		for _, kind := range stripeTrialPayPageKinds {
			for _, result := range stripeTrialPayPageResults {
				name := kind + " " + result
				count := testutil.ToFloat64(stripeTrialPayPagesTotal.WithLabelValues(kind, result))
				if count != before[name] {
					moved[name] = count - before[name]
				}
				before[name] = count
			}
		}
		return moved
	}
	read()
	return read
}

// A page is counted when it is made, not with each yes, and once more when it ends:
// paid, closed by a no, or left until its question is over. What the trial was refused
// with is counted by its kind only.
func TestStripeTrialPayPagesAreCounted(t *testing.T) {
	ctx := context.Background()
	counts := stripeTrialPayPageCounts()
	requireCounts := func(want map[string]float64) {
		t.Helper()
		if got := counts(); !maps.Equal(got, want) {
			t.Fatalf("counted %v, want %v", got, want)
		}
	}
	sweep := func(self *stripeTrialPayPageTest) {
		t.Helper()
		over := time.Unix(self.trial(t).sub.CanceledAt, 0).Add(25 * time.Hour)
		_, err := stripeSweepTrialQuestions(ctx, over, 100)
		connect.AssertEqual(t, err, nil)
	}
	for kind, name := range map[string]string{"klarna": "klarna", "cashapp": "cashapp", "amazon_pay": "amazon_pay", "link": "link", "paypal": "other"} {
		refused := newStripeTrialPayPageTest(t, kind, nil)
		for range 2 {
			refused.requirePage(t, refused.yes(t), "1")
		}
		requireCounts(map[string]float64{name + " opened": 1})
		connect.AssertEqual(t, refused.fake.payPage(1)["metadata"], map[string]any{"refused_trial": "sub_nocard", "refused_method": kind})
		for range 2 {
			connect.AssertEqual(t, refused.no(t).Status, StripeTrialAnswerStatusClosed)
		}
		sweep(refused)
		requireCounts(map[string]float64{name + " closed": 1})
	}

	// a question that opened no page counts nothing
	unasked := newStripeTrialPayPageTest(t, "klarna", nil)
	connect.AssertEqual(t, unasked.no(t).Status, StripeTrialAnswerStatusClosed)
	requireCounts(map[string]float64{})

	left := newStripeTrialPayPageTest(t, "klarna", nil)
	left.requirePage(t, left.yes(t), "1")
	requireCounts(map[string]float64{"klarna opened": 1})
	sweep(left)
	requireCounts(map[string]float64{"klarna expired": 1})
	sweep(left)
	requireCounts(map[string]float64{})

	paid := newStripeTrialPayPageTest(t, "klarna", nil)
	paid.requirePage(t, paid.yes(t), "1")
	paid.fake.payOnPage(1, "pm_nocard", "succeeded")
	metadata := map[string]string{"refused_trial": "sub_nocard", "refused_method": "klarna"}
	stripeCountPaidTrialPayPage(&StripeEventCheckoutCompleteObject{PaymentStatus: "unpaid", Metadata: metadata})
	stripeCountPaidTrialPayPage(&StripeEventCheckoutCompleteObject{PaymentStatus: "paid", Metadata: metadata})
	stripeCountPaidTrialPayPage(&StripeEventCheckoutCompleteObject{PaymentStatus: "paid"})
	requireCounts(map[string]float64{"klarna opened": 1, "klarna paid": 1})
	// its question ends later, and the page did not expire
	sweep(paid)
	requireCounts(map[string]float64{})
}

// Klarna, Cash App Pay, Amazon Pay and Link start no trial and still pay. The yes opens one page for the same plan at the same price, however often
// it is sent, and the plan paid there is the answer: charged once.
func TestStripeTrialAnswerOpensAPageForWhatIsNoCard(t *testing.T) {
	for _, kind := range []string{"klarna", "cashapp", "amazon_pay", "link"} {
		self := newStripeTrialPayPageTest(t, kind, map[string]string{stripeMetadataPriceTier: "standard"})
		question := self.trial(t).question(server.NowUtc())
		connect.AssertEqual(t, question.Reason, StripeTrialQuestionReasonNoCard)
		connect.AssertEqual(t, *question.AmountDue, SubscriptionPrice{AmountMicros: 40_000_000, Currency: "USD"})
		for range 3 {
			self.requirePage(t, self.yes(t), "1")
		}
		self.requirePages(t, 1)
		form := "&" + self.fake.payPages()[0] + "&"
		networkId := self.clientSession.ByJwt.NetworkId.String()
		for _, want := range []string{
			"mode=subscription",
			"customer=cus_nocard",
			"client_reference_id=" + networkId,
			"line_items[0][price]=price_synthetic_yearly",
			"line_items[0][quantity]=1",
			"metadata[refused_trial]=sub_nocard",
			"metadata[refused_method]=" + kind,
			"subscription_data[billing_mode][type]=classic",
			"subscription_data[metadata][refused_trial]=sub_nocard",
			"subscription_data[metadata][network_id]=" + networkId,
			"subscription_data[metadata][plan]=yearly",
			"subscription_data[metadata][price_tier]=standard",
		} {
			if !strings.Contains(form, "&"+want+"&") {
				t.Errorf("%s: the page %q lacks %s", kind, form, want)
			}
		}
		// every way to pay is there, and there are no free days
		for _, unwanted := range []string{"payment_method", "wallet_options", "trial_", "discounts", "off_session"} {
			if strings.Contains(form, unwanted) {
				t.Errorf("%s: the page %q has %s", kind, form, unwanted)
			}
		}

		// nothing of the refused trial comes back, and nothing is asked of its payment
		connect.AssertEqual(t, self.fake.status("sub_nocard"), "canceled")

		self.fake.payOnPage(1, "pm_nocard", "succeeded")
		for range 2 {
			connect.AssertEqual(t, self.yes(t).Status, StripeTrialAnswerStatusSubscribed)
		}
		self.requirePages(t, 1)
		self.requirePlans(t, 0, 4000)
		for _, invoiceId := range self.credited {
			connect.AssertEqual(t, invoiceId, "in_page1")
		}
		connect.AssertEqual(t, self.no(t).Status, StripeTrialAnswerStatusSubscribed)
		connect.AssertEqual(t, self.fake.status("sub_page1"), "active")
	}
}

// The welcome offer's price is the page's too.
func TestStripeTrialPayPageKeepsTheWelcomeOffer(t *testing.T) {
	config := model.OnboardingConfig{Enabled: true}
	config.Offer.PercentOff = 25
	config.Offer.ValidityDays = 7
	config.Offer.StripeCouponId = "synthetic_welcome"
	t.Cleanup(model.Testing_SetOnboardingConfig(&config))
	stripeCouponCache.Store("synthetic_welcome", "synthetic_welcome")
	t.Cleanup(func() { stripeCouponCache.Delete("synthetic_welcome") })

	self := newStripeTrialPayPageTest(t, "klarna", map[string]string{stripeMetadataOnboardingOffer: "1"})
	connect.AssertEqual(t, self.trial(t).question(server.NowUtc()).AmountDue.AmountMicros, int64(30_000_000))
	requireStripeTrialAnswerRefused(t, self.trial(t).answerYes(stripeExactAmount(4000, "usd"), self.clientSession), PurchaseErrorCodeQuoteExpired)
	self.requirePages(t, 0)
	self.requirePage(t, self.yes(t), "1")
	for _, want := range []string{"discounts[0][coupon]=synthetic_welcome", "subscription_data[metadata][onboarding_offer]=1"} {
		if form := self.fake.payPages()[0]; !strings.Contains(form, want) {
			t.Errorf("the page %q lacks %s", form, want)
		}
	}
	self.fake.payOnPage(1, "pm_nocard", "succeeded")
	self.requirePlans(t, 0, 3000)
}

// A payment that is started on the page and not through, whatever Stripe calls it: the
// customer is still on the page. Another yes gets the same page, and ends nothing they
// are paying. Then it goes through, once.
func TestStripeTrialPayPageWithAnUnfinishedPayment(t *testing.T) {
	for _, intentStatus := range []string{"requires_confirmation", "requires_action", "requires_payment_method", "processing"} {
		self := newStripeTrialPayPageTest(t, "klarna", nil)
		self.requirePage(t, self.yes(t), "1")
		self.fake.payOnPage(1, "pm_nocard", intentStatus)
		for range 2 {
			self.requirePage(t, self.yes(t), "1")
		}
		self.requirePages(t, 1)
		_, _, voided := self.fake.plans()
		if len(voided) != 0 || self.fake.status("sub_page1") != "incomplete" {
			t.Errorf("%s: the payment on the page was ended: %v, %s", intentStatus, voided, self.fake.status("sub_page1"))
		}

		self.fake.payOnPage(1, "pm_nocard", "succeeded")
		connect.AssertEqual(t, self.yes(t).Status, StripeTrialAnswerStatusSubscribed)
		self.requirePlans(t, 0, 4000)
		connect.AssertEqual(t, self.credited, []string{"in_page1"})
	}
}

// The page is over and its payment was never through. A yes ends that plan before it
// opens the next page, and a no ends it too: nothing can take the first payment later,
// and a late word of Stripe about it credits nothing. One that is under way is left
// alone, and nobody is asked to pay again.
func TestStripeTrialPayPageOverWithAnUnfinishedPayment(t *testing.T) {
	left := func(intentStatus string) *stripeTrialPayPageTest {
		self := newStripeTrialPayPageTest(t, "klarna", nil)
		self.requirePage(t, self.yes(t), "1")
		self.fake.payOnPage(1, "pm_nocard", intentStatus)
		connect.AssertEqual(t, stripeCheckoutCyclingExpire(context.Background(), "cs_page1"), nil)
		return self
	}
	requireEnded := func(self *stripeTrialPayPageTest) {
		t.Helper()
		_, _, voided := self.fake.plans()
		connect.AssertEqual(t, voided, []string{"in_page1"})
		connect.AssertEqual(t, self.fake.status("sub_page1"), "canceled")
	}
	for _, intentStatus := range []string{"requires_confirmation", "requires_action", "requires_payment_method", "canceled"} {
		again := left(intentStatus)
		again.requirePage(t, again.yes(t), "2")
		requireEnded(again)
		again.fake.payOnPage(2, "pm_nocard", "succeeded")
		connect.AssertEqual(t, again.yes(t).Status, StripeTrialAnswerStatusSubscribed)
		again.requirePlans(t, 0, 4000)
		connect.AssertEqual(t, again.credited, []string{"in_page2"})

		no := left(intentStatus)
		connect.AssertEqual(t, no.no(t).Status, StripeTrialAnswerStatusClosed)
		requireEnded(no)
		no.requirePages(t, 1)
		connect.AssertEqual(t, len(no.credited), 0)
	}

	// it can't be ended, so there is no second page beside it
	stuck := left("requires_confirmation")
	stuck.fake.failRoute("POST /v1/invoices/*", http.StatusInternalServerError)
	requireStripeTrialAnswerRefused(t, stuck.yes(t), PurchaseErrorCodePaymentUnknown)
	stuck.requirePages(t, 1)

	underWay := left("processing")
	requireStripeTrialAnswerRefused(t, underWay.yes(t), PurchaseErrorCodePaymentUnknown)
	requireStripeTrialAnswerRefused(t, underWay.no(t), PurchaseErrorCodePaymentUnknown)
	underWay.requirePages(t, 1)
	connect.AssertEqual(t, underWay.fake.status("sub_page1"), "incomplete")
}

// A plan bought elsewhere while the page is open: the next yes doesn't send the
// customer back to it.
func TestStripeTrialPayPageOfANetworkWithAPlan(t *testing.T) {
	self := newStripeTrialPayPageTest(t, "klarna", nil)
	self.requirePage(t, self.yes(t), "1")
	stripeTrialAnswerPlanRefusalFunc = func(clientSession *session.ClientSession, customerId string) string {
		return stripeAlreadySubscribedMessage
	}
	requireStripeTrialAnswerRefused(t, self.yes(t), PurchaseErrorCodeAlreadySubscribed)
	self.requirePages(t, 1)
}

// Stripe makes the page and its answer never comes: nothing was charged, which the
// customer is told, and the next yes finds that page. A page Stripe refuses leaves the
// question open.
func TestStripeTrialPayPageWhoseAnswerIsLost(t *testing.T) {
	self := newStripeTrialPayPageTest(t, "cashapp", nil)
	self.fake.losePageAnswers(1)
	requireStripeTrialAnswerRefused(t, self.yes(t), PurchaseErrorCodeStartFailed)
	self.requirePages(t, 1)
	self.requirePage(t, self.yes(t), "1")
	self.requirePages(t, 1)

	refused := newStripeTrialPayPageTest(t, "cashapp", nil)
	refused.fake.failRoute("POST /v1/checkout/sessions", http.StatusBadRequest)
	requireStripeTrialAnswerRefused(t, refused.yes(t), PurchaseErrorCodeStartFailed)
	refused.requirePlans(t, 0)
	refused.fake.failRoute("POST /v1/checkout/sessions", 0)
	refused.requirePage(t, refused.yes(t), "1")
}

// Two taps at the same moment get one page: both looked before there was one.
func TestStripeTrialPayPageOfTwoTaps(t *testing.T) {
	self := newStripeTrialPayPageTest(t, "amazon_pay", nil)
	results := make([]*StripeTrialAnswerResult, 2)
	looked := sync.WaitGroup{}
	looked.Add(len(results))
	refusal := stripeTrialAnswerPlanRefusalFunc
	stripeTrialAnswerPlanRefusalFunc = func(clientSession *session.ClientSession, customerId string) string {
		refused := refusal(clientSession, customerId)
		looked.Done()
		looked.Wait()
		return refused
	}
	answered := sync.WaitGroup{}
	for i := range results {
		trial := self.trial(t)
		answered.Add(1)
		go func() {
			defer answered.Done()
			results[i] = trial.answerYes(stripeExactAmount(4000, "usd"), self.clientSession)
		}()
	}
	answered.Wait()
	for _, result := range results {
		self.requirePage(t, result, "1")
	}
	self.requirePages(t, 1)
}

// A no closes the page, so that nobody pays on it afterwards, and lets the way to pay
// go. One that was paid just before stays paid, and one that can't be closed is not
// called closed.
func TestStripeTrialPayPageAfterANo(t *testing.T) {
	self := newStripeTrialPayPageTest(t, "klarna", nil)
	self.requirePage(t, self.yes(t), "1")
	connect.AssertEqual(t, self.no(t).Status, StripeTrialAnswerStatusClosed)
	connect.AssertEqual(t, self.fake.expired(), []string{"cs_page1"})
	_, detached, _ := self.fake.writes()
	connect.AssertEqual(t, detached, []string{"pm_nocard"})
	requireStripeTrialAnswerRefused(t, self.yes(t), PurchaseErrorCodeStartFailed)
	self.requirePages(t, 1)

	// the page is finished after the no looked at it
	paid := newStripeTrialPayPageTest(t, "klarna", nil)
	paid.requirePage(t, paid.yes(t), "1")
	trial := paid.trial(t)
	paid.fake.payOnPage(1, "pm_nocard", "succeeded")
	connect.AssertEqual(t, trial.answerNo(paid.clientSession).Status, StripeTrialAnswerStatusSubscribed)
	connect.AssertEqual(t, paid.fake.status("sub_page1"), "active")
	_, detached, _ = paid.fake.writes()
	connect.AssertEqual(t, len(detached), 0)

	stuck := newStripeTrialPayPageTest(t, "klarna", nil)
	stuck.requirePage(t, stuck.yes(t), "1")
	stuck.fake.failRoute("POST /v1/checkout/sessions/cs_page1/expire", http.StatusInternalServerError)
	requireStripeTrialAnswerRefused(t, stuck.no(t), PurchaseErrorCodePaymentUnknown)
	_, detached, _ = stuck.fake.writes()
	connect.AssertEqual(t, len(detached), 0)
}

// A no while a payment on the page is not through: the page is closed and the unpaid
// plan ended, so that nothing is taken later.
func TestStripeTrialPayPageAfterANoWithAnUnfinishedPayment(t *testing.T) {
	self := newStripeTrialPayPageTest(t, "klarna", nil)
	self.requirePage(t, self.yes(t), "1")
	self.fake.payOnPage(1, "pm_nocard", "requires_action")
	connect.AssertEqual(t, self.no(t).Status, StripeTrialAnswerStatusClosed)
	connect.AssertEqual(t, self.fake.expired(), []string{"cs_page1"})
	_, _, voided := self.fake.plans()
	connect.AssertEqual(t, voided, []string{"in_page1"})
	connect.AssertEqual(t, self.fake.status("sub_page1"), "canceled")
	self.requirePlans(t, 0)
}

// A page nobody paid on is closed with its question, a day after the refusal, and at
// once when the network's card plan is credited, so that it can't start a second plan.
// After a page that ended unpaid the next yes opens a new one.
func TestStripeTrialPayPageDoesNotOutliveItsQuestion(t *testing.T) {
	ctx := context.Background()
	self := newStripeTrialPayPageTest(t, "klarna", nil)
	self.requirePage(t, self.yes(t), "1")
	canceledAt := time.Unix(self.trial(t).sub.CanceledAt, 0)
	_, err := stripeSweepTrialQuestions(ctx, canceledAt.Add(23*time.Hour), 100)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, len(self.fake.expired()), 0)
	_, err = stripeSweepTrialQuestions(ctx, canceledAt.Add(25*time.Hour), 100)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, self.fake.expired(), []string{"cs_page1"})

	bought := newStripeTrialPayPageTest(t, "klarna", nil)
	bought.requirePage(t, bought.yes(t), "1")
	stripeCloseProCheckouts(ctx, bought.clientSession.ByJwt.NetworkId, server.NowUtc().Add(time.Second))
	connect.AssertEqual(t, bought.fake.expired(), []string{"cs_page1"})
	bought.requirePage(t, bought.yes(t), "2")
	bought.requirePages(t, 2)
}
