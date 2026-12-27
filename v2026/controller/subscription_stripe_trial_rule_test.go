package controller

// One free trial per card and per account (subscription_stripe_trial_rule.go), without a database:
// Checkout trials judged against the synthetic Stripe of
// subscription_stripe_card_check_fake_test.go. No request leaves the machine, and
// the cards are made up.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A yearly trial of a new network and customer that Checkout started on the card
// with the fingerprint, $40 a year: the subscription as the check reads it.
func addStripeTrialRuleTrial(t testing.TB, fake *stripeCardCheckFake, name string, fingerprint string, metadata map[string]string) *stripe.Subscription {
	t.Helper()
	now := server.NowUtc()
	trialEnd := now.Add(StripeSubscriptionTrialDays * 24 * time.Hour)
	all := map[string]string{stripeMetadataPlan: model.PlanYearly}
	for key, value := range metadata {
		all[key] = value
	}
	fake.addCard("pm_"+name, "cus_"+name, "pass")
	if fingerprint != "" {
		fake.setCardFingerprint("pm_"+name, fingerprint)
	}
	fake.addSubscription("sub_"+name, "cus_"+name, server.NewId(), "trialing", all, "pm_"+name, "in_"+name, now.Add(-time.Minute), trialEnd)
	fake.setSubscriptionItem("sub_"+name, "si_"+name, "price_synthetic_yearly", 4000, "usd")
	fake.addInvoice("in_"+name, "sub_"+name, 0, now.Add(-time.Minute), trialEnd)
	return readStripeTrialRuleTrial(t, name)
}

func readStripeTrialRuleTrial(t testing.TB, name string) *stripe.Subscription {
	t.Helper()
	sub, err := stripeSubscriptionForInvoice(context.Background(), "in_"+name)
	connect.AssertEqual(t, err, nil)
	return sub
}

// Judges the trial as its paid $0 invoice does.
func judgeStripeTrialRuleTrial(t testing.TB, sub *stripe.Subscription) stripeTrialCardDecision {
	t.Helper()
	invoice := &StripeEventInvoiceObject{Id: "in_" + strings.TrimPrefix(sub.ID, "sub_"), BillingReason: stripeInvoiceBillingReasonSubscriptionCreate}
	decision, err := stripeInvoiceTrialCardGate(sub, invoice, server.NowUtc(), false, func() bool { return false })
	if err != nil {
		t.Errorf("%s: %s", sub.ID, err)
	}
	return decision
}

// How the counts of the rule for Checkout moved since the last call.
func stripeTrialRuleCounts() func() map[string]float64 {
	read := func() map[string]float64 {
		counts := map[string]float64{}
		for _, result := range stripeTrialRuleResults {
			counts[result] = testutil.ToFloat64(stripeTrialRuleTotal.WithLabelValues(stripeCardCheckFlowCheckout, result))
		}
		return counts
	}
	before := read()
	return func() map[string]float64 {
		after := read()
		moved := map[string]float64{}
		for result, count := range after {
			if count != before[result] {
				moved[result] = count - before[result]
			}
		}
		before = after
		return moved
	}
}

// A card's first trial starts. The same card on a second account, entered again and
// so with another id at Stripe, starts none: nothing is asked of its bank, the trial
// is canceled, and the card stays for the answer. Another card starts one.
func TestStripeCardStartsOneFreeTrialOverAllAccounts(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	notes := installStripeTrialRuleMemory(t)
	counts := stripeTrialRuleCounts()

	first := addStripeTrialRuleTrial(t, fake, "first", "SyntheticCardA", nil)
	connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, first), stripeTrialCardCredit)
	connect.AssertEqual(t, fake.metadata("sub_first")[stripeMetadataTrialCard], stripeTrialCardFirst)
	connect.AssertEqual(t, counts(), map[string]float64{stripeTrialRuleFirst: 1})

	second := addStripeTrialRuleTrial(t, fake, "second", "SyntheticCardA", nil)
	connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, second), stripeTrialCardRefused)
	connect.AssertEqual(t, fake.metadata("sub_second")[stripeMetadataCardCheck], stripeCardCheckTrialUsed)
	connect.AssertEqual(t, fake.status("sub_second"), "canceled")
	connect.AssertEqual(t, fake.defaultPaymentMethod("sub_second"), "pm_second")
	connect.AssertEqual(t, counts(), map[string]float64{stripeTrialRuleUsed: 1})
	forms, _ := fake.authorizations()
	connect.AssertEqual(t, len(forms), 1)
	_, detached, canceled := fake.writes()
	connect.AssertEqual(t, len(detached), 0)
	connect.AssertEqual(t, canceled, []string{"sub_second"})
	connect.AssertEqual(t, len(notes.subscriptionIds), 1)

	// its paid invoice again: refused again, and nothing else happens
	connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, readStripeTrialRuleTrial(t, "second")), stripeTrialCardRefused)
	_, _, canceled = fake.writes()
	connect.AssertEqual(t, len(canceled), 1)

	other := addStripeTrialRuleTrial(t, fake, "other", "SyntheticCardB", nil)
	connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, other), stripeTrialCardCredit)
	connect.AssertEqual(t, fake.status("sub_first"), "trialing")
}

// Two accounts start a trial with one card at the same moment. Both banks approve
// before either trial is decided, and Stripe's search finds neither charge: still
// one of them starts, and the other is asked.
func TestStripeTwoTrialsOfOneCardAtOnceStartOne(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	installStripeTrialRuleMemory(t)
	fake.setSearchDelay(time.Hour)
	approving := sync.WaitGroup{}
	approving.Add(2)
	fake.holdAuthorization = func(idempotencyKey string) {
		approving.Done()
		approving.Wait()
	}
	names := []string{"atonce1", "atonce2"}
	decisions := make([]stripeTrialCardDecision, len(names))
	judged := sync.WaitGroup{}
	for i, name := range names {
		sub := addStripeTrialRuleTrial(t, fake, name, "SyntheticCardA", nil)
		judged.Add(1)
		go func() {
			defer judged.Done()
			decisions[i] = judgeStripeTrialRuleTrial(t, sub)
		}()
	}
	judged.Wait()
	slices.Sort(decisions)
	connect.AssertEqual(t, decisions, []stripeTrialCardDecision{stripeTrialCardCredit, stripeTrialCardRefused})
	_, _, canceled := fake.writes()
	connect.AssertEqual(t, len(canceled), 1)
	started, refused := "sub_atonce1", canceled[0]
	if refused == started {
		started = "sub_atonce2"
	}
	connect.AssertEqual(t, fake.metadata(started)[stripeMetadataTrialCard], stripeTrialCardFirst)
	connect.AssertEqual(t, fake.metadata(refused)[stripeMetadataCardCheck], stripeCardCheckTrialUsed)
}

// An account's first trial starts. Its second one, on another card, starts none, also
// when Stripe's search is behind and when the card names nothing to compare: no bank
// is asked once the search knows, and the customer is asked about the account.
func TestStripeAccountStartsOneFreeTrialWhateverTheCard(t *testing.T) {
	for name, entry := range map[string]struct {
		searchDelay       time.Duration
		fingerprint       string
		authorizedForThis int
	}{
		"found by the search":       {0, "SyntheticCardB", 0},
		"the search is behind":      {time.Hour, "SyntheticCardB", 1},
		"no card to compare":        {0, "", 0},
		"the same card once more":   {0, "SyntheticCardA", 0},
		"no card, the search waits": {time.Hour, "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newStripeCardCheckFake(t)
			installStripeTrialRuleMemory(t)
			fake.setSearchDelay(entry.searchDelay)
			account := map[string]string{stripeMetadataNetworkId: server.NewId().String()}
			first := addStripeTrialRuleTrial(t, fake, "first", "SyntheticCardA", account)
			connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, first), stripeTrialCardCredit)
			counts := stripeTrialRuleCounts()
			second := addStripeTrialRuleTrial(t, fake, "second", entry.fingerprint, account)
			connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, second), stripeTrialCardRefused)
			connect.AssertEqual(t, fake.metadata("sub_second")[stripeMetadataCardCheck], stripeCardCheckAccountTrialUsed)
			connect.AssertEqual(t, fake.status("sub_second"), "canceled")
			connect.AssertEqual(t, counts(), map[string]float64{stripeTrialRuleAccountUsed: 1})
			forms, _ := fake.authorizations()
			connect.AssertEqual(t, len(forms), 1+entry.authorizedForThis)

			other := addStripeTrialRuleTrial(t, fake, "other", "SyntheticCardC", nil)
			connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, other), stripeTrialCardCredit)
		})
	}
}

// One account finishes two purchases of the trial at the same moment, with two
// cards: one trial starts.
func TestStripeTwoTrialsOfOneAccountAtOnceStartOne(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	installStripeTrialRuleMemory(t)
	fake.setSearchDelay(time.Hour)
	approving := sync.WaitGroup{}
	approving.Add(2)
	fake.holdAuthorization = func(idempotencyKey string) {
		approving.Done()
		approving.Wait()
	}
	account := map[string]string{stripeMetadataNetworkId: server.NewId().String()}
	names, fingerprints := []string{"atonce1", "atonce2"}, []string{"SyntheticCardA", "SyntheticCardB"}
	decisions := make([]stripeTrialCardDecision, len(names))
	judged := sync.WaitGroup{}
	for i, name := range names {
		sub := addStripeTrialRuleTrial(t, fake, name, fingerprints[i], account)
		judged.Add(1)
		go func() {
			defer judged.Done()
			decisions[i] = judgeStripeTrialRuleTrial(t, sub)
		}()
	}
	judged.Wait()
	slices.Sort(decisions)
	connect.AssertEqual(t, decisions, []stripeTrialCardDecision{stripeTrialCardCredit, stripeTrialCardRefused})
	_, _, canceled := fake.writes()
	connect.AssertEqual(t, len(canceled), 1)
	connect.AssertEqual(t, fake.metadata(canceled[0])[stripeMetadataCardCheck], stripeCardCheckAccountTrialUsed)
}

// Stripe's search is behind, by up to an hour as Stripe says: the list of the last
// hour's charges has the earlier trial.
func TestStripeEarlierTrialIsFoundWhileTheSearchIsBehind(t *testing.T) {
	for name, prepare := range map[string]func(fake *stripeCardCheckFake){
		"behind": func(fake *stripeCardCheckFake) { fake.setSearchDelay(time.Hour) },
		"down": func(fake *stripeCardCheckFake) {
			fake.failRoute("GET /v1/charges/search", http.StatusServiceUnavailable)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newStripeCardCheckFake(t)
			installStripeTrialRuleMemory(t)
			prepare(fake)
			addStripeTrialRuleTrial(t, fake, "earlier", "SyntheticCardA", map[string]string{stripeMetadataTrialCard: stripeTrialCardFirst})
			fake.addTrialCheckCharge("SyntheticCardA", "sub_earlier", server.NowUtc().Add(-10*time.Minute))
			later := addStripeTrialRuleTrial(t, fake, "later", "SyntheticCardA", nil)
			connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, later), stripeTrialCardRefused)
		})
	}
}

// Stripe cannot say whether the card had a trial: the trial starts, rather a second
// one than a customer refused on a guess, and it is counted.
func TestStripeTrialStartsWhenStripeCannotSay(t *testing.T) {
	for name, routes := range map[string][]string{
		"no search and no list": {"GET /v1/charges/search", "GET /v1/charges"},
		"no earlier trial read": {"GET /v1/subscriptions/sub_earlier"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newStripeCardCheckFake(t)
			installStripeTrialRuleMemory(t)
			addStripeTrialRuleTrial(t, fake, "earlier", "SyntheticCardA", map[string]string{stripeMetadataTrialCard: stripeTrialCardFirst})
			fake.addTrialCheckCharge("SyntheticCardA", "sub_earlier", server.NowUtc().Add(-10*time.Minute))
			later := addStripeTrialRuleTrial(t, fake, "later", "SyntheticCardA", nil)
			for _, route := range routes {
				fake.failRoute(route, http.StatusInternalServerError)
			}
			counts := stripeTrialRuleCounts()
			connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, later), stripeTrialCardCredit)
			connect.AssertEqual(t, fake.status("sub_later"), "trialing")
			connect.AssertEqual(t, counts(), map[string]float64{stripeTrialRuleLookupFailed: 2})
		})
	}
}

// The turn can't be taken: the trial is decided without it, and counted.
func TestStripeTrialIsDecidedWithoutItsTurn(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	installStripeTrialRuleMemory(t)
	stripeTakeTrialTurnFunc = func(ctx context.Context, settings *stripeTrialRuleSettings) (func(), error) {
		return nil, errors.New("synthetic failure")
	}
	counts := stripeTrialRuleCounts()
	first := addStripeTrialRuleTrial(t, fake, "first", "SyntheticCardA", nil)
	connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, first), stripeTrialCardCredit)
	connect.AssertEqual(t, counts(), map[string]float64{stripeTrialRuleTurnFailed: 1, stripeTrialRuleFirst: 1})
	second := addStripeTrialRuleTrial(t, fake, "second", "SyntheticCardA", nil)
	connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, second), stripeTrialCardRefused)
}

// A card plan that waits for days already paid for looks like a trial at Stripe. It
// is none: whatever its card had before, it is neither looked up nor refused.
func TestStripePlanWaitingForPaidDaysIsNoTrialOfItsCard(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	installStripeTrialRuleMemory(t)
	addStripeTrialRuleTrial(t, fake, "earlier", "SyntheticCardA", map[string]string{stripeMetadataTrialCard: stripeTrialCardFirst})
	fake.addTrialCheckCharge("SyntheticCardA", "sub_earlier", server.NowUtc().Add(-48*time.Hour))
	waiting := addStripeTrialRuleTrial(t, fake, "waiting", "SyntheticCardA", nil)
	waiting.Metadata[stripeMetadataPaidAhead] = stripePaidAheadValue(waiting.TrialEnd, "in_paid")
	connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, waiting), stripeTrialCardCredit)
	connect.AssertEqual(t, fake.requestCount("GET /v1/charges"), 0)
	connect.AssertEqual(t, fake.status("sub_waiting"), "trialing")
}

// What does not stop a trial: a check of the card for a trial that never started, a
// declined check, another purpose, and a payment method with no card to compare.
func TestStripeTrialStartsWhenNoEarlierOneDid(t *testing.T) {
	now := server.NowUtc()
	for name, prepare := range map[string]func(fake *stripeCardCheckFake) string{
		"refused for its card": func(fake *stripeCardCheckFake) string {
			addStripeTrialRuleTrial(t, fake, "earlier", "SyntheticCardA", map[string]string{stripeMetadataCardCheck: stripeCardCheckDeclined})
			return "SyntheticCardA"
		},
		"a sheet left before its attach": func(fake *stripeCardCheckFake) string {
			addStripeTrialRuleTrial(t, fake, "earlier", "SyntheticCardA", map[string]string{stripeMetadataPaymentSheet: stripePaymentSheetPending})
			return "SyntheticCardA"
		},
		"a stamped sheet replaced before its attach": func(fake *stripeCardCheckFake) string {
			addStripeTrialRuleTrial(t, fake, "earlier", "SyntheticCardA", map[string]string{stripeMetadataPaymentSheet: stripePaymentSheetPending, stripeMetadataTrialCard: stripeTrialCardFirst})
			fake.setSubscriptionField("sub_earlier", "status", "canceled")
			return "SyntheticCardA"
		},
		"a subscription Stripe does not know": func(fake *stripeCardCheckFake) string {
			return "SyntheticCardA"
		},
		"no card to compare": func(fake *stripeCardCheckFake) string {
			addStripeTrialRuleTrial(t, fake, "earlier", "", map[string]string{stripeMetadataTrialCard: stripeTrialCardFirst})
			return ""
		},
		"a fingerprint that is none": func(fake *stripeCardCheckFake) string {
			addStripeTrialRuleTrial(t, fake, "earlier", `x" OR status:"succeeded`, map[string]string{stripeMetadataTrialCard: stripeTrialCardFirst})
			return `x" OR status:"succeeded`
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newStripeCardCheckFake(t)
			installStripeTrialRuleMemory(t)
			fingerprint := prepare(fake)
			fake.addTrialCheckCharge(fingerprint, "sub_earlier", now.Add(-24*time.Hour))
			later := addStripeTrialRuleTrial(t, fake, "later", fingerprint, nil)
			connect.AssertEqual(t, judgeStripeTrialRuleTrial(t, later), stripeTrialCardCredit)
			connect.AssertEqual(t, fake.status("sub_later"), "trialing")
		})
	}
}

// Which earlier trials count: an attached sheet, one that is being attached, a
// Checkout trial with the rule's stamp or old enough to have started before the rule
// was there, and a trial that was canceled since.
func TestStripeEarlierTrialStarted(t *testing.T) {
	now := server.NowUtc()
	rule := &stripeTrialRule{settings: defaultStripeTrialRuleSettings(), now: now}
	old, fresh := now.Add(-time.Hour), now.Add(-time.Second)
	for name, entry := range map[string]struct {
		status    stripe.SubscriptionStatus
		metadata  map[string]string
		checkTime time.Time
		want      bool
	}{
		"attached":                      {stripe.SubscriptionStatusTrialing, map[string]string{"payment_sheet": "attached"}, fresh, true},
		"attached and canceled":         {stripe.SubscriptionStatusCanceled, map[string]string{"payment_sheet": "attached"}, old, true},
		"being attached":                {stripe.SubscriptionStatusTrialing, map[string]string{"payment_sheet": "pending", "trial_card": "first"}, fresh, true},
		"pending":                       {stripe.SubscriptionStatusTrialing, map[string]string{"payment_sheet": "pending"}, old, false},
		"replaced":                      {stripe.SubscriptionStatusCanceled, map[string]string{"payment_sheet": "pending", "trial_card": "first"}, old, false},
		"checkout":                      {stripe.SubscriptionStatusTrialing, map[string]string{"trial_card": "first"}, fresh, true},
		"checkout, paid since":          {stripe.SubscriptionStatusActive, map[string]string{"trial_card": "first"}, old, true},
		"checkout before the rule":      {stripe.SubscriptionStatusCanceled, nil, old, true},
		"checkout waiting for its turn": {stripe.SubscriptionStatusTrialing, nil, fresh, false},
		"asked":                         {stripe.SubscriptionStatusCanceled, map[string]string{"card_check": "trial_used"}, old, false},
		"asked about the account":       {stripe.SubscriptionStatusCanceled, map[string]string{"card_check": "account_trial_used"}, old, false},
		"declined":                      {stripe.SubscriptionStatusCanceled, map[string]string{"card_check": "declined"}, old, false},
	} {
		if got := rule.started(&stripe.Subscription{Status: entry.status, Metadata: entry.metadata}, entry.checkTime); got != entry.want {
			t.Errorf("%s: started = %t, want %t", name, got, entry.want)
		}
	}
	connect.AssertEqual(t, rule.started(nil, old), false)
}

// A search that fails says nothing of the card it asked for, neither in the error
// nor in what is logged: the lost connection's error has the whole address, and
// Stripe quotes a query it refuses.
func TestAFailedTrialSearchSaysNothingOfTheCard(t *testing.T) {
	const fingerprint = "SyntheticPrint01"
	for _, text := range []string{
		`Get "http://127.0.0.1:1/v1/charges/search?limit=100&query=payment_method_details.card.fingerprint%3A%22` + fingerprint + `%22+AND+metadata%5B%22purpose%22%5D%3A%22trial_card_check%22": EOF`,
		`We were unable to parse payment_method_details.card.fingerprint:"` + fingerprint + `" AND status`,
		`{"message":"We were unable to parse payment_method_details.card.fingerprint:\"` + fingerprint + `\" AND status"}`,
		`fingerprint:'` + fingerprint + `'`,
	} {
		quiet := stripeQuietText(text)
		if strings.Contains(quiet, fingerprint) {
			t.Errorf("%q still names the card", quiet)
		}
		if !strings.Contains(quiet, "fingerprint") {
			t.Errorf("%q does not say what failed", quiet)
		}
	}
	card := &stripe.PaymentMethod{ID: "pm_synthetic", Type: stripe.PaymentMethodTypeCard, Card: &stripe.PaymentMethodCard{Fingerprint: fingerprint}}
	sub := &stripe.Subscription{ID: "sub_synthetic", Metadata: map[string]string{}}
	search := func(t testing.TB) (err error, log string) {
		log = captureStripeErrorTextTestLog(t, func() {
			rule := newStripeTrialRule(sub, card, stripeCardCheckFlowCheckout)
			connect.AssertEqual(t, rule.fingerprint, fingerprint)
			connect.AssertEqual(t, rule.usedBefore(), "")
			_, err = rule.search(context.Background(), `payment_method_details.card.fingerprint:"`+fingerprint+`"`)
		})
		return
	}
	for name, install := range map[string]func(t testing.TB){
		"refused": func(t testing.TB) {
			installStripeErrorTextTestApi(t, http.StatusBadRequest, fmt.Sprintf(
				`{"error": {"type": "invalid_request_error", "param": "query", "message": "We were unable to parse payment_method_details.card.fingerprint:\"%s\""}}`, fingerprint,
			))
		},
		"no connection": func(t testing.TB) {
			installStripeErrorTextTestApi(t, http.StatusOK, "")
			stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
				URL:               stripe.String("http://127.0.0.1:1"),
				MaxNetworkRetries: stripe.Int64(0),
			}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			install(t)
			err, log := search(t)
			if err == nil {
				t.Fatal("the search did not fail")
			}
			if strings.Contains(err.Error(), fingerprint) || strings.Contains(log, fingerprint) {
				t.Fatalf("the card is named: %s\n%s", err, log)
			}
			if !strings.Contains(log, "[stripe]trial rule: could not look up what trials") {
				t.Fatalf("the failure is not logged: %s", log)
			}
		})
	}
}
