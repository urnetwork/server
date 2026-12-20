package controller

// The price tier of a Stripe trial is fixed when the trial starts (owner,
// 2026-11-30: "Fix the tier at trial start").
//
// A trial's price tier comes from the buyer's country signals
// (price_tier_signals.go). Its card adds the billing signal: a card from a
// standard-tier country prices the trial at the standard price, however
// regional the other signals are. The payment sheet's finalization used to
// apply that signal whenever any of its webhooks ran during the trial (a new
// address, a re-sent event), so a regional trial ("then $4/year") could move
// to the standard price at any time with only a log line, while the trial
// reminder promised "the price you saw when you started the trial".
//
// Now:
//
//   - the trial's card, once it passed the card check
//     (subscription_stripe_card_check.go), decides the tier before the trial
//     starts: at the payment sheet's attach, and at Checkout's trial invoice
//     gate before the trial is credited. The item is moved to that tier's
//     price then, so what the apps show from the subscription from the
//     trial's first moment (GET /subscription/details) is what is charged,
//     and the subscription is stamped price_tier_lock=<that card>.
//   - a locked trial never moves for anything but a new card: a new address,
//     a re-sent event or a report leaves it as it is.
//   - a new card (another payment method on the subscription) is judged like
//     the first, and may move the tier. The customer is told before any
//     charge: the trial reminder email states the price it reads from the
//     subscription when it is sent (TrialEndingTemplate.LoadAccountMessage),
//     and when the reminder went out before the move, a notice of the new
//     price and the charge date is queued (TrialPriceChangedTemplate).
//   - a trial that started before this change (attached, no lock) is locked
//     to its card as it is, with no move.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v85"
	"github.com/stripe/stripe-go/v85/subscription"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Subscription metadata: the payment method a trial's price tier was decided
// with.
const stripeMetadataPriceTierLock = "price_tier_lock"

// What a trial's card decides about its price tier.
type stripeTrialTierDecision struct {
	// the tier the trial is priced at from now on, with its evidence; nil when
	// the tier stays as it is
	Tier     *model.ProPriceTier
	Evidence *stripePriceTierEvidence
	// the item moves to Tier's price
	Move bool
	// the card the tier is locked to now; "" leaves the lock as it is
	Lock string
	// the move comes after the trial's tier was locked to another card: the
	// customer is told of the new price before any charge
	MovedAfterLock bool
}

// The country a card prices a trial with: its billing address's, else the
// country that issued it. "" for none.
func stripeCardCountry(card *stripe.PaymentMethod) string {
	if card == nil {
		return ""
	}
	if card.BillingDetails != nil && card.BillingDetails.Address != nil && card.BillingDetails.Address.Country != "" {
		return model.NormalizeCountryCode(card.BillingDetails.Address.Country)
	}
	if card.Card != nil {
		return model.NormalizeCountryCode(card.Card.Country)
	}
	return ""
}

// decideStripeTrialTier is what card decides about the price tier of a trial
// whose subscription has metadata. starting: the trial starts with this card
// now (the payment sheet's attach, Checkout's first invoice).
//
//	no card                                     -> nothing
//	locked to this card                         -> nothing (no move for an
//	                                               address or a re-sent event)
//	not starting and not locked                 -> lock to the card, no move
//	                                               (a trial that started
//	                                               before the lock)
//	a card with no country                      -> lock to the card, no move
//	starting, or locked to another card         -> the tier with the card's
//	                                               billing signal, locked to
//	                                               the card; a move after a
//	                                               lock is told to the customer
func decideStripeTrialTier(metadata map[string]string, card *stripe.PaymentMethod, starting bool) *stripeTrialTierDecision {
	decision := &stripeTrialTierDecision{}
	if card == nil || card.ID == "" {
		return decision
	}
	lock := metadata[stripeMetadataPriceTierLock]
	if lock == card.ID {
		return decision
	}
	decision.Lock = card.ID
	if !starting && lock == "" {
		return decision
	}
	country := stripeCardCountry(card)
	if country == "" {
		return decision
	}
	tier, evidence := stripeFinalizedPriceTier(metadata, country)
	decision.Tier = tier
	decision.Evidence = evidence
	decision.Move = tier.Name != metadata[stripeMetadataPriceTier]
	decision.MovedAfterLock = decision.Move && lock != ""
	return decision
}

// The subscription update that applies the decision to sub: the item's move
// to the decided tier's price (no proration: nothing has been charged) and
// the metadata, or nil when there is nothing to write. A tier whose price
// cannot be found moves nothing and is logged; the lock is still written.
// stripe.Key must be set.
func stripeTrialTierUpdate(sub *stripe.Subscription, decision *stripeTrialTierDecision) *stripe.SubscriptionParams {
	metadata := map[string]string{}
	var items []*stripe.SubscriptionItemsParams
	if decision.Move && decision.Tier != nil {
		plan := sub.Metadata[stripeMetadataPlan]
		priceId, err := StripePriceIdForTier(decision.Tier, plan)
		switch {
		case err != nil:
			glog.Errorf("[stripe]trial tier: no %s price for tier %s: %s\n", plan, decision.Tier.Name, err)
		case sub.Items == nil || len(sub.Items.Data) != 1:
			glog.Errorf("[stripe]trial tier: subscription %s has no single item to price at tier %s\n", sub.ID, decision.Tier.Name)
		default:
			items = []*stripe.SubscriptionItemsParams{{
				ID:    stripe.String(sub.Items.Data[0].ID),
				Price: stripe.String(priceId),
			}}
			metadata[stripeMetadataPriceTier] = decision.Tier.Name
			if value := decision.Evidence.metadataValue(); value != "" {
				metadata[stripeMetadataPriceTierEvidence] = value
			}
		}
	}
	if decision.Lock != "" {
		metadata[stripeMetadataPriceTierLock] = decision.Lock
	}
	if len(metadata) == 0 {
		return nil
	}
	params := &stripe.SubscriptionParams{Metadata: metadata}
	if items != nil {
		params.Items = items
		params.ProrationBehavior = stripe.String("none")
	}
	return params
}

// stripeTrialFirstCharge is what Stripe charges a trialing subscription when
// its trial ends: its item's price, with the welcome offer's first-year price
// when the subscription started with it (as the payment sheet shows it). ok
// is false when the subscription names no price. Amounts are in the
// currency's smallest unit.
func stripeTrialFirstCharge(sub *stripe.Subscription) (amount int64, currency string, ok bool) {
	if sub == nil || sub.Items == nil {
		return 0, "", false
	}
	for _, item := range sub.Items.Data {
		if item == nil || item.Price == nil || item.Price.UnitAmount <= 0 || item.Price.Currency == "" {
			continue
		}
		amount = item.Price.UnitAmount
		currency = string(item.Price.Currency)
		if sub.Metadata[stripeMetadataOnboardingOffer] == "1" && strings.EqualFold(currency, string(stripe.CurrencyUSD)) {
			offerUsd := model.Onboarding().OfferPriceUsd(float64(amount) / 100)
			amount = int64(offerUsd*100 + 0.5)
		}
		return amount, currency, true
	}
	return 0, "", false
}

// The trial's first charge as text ("$39.99"), "" when the subscription names
// no price.
func stripeTrialFirstChargeText(sub *stripe.Subscription) string {
	amount, currency, ok := stripeTrialFirstCharge(sub)
	if !ok {
		return ""
	}
	return stripeFormatAmount(amount, currency)
}

// The outbox key of the notice that a trial's price changed after its
// reminder went out: one per move, by the card that moved it.
func stripeTrialPriceChangedKey(networkId server.Id, subscriptionId string, paymentMethodId string) string {
	return fmt.Sprintf("trial_price_changed/%s/stripe/%s/%s", networkId, subscriptionId, paymentMethodId)
}

// Whether a moved trial's customer needs a notice of the new price: the trial
// reminder went out before the move. A reminder still waiting in the outbox
// reads the price when it is sent, and a trial with no reminder yet gets one
// with the new price.
func stripeTrialPriceChangedNoticeDue(reminder *model.AccountMessage) bool {
	return reminder != nil && reminder.SentTime != nil
}

// The outbox's lookup of a trial's reminder. Replaceable only by tests.
var stripeTrialEndingReminderFunc = func(ctx context.Context, networkId server.Id, subscriptionId string) *model.AccountMessage {
	return model.GetAccountMessageByKey(ctx, (&TrialEndingTemplate{}).Name(), stripeTrialEndingKey(networkId, subscriptionId))
}

// stripeNoticeTrialPriceChanged tells the customer of a trial whose tier moved
// after it was locked the new price and the charge date, when its reminder
// went out before the move (stripeTrialPriceChangedNoticeDue). updated is the
// subscription after the move. Never fails the caller: what cannot be queued
// is logged.
func stripeNoticeTrialPriceChanged(ctx context.Context, networkId server.Id, updated *stripe.Subscription, paymentMethodId string) {
	server.HandleError(func() {
		if updated == nil || updated.TrialEnd <= 0 {
			return
		}
		if !stripeTrialPriceChangedNoticeDue(stripeTrialEndingReminderFunc(ctx, networkId, updated.ID)) {
			return
		}
		price := stripeTrialFirstChargeText(updated)
		if price == "" {
			return
		}
		template := &TrialPriceChangedTemplate{
			EndTime: time.Unix(updated.TrialEnd, 0).UTC(),
			Price:   price,
		}
		if addServiceReminder(ctx, networkId, stripeTrialPriceChangedKey(networkId, updated.ID, paymentMethodId), template) {
			glog.Infof("[stripe]trial tier: told network %s of the new price of subscription %s\n", networkId, updated.ID)
		}
	}, func(err error) {
		glog.Warningf("[stripe]trial tier: could not tell network %s of the new price of subscription %s: %s\n", networkId, updated.ID, err)
	})
}

// stripeLockCheckoutTrialTier prices a Checkout trial at the tier its card
// decides, before the trial is credited: the item moves when the tier does,
// and the move stamps the lock. A card that keeps the trial's tier writes
// nothing (no later event moves a Checkout trial: its customer is Checkout's,
// which the payment sheet's finalization never reads). Never fails the
// credit: a move that cannot be written is logged, and the trial keeps the
// tier its checkout priced. stripe.Key must be set.
func stripeLockCheckoutTrialTier(sub *stripe.Subscription, card *stripe.PaymentMethod) {
	decision := decideStripeTrialTier(sub.Metadata, card, true)
	if !decision.Move {
		return
	}
	params := stripeTrialTierUpdate(sub, decision)
	if params == nil || params.Items == nil {
		return
	}
	if _, err := subscription.Update(sub.ID, params); err != nil {
		glog.Warningf("[stripe]trial tier: could not price the checkout trial %s at tier %s: %s\n", sub.ID, decision.Tier.Name, err)
		return
	}
	for key, value := range params.Metadata {
		sub.Metadata[key] = value
	}
	glog.Infof(
		"[stripe]checkout trial %s for network %s is priced at tier %s from its card (signals %v) before it starts\n",
		sub.ID, sub.Metadata[stripeMetadataNetworkId], decision.Tier.Name, decision.Evidence.Signals,
	)
}
