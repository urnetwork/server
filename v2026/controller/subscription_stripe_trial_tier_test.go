package controller

// Hermetic tests (no database) of the trial's price tier fixed at trial start
// (subscription_stripe_trial_tier.go): what a trial's card decides, that
// Checkout's trial is priced at its card's tier before it is credited, that
// the trial reminder states the price the subscription charges when the
// reminder is sent, and when a moved price needs a notice. Stripe is the fake
// api of subscription_stripe_card_check_fake_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The standard tier's yearly price id, as StripePriceIdForTier finds it,
// without stripe.yml.
func stripeTrialTierTestPrices(t testing.TB) {
	stripeTierPriceCache.Store(model.PriceTierStandard+"/"+model.PlanYearly, "price_standard_yearly")
	stripeTierPriceCache.Store(priceTierTestRegional+"/"+model.PlanYearly, "price_regional_yearly")
	t.Cleanup(func() {
		stripeTierPriceCache.Delete(model.PriceTierStandard + "/" + model.PlanYearly)
		stripeTierPriceCache.Delete(priceTierTestRegional + "/" + model.PlanYearly)
	})
}

func stripeTrialTierTestCard(id string, country string) *stripe.PaymentMethod {
	return &stripe.PaymentMethod{ID: id, Type: stripe.PaymentMethodTypeCard, Card: &stripe.PaymentMethodCard{Country: country}}
}

// What each card decides, for a trial priced regional (US, CA, DE and GB are
// standard-tier countries in these tests).
func TestDecideStripeTrialTier(t *testing.T) {
	priceTierTestTiers(t)
	regional := map[string]string{
		stripeMetadataPlan:              model.PlanYearly,
		stripeMetadataPriceTier:         priceTierTestRegional,
		stripeMetadataPriceTierEvidence: `{"tier":"regional","source":"signals","signals":["ip:regional"]}`,
	}
	locked := func(card string) map[string]string {
		metadata := map[string]string{}
		for key, value := range regional {
			metadata[key] = value
		}
		metadata[stripeMetadataPriceTierLock] = card
		return metadata
	}

	// a regional card at the trial's start: the regional price, locked
	decision := decideStripeTrialTier(regional, stripeTrialTierTestCard("pm_in", "IN"), true)
	if decision.Move || decision.Lock != "pm_in" || decision.Tier == nil || decision.Tier.Name != priceTierTestRegional || decision.MovedAfterLock {
		t.Fatalf("a regional card: %+v", decision)
	}
	// a card from a standard-tier country at the start: the standard price up
	// front, locked, before the trial starts
	decision = decideStripeTrialTier(regional, stripeTrialTierTestCard("pm_us", "US"), true)
	if !decision.Move || decision.Lock != "pm_us" || decision.Tier.Name != model.PriceTierStandard || decision.MovedAfterLock {
		t.Fatalf("a mismatched card: %+v", decision)
	}
	// locked to the card: nothing moves, whatever else changed
	if decision := decideStripeTrialTier(locked("pm_in"), stripeTrialTierTestCard("pm_in", "IN"), false); decision.Move || decision.Lock != "" {
		t.Fatalf("a locked trial with its card: %+v", decision)
	}
	// a new card from a standard-tier country mid-trial: moves, and is told
	decision = decideStripeTrialTier(locked("pm_in"), stripeTrialTierTestCard("pm_us", "US"), false)
	if !decision.Move || decision.Lock != "pm_us" || decision.Tier.Name != model.PriceTierStandard || !decision.MovedAfterLock {
		t.Fatalf("a new card in another country: %+v", decision)
	}
	// a new card in a regional country: no move, the lock follows the card
	decision = decideStripeTrialTier(locked("pm_in"), stripeTrialTierTestCard("pm_br", "BR"), false)
	if decision.Move || decision.Lock != "pm_br" || decision.MovedAfterLock {
		t.Fatalf("a new regional card: %+v", decision)
	}
	// a trial that started before the lock: locked as it is, never moved
	decision = decideStripeTrialTier(regional, stripeTrialTierTestCard("pm_us", "US"), false)
	if decision.Move || decision.Lock != "pm_us" {
		t.Fatalf("a trial from before the lock: %+v", decision)
	}
	// a card with no country, or none at all
	if decision := decideStripeTrialTier(regional, stripeTrialTierTestCard("pm_none", ""), true); decision.Move || decision.Lock != "pm_none" {
		t.Fatalf("a card with no country: %+v", decision)
	}
	if decision := decideStripeTrialTier(regional, nil, true); decision.Move || decision.Lock != "" {
		t.Fatalf("no card: %+v", decision)
	}
	// the billing address wins over the issuing country
	addressed := stripeTrialTierTestCard("pm_addressed", "IN")
	addressed.BillingDetails = &stripe.PaymentMethodBillingDetails{Address: &stripe.Address{Country: "GB"}}
	if decision := decideStripeTrialTier(regional, addressed, true); !decision.Move || decision.Tier.Name != model.PriceTierStandard {
		t.Fatalf("a card billed in a standard-tier country: %+v", decision)
	}
}

// A Checkout trial is priced at its card's tier before it is credited: a card
// from a standard-tier country moves a regional trial's item to the standard
// price and locks it; a regional card writes nothing. Before the lock, the
// card's country never priced a Checkout trial, and the payment sheet's could
// move at any webhook during the trial.
func TestStripeCheckoutTrialPricedByItsCardBeforeCredit(t *testing.T) {
	priceTierTestTiers(t)
	stripeTrialTierTestPrices(t)
	fake := newStripeCardCheckFake(t)
	ctx := context.Background()
	now := server.NowUtc()
	trialEnd := now.Add(StripeSubscriptionTrialDays * 24 * time.Hour)
	// each of another account, because an account starts one free trial
	add := func(name string, country string) *stripe.Subscription {
		t.Helper()
		fake.addCard("pm_"+name, "cus_"+name, "pass")
		fake.setCardCountry("pm_"+name, country)
		fake.addSubscription("sub_"+name, "cus_"+name, server.NewId(), "trialing", map[string]string{"plan": "yearly", "price_tier": priceTierTestRegional}, "pm_"+name, "in_"+name, now.Add(-time.Minute), trialEnd)
		fake.setSubscriptionItem("sub_"+name, "si_"+name, "price_regional_yearly", 400, "usd")
		fake.addInvoice("in_"+name, "sub_"+name, 0, now.Add(-time.Minute), trialEnd)
		sub, err := stripeSubscriptionForInvoice(ctx, "in_"+name)
		if err != nil || sub == nil {
			t.Fatalf("%s: subscription %v, err %v", name, sub, err)
		}
		return sub
	}
	gate := func(sub *stripe.Subscription) stripeTrialCardDecision {
		t.Helper()
		invoice := &StripeEventInvoiceObject{Id: "in_" + strings.TrimPrefix(sub.ID, "sub_"), Total: 0, BillingReason: stripeInvoiceBillingReasonSubscriptionCreate}
		decision, err := stripeInvoiceTrialCardGate(sub, invoice, now, false, func() bool { return false })
		if err != nil {
			t.Fatalf("%s: %v", sub.ID, err)
		}
		return decision
	}

	// a card from a standard-tier country: the standard price before the credit
	us := add("standardcard", "US")
	if decision := gate(us); decision != stripeTrialCardCredit {
		t.Fatalf("decision %d, want credit", decision)
	}
	// what was written for a price, without the stamps of the trials let start
	priceUpdates := func(started ...string) []string {
		t.Helper()
		updates, _, _ := fake.writes()
		got, others := splitStripeFirstTrials(updates)
		if !slices.Equal(got, started) {
			t.Fatalf("let start %v, want %v", got, started)
		}
		return others
	}
	updates := priceUpdates("sub_standardcard")
	if len(updates) != 1 || !strings.HasPrefix(updates[0], "sub_standardcard ") ||
		!strings.Contains(updates[0], "items[0][price]=price_standard_yearly") ||
		!strings.Contains(updates[0], "items[0][id]=si_standardcard") ||
		!strings.Contains(updates[0], "proration_behavior=none") ||
		!strings.Contains(updates[0], "metadata[price_tier]=standard") ||
		!strings.Contains(updates[0], "metadata[price_tier_lock]=pm_standardcard") {
		t.Fatalf("updates = %v, want the standard price locked before the credit", updates)
	}
	if fake.metadata("sub_standardcard")["price_tier_lock"] != "pm_standardcard" {
		t.Fatalf("lock at stripe: %v", fake.metadata("sub_standardcard"))
	}

	// a regional card keeps the regional price, and writes nothing for it
	regional := add("regionalcard", "IN")
	if decision := gate(regional); decision != stripeTrialCardCredit {
		t.Fatalf("decision %d, want credit", decision)
	}
	if updates := priceUpdates("sub_standardcard", "sub_regionalcard"); len(updates) != 1 {
		t.Fatalf("a regional card wrote %v", updates)
	}
	// a dry run prices nothing
	dry := add("drycard", "US")
	invoice := &StripeEventInvoiceObject{Id: "in_drycard", Total: 0, BillingReason: stripeInvoiceBillingReasonSubscriptionCreate}
	if decision, err := stripeInvoiceTrialCardGate(dry, invoice, now, true, func() bool { return false }); err != nil || decision != stripeTrialCardCredit {
		t.Fatalf("dry run: %d %v", decision, err)
	}
	if updates := priceUpdates("sub_standardcard", "sub_regionalcard"); len(updates) != 1 {
		t.Fatalf("a dry run wrote %v", updates)
	}
}

// The first charge a trialing subscription makes: the item's price, or the
// welcome offer's first year.
func TestStripeTrialFirstCharge(t *testing.T) {
	restore := model.Testing_SetOnboardingConfig(&model.OnboardingConfig{Offer: model.OnboardingOfferConfig{PercentOff: 25, ValidityDays: 7}})
	t.Cleanup(restore)
	sub := &stripe.Subscription{
		Metadata: map[string]string{},
		Items: &stripe.SubscriptionItemList{Data: []*stripe.SubscriptionItem{{
			Price: &stripe.Price{UnitAmount: 3999, Currency: stripe.CurrencyUSD},
		}}},
	}
	if got := stripeTrialFirstChargeText(sub); got != "$39.99" {
		t.Fatalf("first charge = %q", got)
	}
	sub.Metadata[stripeMetadataOnboardingOffer] = "1"
	if got := stripeTrialFirstChargeText(sub); got != "$29.99" {
		t.Fatalf("the welcome offer's first charge = %q", got)
	}
	if got := stripeTrialFirstChargeText(&stripe.Subscription{}); got != "" {
		t.Fatalf("no price = %q", got)
	}
}

// A card changed mid-trial moved the price: the reminder, read when it is
// sent, names the new price, not the one it was queued with. A trial that
// will not charge gives the reminder up.
func TestTrialEndingReminderNamesTheMovedPrice(t *testing.T) {
	fake := newStripeCardCheckFake(t)
	now := server.NowUtc()
	trialEnd := now.Add(3 * 24 * time.Hour).Truncate(time.Second)
	networkId := server.NewId()
	fake.addSubscription("sub_moved", "cus_moved", networkId, "trialing", map[string]string{"plan": "yearly"}, "", "in_moved", now.Add(-11*24*time.Hour), trialEnd)
	fake.setSubscriptionItem("sub_moved", "si_moved", "price_regional_yearly", 400, "usd")

	// queued with the regional price
	template := &TrialEndingTemplate{EndTime: trialEnd, Store: model.OnboardingStoreStripe, SubscriptionId: "sub_moved", Price: &TrialPrice{Amount: 400, Currency: "usd", Interval: "year"}}
	// a new card moved it to the standard price before the reminder went out
	fake.setSubscriptionItem("sub_moved", "si_moved", "price_standard_yearly", 3999, "usd")
	if err := template.LoadAccountMessage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if template.Price == nil || template.Price.Amount != 3999 || template.Price.Currency != "usd" || !strings.Contains(template.ChargeLine(), "we charge your card $39.99 a year.") {
		t.Fatalf("reminder = %+v / %q, want the new price", template.Price, template.ChargeLine())
	}
	_, _, text, err := RenderEmailTemplate(template)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "$39.99") || strings.Contains(text, "the price you saw") {
		t.Fatalf("reminder text:\n%s", text)
	}

	// canceled since: no charge is coming, so no reminder
	fake.setSubscriptionField("sub_moved", "cancel_at_period_end", true)
	if err := template.LoadAccountMessage(context.Background()); !errors.Is(err, errAccountMessageWithdrawn) {
		t.Fatalf("a trial set to cancel: %v, want withdrawn", err)
	}
	// a store trial reads nothing
	store := &TrialEndingTemplate{EndTime: trialEnd, Store: model.OnboardingStoreApple}
	if err := store.LoadAccountMessage(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(store.ChargeLine(), "$€£") {
		t.Fatalf("a store trial quotes a price: %s", store.ChargeLine())
	}
}

// A moved trial's notice is due only when its reminder went out before the
// move; the notice states the new price and the date.
func TestStripeTrialPriceChangedNotice(t *testing.T) {
	sent := server.NowUtc()
	if stripeTrialPriceChangedNoticeDue(nil) {
		t.Fatalf("no reminder yet: it will state the new price")
	}
	if stripeTrialPriceChangedNoticeDue(&model.AccountMessage{}) {
		t.Fatalf("a reminder waiting in the outbox reads the price when it is sent")
	}
	if !stripeTrialPriceChangedNoticeDue(&model.AccountMessage{SentTime: &sent}) {
		t.Fatalf("a reminder sent before the move needs the notice")
	}
	subject, html, text, err := RenderEmailTemplate(&TrialPriceChangedTemplate{EndTime: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC), Price: "$39.99"})
	if err != nil {
		t.Fatal(err)
	}
	if subject != "Your UR Pro price after the trial is $39.99" {
		t.Fatalf("subject %q", subject)
	}
	for _, want := range []string{"December 14, 2026", "$39.99", "https://ur.io/app/subscription"} {
		if !strings.Contains(text, want) || !strings.Contains(html, want) {
			t.Fatalf("the notice lacks %q:\n%s", want, text)
		}
	}
}

// The root cause of the reminder's promise: a Stripe trial's reminder said
// "the price you saw when you started the trial" whatever the trial charged.
// Decoded as the outbox stores it, a reminder with its price states it.
func TestTrialEndingReminderStatesTheStripePrice(t *testing.T) {
	stored := `{"EndTime":"2026-12-14T09:00:00Z","Store":"stripe","SubscriptionId":"sub_stated","Price":{"amount":3999,"currency":"usd","interval":"year"}}`
	template, err := decodeAccountMessageTemplate("trial_ending", stored)
	if err != nil {
		t.Fatal(err)
	}
	line := template.(*TrialEndingTemplate).ChargeLine()
	if !strings.Contains(line, "$39.99") || strings.Contains(line, "the price you saw") {
		t.Fatalf("charge line = %q, want the price", line)
	}
	data, err := json.Marshal(template)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"Price":{"amount":3999,"currency":"usd","interval":"year"}`) {
		t.Fatalf("stored again as %s", data)
	}
}
