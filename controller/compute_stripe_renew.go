package controller

// Auto-renew's Stripe (DESIGN-COMPUTE §9.5, §9.8, §48.5, §48.6, CF-5, D-TIER-2, D-TIER-12, D-TIER-18; BAL-M12-11):
// sidecar/controller's ComputeStripeRenew on ComputeServerStripe, its payer check, and the renewals' events of
// compute's Stripe webhook branch.
//
//	CardFingerprint     a saved card's fingerprint, which the payer's keyed hash is made from
//	ChargeOffSession    threshold's top-up: a PaymentIntent for pack P on the card its payer saved, confirm=true and
//	                    off_session=true, under the job's idempotency key of network, UTC day, attempt and pack, card
//	                    payments only; its metadata names the network, the payer, the pack and compute_renewal=threshold,
//	                    never content. A card error is an answer, authentication_required or failed; Stripe not
//	                    answering is an error, and the job sends the same key again
//	TierCheckout        a compute tier: a Checkout session in subscription mode on the customer of its network and
//	                    member, one line of the tier's one price a month on the compute product, tax added by Stripe
//	                    Tax, the subscription's metadata naming the network, the payer, the tier and
//	                    compute_renewal=tier, so each of its invoices names them; or, where the network's tier is on
//	                    Stripe already, that subscription's item moved to the new tier's price in place: an upgrade
//	                    invoiced at once with Stripe's proration, a downgrade from the next renewal (D-BAL-8), the
//	                    metadata naming the tier it replaced and when. A repeat while the first may still run carries
//	                    its key and its time (model.ComputeTierAttempt), so one change is made and charged; a change
//	                    Stripe refused is tried again under a key of its own; and one the subscription holds already,
//	                    its answer lost, is changed with no further call. What the running period was paid at stays
//	                    in the metadata, so a change back up to it charges nothing and one past it the difference from
//	                    there. A network with no tier recorded has one page to pay open at most
//	                    (compute_stripe_tier_first.go), and may have a tier on Stripe all the same: one moved from Pro is
//	                    taken up (compute_stripe_tier_held.go), and one bought at a Checkout whose events have not come
//	                    is the answer, with nothing sold or changed.
//	                    A tier set to end renews again once it, or another, is asked for; a declined card leaves it
//	                    ending. A tier another member pays for is theirs to change. While its next bill is moved past
//	                    another plan's paid days (compute_plan_stores.go) an upgrade is a new session instead: Stripe
//	                    prorates nothing in those days, and the new plan is moved past them in its turn
//	CancelSubscription  the plan's subscription cancelled at once, so no invoice follows; one gone is no error
//	DetachCard          a saved card detached from its customer; one detached already is no error
//
// The webhook's renewals (renewWebhook, which compute's branch asks first):
//
//	payment_intent.succeeded of a top-up   its lot credited once and counted among threshold's day and month
//	                                       (sidecar/controller's ComputeTopUpCredit), whichever of it and the job comes
//	                                       first; a closed account's refunded. One whose payment went back before its
//	                                       lot stood is reversed now (lotWentBackBefore)
//	payment_intent.* else of a top-up      acknowledged: the job records a top-up's failures from its own answer
//	checkout.session.completed of a tier   the subscription recorded, monthly on (ComputeMonthlySubscribed); then the
//	                                       network's Pro subscriptions on Stripe cancelled at once with Stripe's
//	                                       proration, so the tier replaces Pro and no one pays for Pro twice (§48.6).
//	                                       One of a subscription that has ended, come late or again, changes nothing:
//	                                       the plan bought since stays. A second first plan paid all the same goes on
//	                                       support's list, here and at its paid invoice (compute_stripe_tier_twice.go)
//	invoice.paid of a tier                 the grant of the tier whose month it paid, by its price, as a kind-2 lot, its
//	                                       market_ref the invoice's PaymentIntent (ComputeMonthlyGrant), an upgrade's
//	                                       prorated invoice the two tiers' difference for the rest of the month it
//	                                       charged (ComputeTierRestOfMonth), and the invoice's period recorded in
//	                                       compute_tier; then the period's Pro through Pro's cycle chain
//	                                       (ComputeTierGrantPro), and the end of the Pro the tier replaced
//	                                       (endReplacedPro); a closed account's refunded and its tier cancelled. One of a
//	                                       subscription that has ended by then credits what it paid and records no plan,
//	                                       which nothing would end again. One whose payment went back before it was
//	                                       credited, a month's or an upgrade's, is reversed at once, as its refund's or
//	                                       its dispute's own event would have (lotWentBackBefore). One of nothing, for
//	                                       the days a plan's next bill was moved by (compute_plan_stores.go),
//	                                       acknowledged: it sold no month
//	invoice.payment_failed of a plan       the billing contacts told and the tier in its retry
//	                                       (ComputeMonthlyPaymentFailed), or as Stripe holds it now, since a late one
//	                                       may be paid; Stripe's billing retry follows. A move its card did not pay,
//	                                       which Stripe took back whole, changes nothing
//	invoice.payment_action_required        a renewal that waits for the payer to confirm it with their bank, as one not
//	                                       paid (monthlyUnconfirmed); that of a first month or a change acknowledged
//	invoice.voided, .marked_uncollectible  acknowledged, so Pro's dunning never reads a compute invoice
//	customer.subscription.updated of a tier
//	                                       whether it renews and as which tier, as Stripe holds it now (tierUpdated): one
//	                                       set to cancel at its period's end keeps its tier until then, and brings no next
//	                                       grant; a change of tier whose own record was lost is recorded here. One
//	                                       delivered before the tier is recorded finds nothing to say it on, so the
//	                                       completion and the paid invoice, which record it, read the same at their end.
//	                                       A move cut between its two updates is put back (tierStepBack). One whose
//	                                       cancellation is taken back, here or on Stripe's page, gives back the Pro
//	                                       bought to follow it (endReplacedPro)
//	customer.subscription.deleted          monthly off and the tier ended (ComputeMonthlyEnded), also one its paid invoice
//	                                       recorded before its Checkout's completion was heard of (tierEnded), or records
//	                                       as the end is heard of (tierEndedMeanwhile)
//	invoice.paid of Pro                    Pro's own handler's to credit; then, where the network's tier renews on
//	                                       Stripe, Pro bought beside it is cancelled and refunded (proPaid)
//
// A plan's invoice names compute by its subscription's metadata, which Stripe snapshots onto it
// (parent.subscription_details), never by amount; Pro's subscriptions carry none of compute's, so neither reaches the
// other's handler. Tax on a top-up, which no Checkout carries, is not computed in this draft: Stripe Tax's calculation
// API is not called (the report says so).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The metadata of compute's renewals: identifiers.
const (
	// On a top-up's PaymentIntent and a tier's session and subscription: which renewal it is, threshold or tier.
	// Never a pack checkout's compute_auto_renew, which names the mode a purchase turned on.
	computeStripeMetadataRenewal = "compute_renewal"
	// The tier's word, mini, pro or ultra, on its session and subscription.
	computeStripeMetadataTier = "compute_tier"
	// On a tier's subscription moved in place: the tier it replaced and when, in Unix milliseconds, which the
	// upgrade's prorated invoice reads.
	computeStripeMetadataTierFrom   = "compute_tier_from"
	computeStripeMetadataTierChange = "compute_tier_change_ms"
	// On a tier's subscription moved in place: the highest tier its running period was paid at and that period's start
	// and end, in Unix seconds as Stripe writes them. Of a period that has ended it says nothing. The server alone writes
	// a subscription's metadata: with none, the period was paid at the price the subscription has.
	computeStripeMetadataTierPaid      = "compute_tier_paid"
	computeStripeMetadataTierPaidStart = "compute_tier_paid_start"
	computeStripeMetadataTierPaidEnd   = "compute_tier_paid_end"
	// On a tier's subscription between the two updates of a move past what its period was paid at: when the first was
	// made, in Unix milliseconds. Its price is compute_tier_paid's then, and compute_tier still what it renews as.
	computeStripeMetadataTierStep = "compute_tier_step"
	// On a Checkout session, and the subscription it makes, that is meant to take the place of a subscription of the
	// network's: that one's id.
	computeStripeMetadataTierReplaces = "compute_tier_replaces"
	// The tier renewal's word.
	computeStripeRenewTier = "tier"
	// Pro itself, distinct from the compute tier named pro.
	computeStripeFromPro = "urnetwork_pro"
	// The cancellation's comment on a Pro subscription a tier's Checkout replaced.
	computeStripeProReplaced = "replaced by a compute tier"
	// What cancels Pro paid for while a tier that includes it runs: the cancellation's comment, which a delivery made
	// again knows the refund it owes by.
	computeStripeProBeside = "paid beside a compute tier"
	// Stripe's words: a subscription's monthly interval, a session's subscription mode, an invoice's reason for a
	// subscription's change, and the proration an upgrade invoices at once and a downgrade leaves to its renewal.
	computeStripeIntervalMonth        = "month"
	computeStripeSessionModeSubsc     = "subscription"
	computeStripeBillingReasonUpdate  = "subscription_update"
	computeStripeProrationAlways      = "always_invoice"
	computeStripeProrationNone        = "none"
	computeStripePaymentBehaviorError = "error_if_incomplete"
	// A cent in nano-USD: a unit's conversion.
	computeStripeNanoUsdPerCent = 10_000_000
)

var _ sidecarcontroller.ComputeStripeRenew = (*ComputeServerStripe)(nil)

// See sidecarcontroller.ComputeStripeRenew: the card's fingerprint, "" for a payment method that is no card.
func (self *ComputeServerStripe) CardFingerprint(ctx context.Context, paymentMethodId string) (string, error) {
	client, err := self.client()
	if err != nil {
		return "", err
	}
	method, err := client.V1PaymentMethods.Retrieve(ctx, paymentMethodId, nil)
	if err != nil {
		return "", fmt.Errorf("compute stripe: the card %s: %w", paymentMethodId, err)
	}
	if method.Card == nil {
		return "", nil
	}
	return method.Card.Fingerprint, nil
}

// The metadata of a top-up's PaymentIntent: the network, the payer, the pack and the renewal, never content.
func computeStripeTopUpMetadata(charge *sidecarcontroller.ComputeOffSessionCharge) map[string]string {
	return map[string]string{
		ComputeStripeMetadataCompute: computeStripeMetadataVersion,
		computeStripeMetadataNetwork: charge.NetworkId.String(),
		computeStripeMetadataMember:  charge.PayerMemberId.String(),
		computeStripeMetadataPack:    strconv.FormatInt(charge.PackCredits, 10),
		computeStripeMetadataRenewal: computeStripeRenewThreshold,
	}
}

// See sidecarcontroller.ComputeStripeRenew (and the file header).
func (self *ComputeServerStripe) ChargeOffSession(ctx context.Context, charge *sidecarcontroller.ComputeOffSessionCharge) (*sidecarcontroller.ComputeOffSessionAnswer, error) {
	if charge.PackCredits <= 0 || charge.AmountNanoUsd != charge.PackCredits*sidecarmodel.ComputeCreditNanoUsd || charge.IdempotencyKey == "" {
		return nil, fmt.Errorf("%w: a top-up is a pack at a dollar a credit, under a key", sidecarcontroller.ErrComputeAutoRenewArgs)
	}
	client, err := self.client()
	if err != nil {
		return nil, err
	}
	params := &stripe.PaymentIntentCreateParams{
		Amount:             stripe.Int64(charge.PackCredits * computeStripeCentsPerCredit),
		Currency:           stripe.String(computeStripeCurrency),
		Customer:           stripe.String(charge.StripeCustomerId),
		PaymentMethod:      stripe.String(charge.StripePaymentMethodId),
		PaymentMethodTypes: []*string{stripe.String(computeStripePaymentCard)},
		Confirm:            stripe.Bool(true),
		OffSession:         stripe.Bool(true),
		Metadata:           computeStripeTopUpMetadata(charge),
	}
	params.SetIdempotencyKey(charge.IdempotencyKey)
	intent, err := client.V1PaymentIntents.Create(ctx, params)
	if err != nil {
		var stripeErr *stripe.Error
		if !errors.As(err, &stripeErr) {
			return nil, fmt.Errorf("compute stripe: a top-up: %w", err)
		}
		answer := &sidecarcontroller.ComputeOffSessionAnswer{Outcome: sidecarcontroller.ComputeOffSessionFailed}
		if stripeErr.PaymentIntent != nil {
			answer.PaymentIntentId = stripeErr.PaymentIntent.ID
		}
		switch {
		case stripeErr.Code == stripe.ErrorCodeAuthenticationRequired:
			answer.Outcome = sidecarcontroller.ComputeOffSessionAuthenticationRequired
			return answer, nil
		case stripeErr.Type == stripe.ErrorTypeCard:
			return answer, nil
		}
		return nil, fmt.Errorf("compute stripe: a top-up: %w", err)
	}
	answer := &sidecarcontroller.ComputeOffSessionAnswer{PaymentIntentId: intent.ID}
	switch intent.Status {
	case stripe.PaymentIntentStatusSucceeded:
		answer.Outcome = sidecarcontroller.ComputeOffSessionSucceeded
	case stripe.PaymentIntentStatusProcessing:
		answer.Outcome = sidecarcontroller.ComputeOffSessionProcessing
	case stripe.PaymentIntentStatusRequiresAction:
		answer.Outcome = sidecarcontroller.ComputeOffSessionAuthenticationRequired
	default:
		answer.Outcome = sidecarcontroller.ComputeOffSessionFailed
	}
	return answer, nil
}

// The metadata of a tier's session and subscription.
func computeStripeTierMetadata(request *sidecarcontroller.ComputeStripeTierRequest) map[string]string {
	return map[string]string{
		ComputeStripeMetadataCompute: computeStripeMetadataVersion,
		computeStripeMetadataNetwork: request.NetworkId.String(),
		computeStripeMetadataMember:  request.MemberId.String(),
		computeStripeMetadataTier:    request.Tier.String(),
		computeStripeMetadataRenewal: computeStripeRenewTier,
	}
}

// The product of tier as the ledger's settings sell it (their TierPlans, QD-702), false for a tier they do not.
func (self *ComputeServerStripe) tierProduct(tier sidecar.ComputeTier) (*sidecar.ComputeStoreProduct, bool) {
	return sidecar.ComputeStoreProductOfTier(sidecarcontroller.ComputeTierProductSettings(self.deps.Ledger), tier)
}

// See sidecarcontroller.ComputeStripeRenew (and the file header).
func (self *ComputeServerStripe) TierCheckout(ctx context.Context, request *sidecarcontroller.ComputeStripeTierRequest) (*sidecarcontroller.ComputeStripeTierAnswer, error) {
	product, ok := self.tierProduct(request.Tier)
	if !ok || product.ProductId != request.ProductId || product.PriceNanoUsd != request.PriceNanoUsd || request.PriceNanoUsd%computeStripeNanoUsdPerCent != 0 {
		return nil, fmt.Errorf("%w: a tier is sold at its one price, to the cent", sidecarcontroller.ErrComputeCheckoutArgs)
	}
	config, err := self.deps.Config()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", sidecarcontroller.ErrComputeStripeUnavailable, err)
	}
	client, err := self.client()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", sidecarcontroller.ErrComputeStripeUnavailable, err)
	}
	if request.ReplacesSubscriptionId != "" {
		subscription, err := client.V1Subscriptions.Retrieve(ctx, request.ReplacesSubscriptionId, nil)
		if err != nil {
			return nil, fmt.Errorf("compute stripe: the tier's subscription %s: %w", request.ReplacesSubscriptionId, err)
		}
		return self.tierChange(ctx, client, config, request, subscription, product)
	}
	return self.tierFirst(ctx, client, config, request, product)
}

// Answers the page of open, the network's Checkout sessions of a tier not paid yet, that sells what request asks, or a
// new one. Every other page of open is closed first, and one that was paid by then is the answer (JustPaid).
func (self *ComputeServerStripe) tierPage(ctx context.Context, client *stripe.Client, config *ComputeStripeConfig, request *sidecarcontroller.ComputeStripeTierRequest, open []*computeStripeTierPage) (*sidecarcontroller.ComputeStripeTierAnswer, error) {
	again := (*computeStripeTierPage)(nil)
	if index := slices.IndexFunc(open, func(page *computeStripeTierPage) bool { return self.tierSessionAgain(page, request) }); 0 <= index {
		again = open[index]
		open = slices.Delete(slices.Clone(open), index, index+1)
	}
	paid, err := self.tierSessionsClose(ctx, client, open)
	if err != nil {
		return nil, err
	}
	if paid {
		return &sidecarcontroller.ComputeStripeTierAnswer{JustPaid: true}, nil
	}
	if again != nil {
		return computeStripeTierSessionAnswer(again.session), nil
	}
	return self.tierSession(ctx, client, config, request)
}

// Opens a Checkout session that subscribes request's network to its tier (see the file header).
func (self *ComputeServerStripe) tierSession(ctx context.Context, client *stripe.Client, config *ComputeStripeConfig, request *sidecarcontroller.ComputeStripeTierRequest) (*sidecarcontroller.ComputeStripeTierAnswer, error) {
	redis, err := self.deps.Env().Redis()
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the tier's checkout record: %w", err)
	}
	customerId, err := self.customer(ctx, client, request.NetworkId, request.MemberId)
	if err != nil {
		return nil, err
	}
	now, err := self.now()
	if err != nil {
		return nil, err
	}
	metadata := computeStripeTierMetadata(request)
	if request.ReplacesSubscriptionId != "" {
		// a second plan that is meant: nobody paid twice (compute_stripe_tier_twice.go)
		metadata[computeStripeMetadataTierReplaces] = request.ReplacesSubscriptionId
	}
	subscriptionMetadata := map[string]string{}
	for key, value := range metadata {
		subscriptionMetadata[key] = value
	}
	params := &stripe.CheckoutSessionCreateParams{
		Mode:     stripe.String(string(stripe.CheckoutSessionModeSubscription)),
		Customer: stripe.String(customerId),
		CustomerUpdate: &stripe.CheckoutSessionCreateCustomerUpdateParams{
			Address: stripe.String(computeStripeAddressAuto),
		},
		AutomaticTax: &stripe.CheckoutSessionCreateAutomaticTaxParams{Enabled: stripe.Bool(true)},
		LineItems: []*stripe.CheckoutSessionCreateLineItemParams{{
			PriceData: &stripe.CheckoutSessionCreateLineItemPriceDataParams{
				Currency:    stripe.String(computeStripeCurrency),
				Product:     stripe.String(config.ProductId),
				UnitAmount:  stripe.Int64(request.PriceNanoUsd / computeStripeNanoUsdPerCent),
				TaxBehavior: stripe.String(computeStripeTaxExclusive),
				Recurring: &stripe.CheckoutSessionCreateLineItemPriceDataRecurringParams{
					Interval: stripe.String(computeStripeIntervalMonth),
				},
			},
			Quantity: stripe.Int64(1),
		}},
		PaymentMethodTypes: []*string{stripe.String(computeStripePaymentCard)},
		SubscriptionData: &stripe.CheckoutSessionCreateSubscriptionDataParams{
			// as every subscription the server starts (stripeClassicBillingMode)
			BillingMode: &stripe.CheckoutSessionCreateSubscriptionDataBillingModeParams{
				Type: stripeClassicBillingMode().Type,
			},
			Metadata: subscriptionMetadata,
		},
		Metadata:   metadata,
		SuccessURL: stripe.String(config.SuccessUrl),
		CancelURL:  stripe.String(config.CancelUrl),
		ExpiresAt:  stripe.Int64(now.Add(self.settings.CheckoutExpireTime).Unix()),
	}
	session, err := client.V1CheckoutSessions.Create(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the tier's checkout session: %w", err)
	}
	if session.URL == "" || session.ExpiresAt <= 0 {
		return nil, errors.New("compute stripe: a tier's checkout session with no url or expiry")
	}
	// before its url is answered: one not recorded is one nobody can pay
	err = sidecarmodel.ComputeTierSessionPut(ctx, redis, request.NetworkId, &sidecarmodel.ComputeTierSession{
		SessionId: session.ID, MemberId: request.MemberId, Tier: request.Tier.String(), PriceNanoUsd: request.PriceNanoUsd,
	}, self.settings.CheckoutExpireTime+self.settings.TierChangeRepeatTime)
	if err != nil {
		return nil, err
	}
	return computeStripeTierSessionAnswer(session), nil
}

// A tier's open Checkout session, as its request is answered it.
func computeStripeTierSessionAnswer(session *stripe.CheckoutSession) *sidecarcontroller.ComputeStripeTierAnswer {
	return &sidecarcontroller.ComputeStripeTierAnswer{Session: &sidecarcontroller.ComputeStripeCheckoutSession{
		SessionId:  session.ID,
		Url:        session.URL,
		ExpireTime: time.Unix(session.ExpiresAt, 0).UTC(),
	}}
}

// Team uses the same network metadata as Pro. Neither a Team nor an existing compute
// subscription can be changed or cancelled as Pro.
func computeStripeProSubscription(sub *stripe.Subscription, networkId server.Id) bool {
	return sub != nil && sub.ID != "" && sub.Metadata[stripeMetadataNetworkId] == networkId.String() &&
		!stripeTeamMarked(sub.Metadata) && !computeStripeMarked(sub.Metadata) && !stripeSubscriptionTerminal(string(sub.Status))
}

// Only the member paying for the network's one active Pro subscription can move it
// to a compute tier. Older subscriptions without a payer take the Checkout path.
// Re-read each candidate because the search index can lag a subscription update:
// one moved to a tier meanwhile is the network's tier, the second answer.
func (self *ComputeServerStripe) proToMove(ctx context.Context, client *stripe.Client, request *sidecarcontroller.ComputeStripeTierRequest) (*stripe.Subscription, *stripe.Subscription, error) {
	if request.MemberId == (server.Id{}) || request.NetworkId == (server.Id{}) {
		return nil, nil, sidecarcontroller.ErrComputeCheckoutArgs
	}
	params := &stripe.SubscriptionSearchParams{}
	params.Query = fmt.Sprintf("metadata['%s']:'%s'", stripeMetadataNetworkId, request.NetworkId)
	pros := []*stripe.Subscription{}
	for found, err := range client.V1Subscriptions.Search(ctx, params).All(ctx) {
		if err != nil {
			return nil, nil, fmt.Errorf("compute stripe: find Pro: %w", err)
		}
		if !computeStripeProSubscription(found, request.NetworkId) {
			continue
		}
		sub, err := client.V1Subscriptions.Retrieve(ctx, found.ID, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("compute stripe: read Pro: %w", err)
		}
		if computeStripeTierRuns(sub, request.NetworkId) {
			return nil, sub, nil
		}
		if computeStripeProSubscription(sub, request.NetworkId) {
			pros = append(pros, sub)
		}
	}
	if len(pros) != 1 {
		return nil, nil, nil
	}
	sub := pros[0]
	if sub.Metadata[stripeMetadataProPayer] != request.MemberId.String() ||
		sub.Status != stripe.SubscriptionStatusActive || sub.CancelAtPeriodEnd || sub.CancelAt != 0 ||
		sub.Customer == nil || sub.Customer.ID == "" || sub.Items == nil || sub.Items.HasMore || len(sub.Items.Data) != 1 ||
		sub.Items.Data[0] == nil || sub.Items.Data[0].ID == "" || sub.Currency != stripe.CurrencyUSD {
		return nil, nil, nil
	}
	return sub, nil, nil
}

// Moves the network's tier subscription on Stripe to request's tier in place (see the file header): its one item's
// price to the new tier's, an upgrade invoiced at once with Stripe's proration, a downgrade from the next renewal, and a
// change back up to what the running period was paid at from the next renewal too. One set to end renews from then on,
// as the tier asked for, itself among them. Only the member who pays for it changes it.
func (self *ComputeServerStripe) tierChange(ctx context.Context, client *stripe.Client, config *ComputeStripeConfig, request *sidecarcontroller.ComputeStripeTierRequest, subscription *stripe.Subscription, product *sidecar.ComputeStoreProduct) (*sidecarcontroller.ComputeStripeTierAnswer, error) {
	if !computeStripeMarked(subscription.Metadata) || subscription.Metadata[computeStripeMetadataRenewal] != computeStripeRenewTier ||
		subscription.Metadata[computeStripeMetadataNetwork] != request.NetworkId.String() ||
		subscription.Items == nil || len(subscription.Items.Data) != 1 || subscription.Items.Data[0] == nil || subscription.Items.Data[0].ID == "" {
		return nil, fmt.Errorf("compute stripe: %s is no tier subscription of %s", subscription.ID, request.NetworkId)
	}
	if subscription.Metadata[computeStripeMetadataMember] != request.MemberId.String() {
		return &sidecarcontroller.ComputeStripeTierAnswer{Held: true}, nil
	}
	from, ok := sidecar.ParseComputeTier(subscription.Metadata[computeStripeMetadataTier])
	if !ok {
		return nil, fmt.Errorf("compute stripe: %s names no tier", subscription.ID)
	}
	waits := false
	if fromProduct, ok := self.tierProduct(from); ok {
		// from the next renewal alone (compute_stripe_tier_renewal.go): the month under way was paid at a smaller one, so
		// the same tier asked for today is an upgrade
		waits = self.tierPaid(subscription, fromProduct).GroupLevel < product.GroupLevel
	}
	if from == product.Tier && !waits && subscription.Metadata[computeStripeMetadataTierStep] == "" {
		params := &stripe.SubscriptionUpdateParams{}
		if computeStripeTierRenews(params, subscription) {
			if stripeSubscriptionTerminal(string(subscription.Status)) {
				// it has ended, and its own event is on its way
				return &sidecarcontroller.ComputeStripeTierAnswer{Held: true}, nil
			}
			if _, err := client.V1Subscriptions.Update(ctx, subscription.ID, params); err != nil {
				return nil, fmt.Errorf("compute stripe: %s, set to end, renewed again: %w", subscription.ID, err)
			}
		}
		// or changed before, its answer or its record lost: the caller records it now
		return &sidecarcontroller.ComputeStripeTierAnswer{Changed: true}, nil
	}
	fromProduct, ok := self.tierProduct(from)
	if !ok {
		return nil, fmt.Errorf("compute stripe: %s holds %s, a tier no longer sold", subscription.ID, from.Name())
	}
	paid := self.tierPaid(subscription, fromProduct)
	if subscription.Status == stripe.SubscriptionStatusTrialing && paid.GroupLevel < product.GroupLevel {
		// its next bill is moved past another plan's paid days, in which Stripe prorates nothing
		redis, err := self.deps.Env().Redis()
		if err != nil {
			return nil, fmt.Errorf("compute stripe: the tier's last checkout: %w", err)
		}
		pages, err := self.tierSessions(ctx, client, redis, request.NetworkId)
		if err != nil {
			return nil, err
		}
		if paid, err := self.tierReplacedPaid(ctx, client, request.NetworkId, subscription.ID, pages); err != nil || paid {
			return &sidecarcontroller.ComputeStripeTierAnswer{JustPaid: paid}, err
		}
		open := []*computeStripeTierPage{}
		for _, page := range pages {
			if page.session.Status == stripe.CheckoutSessionStatusOpen {
				open = append(open, page)
			}
		}
		return self.tierPage(ctx, client, config, request, open)
	}
	return self.updateTier(ctx, client, config, request, subscription, from.String(), paid, product)
}

// Has params take back the end subscription is set to, at its period's end or at a time of its own; false, and params as
// they were, where it is set to none.
func computeStripeTierRenews(params *stripe.SubscriptionUpdateParams, subscription *stripe.Subscription) bool {
	switch {
	case subscription.CancelAtPeriodEnd:
		params.CancelAtPeriodEnd = stripe.Bool(false)
	case subscription.CancelAt != 0:
		params.AddUnsetField(stripe.SubscriptionUpdateParamsUnsetFieldCancelAt)
	default:
		return false
	}
	return true
}

// The tier subscription's running period was paid at: from, the tier it renews as, or the one that the metadata names of
// this period (computeStripeMetadataTierPaid), higher where the person left it, lower where from waits for the renewal.
func (self *ComputeServerStripe) tierPaid(subscription *stripe.Subscription, from *sidecar.ComputeStoreProduct) *sidecar.ComputeStoreProduct {
	end := subscription.Items.Data[0].CurrentPeriodEnd
	if end == 0 || subscription.Metadata[computeStripeMetadataTierPaidEnd] != strconv.FormatInt(end, 10) {
		return from
	}
	tier, ok := sidecar.ParseComputeTier(subscription.Metadata[computeStripeMetadataTierPaid])
	if !ok {
		return from
	}
	if paid, ok := self.tierProduct(tier); ok {
		return paid
	}
	return from
}

// One update of a tier's subscription, of the one or more its change takes.
type computeStripeTierUpdate struct {
	// The word of the plan left, and the tier moved to.
	from string
	to   *sidecar.ComputeStoreProduct
	// Invoiced at once with Stripe's proration, or from the next renewal.
	invoice bool
	// The price alone, to be changed again: the metadata goes on naming the tier it renews as, with step for
	// computeStripeMetadataTierStep, "" to clear it.
	priceAlone bool
	step       string
	// What follows the change's id in the update's idempotency key.
	key string
}

// Moves subscription from the plan from to product. paid is the tier its running period was paid at, nil for Pro.
//
// Stripe prorates from the price the subscription has, whatever was paid for its period. So an upgrade past paid, of a
// subscription that has moved below it since, first takes paid's price back with no proration; a card declined then puts
// the lower price back, and nothing has changed. Between the two its metadata marks it and names the tier it renews as
// still, so one cut there is put back by its own event (tierStepBack), and never renews at a price nobody asked for.
// Changes are made in turn (ComputeTierLock), but Redis may lose the lock: the first update's answer says whether another
// one landed meanwhile, which then stands and is not charged for again, or whether the month ended, whose price paid is
// another. A month that ends as the one update of a move not charged lands was paid at the price it moved from, which the
// metadata then says.
//
// The update that names the new tier also takes back an end the subscription is set to: the person asks for a plan that
// renews, and would otherwise pay an upgrade's difference for the rest of this period alone. A declined card takes back
// nothing.
//
// The first compute month starts now when moving from Pro. Stripe credits the unused
// Pro period and bills the full tier month, even for a yearly Pro subscription.
// The change is begun before the call, so a repeat sent while it may still run is the
// same one to Stripe, key and parameters; one Stripe refused ends, and the next try
// is new, which Stripe would otherwise answer with the kept refusal for a day.
func (self *ComputeServerStripe) updateTier(ctx context.Context, client *stripe.Client, config *ComputeStripeConfig, request *sidecarcontroller.ComputeStripeTierRequest, subscription *stripe.Subscription, from string, paid *sidecar.ComputeStoreProduct, product *sidecar.ComputeStoreProduct) (*sidecarcontroller.ComputeStripeTierAnswer, error) {
	now, err := self.now()
	if err != nil {
		return nil, err
	}
	redis, err := self.deps.Env().Redis()
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the tier change's record: %w", err)
	}
	attempt, err := sidecarmodel.ComputeTierAttemptBegin(ctx, redis, request.NetworkId, &sidecarmodel.ComputeTierAttempt{
		AttemptId: server.NewId(), SubscriptionId: subscription.ID, From: from, To: request.Tier.String(), TimeMs: now.UnixMilli(),
	}, self.settings.TierChangeRepeatTime)
	if err != nil {
		return nil, err
	}
	send := func(update *computeStripeTierUpdate) (*stripe.Subscription, error) {
		return client.V1Subscriptions.Update(ctx, subscription.ID, self.tierUpdateParams(config, request, subscription, attempt, paid, update))
	}
	// Stripe refused the change, so the next try is one of its own
	end := func() {
		if err := sidecarmodel.ComputeTierAttemptEnd(ctx, redis, request.NetworkId, attempt); err != nil {
			// it ends by itself at the repeat time, until when a further try is answered as this one
			glog.Errorf("[compute]stripe refused a tier change of %s, which stays begun: %v\n", subscription.ID, err)
		}
	}
	last := &computeStripeTierUpdate{from: from, to: product, invoice: paid == nil || paid.GroupLevel < product.GroupLevel}
	back := (*computeStripeTierUpdate)(nil)
	if last.invoice && paid != nil && paid.Tier.String() != from {
		lower, _ := sidecar.ParseComputeTier(from)
		lowerProduct, ok := self.tierProduct(lower)
		if !ok {
			return nil, fmt.Errorf("compute stripe: %s holds %s, a tier no longer sold", subscription.ID, from)
		}
		between, err := send(&computeStripeTierUpdate{to: paid, priceAlone: true, step: strconv.FormatInt(attempt.TimeMs, 10), key: "_paid"})
		if err != nil {
			if _, refused := computeStripeRefused(err); refused {
				end()
			}
			return nil, fmt.Errorf("compute stripe: the tier change of %s, to what its month was paid at: %w", subscription.ID, err)
		}
		if computeStripePeriodMoved(subscription, between) || between.Metadata[computeStripeMetadataTier] != from ||
			between.Metadata[computeStripeMetadataTierChange] != subscription.Metadata[computeStripeMetadataTierChange] {
			// another change landed since subscription was read, its turn beside this one's as Redis lost the lock: it
			// stands as it was paid, its price put back, and the second update here would charge its difference again. Or
			// a month began, which was not paid at paid's price: the second update would charge too little
			moved, _ := sidecar.ParseComputeTier(between.Metadata[computeStripeMetadataTier])
			movedProduct, ok := self.tierProduct(moved)
			if !ok {
				return nil, fmt.Errorf("compute stripe: %s was moved meanwhile to a tier no longer sold", subscription.ID)
			}
			if _, err := send(&computeStripeTierUpdate{to: movedProduct, priceAlone: true, key: "_undo"}); err != nil {
				return nil, fmt.Errorf("compute stripe: %s, moved meanwhile, back to %s: %w", subscription.ID, moved.Name(), err)
			}
			end()
			if moved != product.Tier {
				return nil, fmt.Errorf("compute stripe: %s was moved or renewed meanwhile and renews as %s", subscription.ID, moved.Name())
			}
			return &sidecarcontroller.ComputeStripeTierAnswer{Changed: true}, nil
		}
		last.from = paid.Tier.String()
		back = &computeStripeTierUpdate{to: lowerProduct, priceAlone: true, key: "_back"}
	}
	updated, err := send(last)
	if err != nil {
		stripeErr, refused := computeStripeRefused(err)
		if refused {
			if back != nil {
				if _, backErr := send(back); backErr != nil {
					return nil, fmt.Errorf("compute stripe: the refused tier change of %s, back to what it renewed as: %w", subscription.ID, errors.Join(err, backErr))
				}
			}
			end()
			if stripeErr.Type == stripe.ErrorTypeCard || stripeErr.HTTPStatusCode == http.StatusPaymentRequired {
				return &sidecarcontroller.ComputeStripeTierAnswer{Declined: true}, nil
			}
		}
		return nil, fmt.Errorf("compute stripe: the tier change of %s: %w", subscription.ID, err)
	}
	if !last.invoice && computeStripePeriodMoved(subscription, updated) {
		renewed, _ := sidecar.ParseComputeTier(from)
		if renewedProduct, ok := self.tierProduct(renewed); ok {
			// the same update again, over the new month
			subscription, paid, last.key = updated, renewedProduct, "_renewed"
			if _, err := send(last); err != nil {
				// the change is made; a move back up within the month would be charged from its price
				glog.Errorf("[compute]stripe: what %s's new month was paid at is not written: %v\n", subscription.ID, err)
			}
		}
	}
	return &sidecarcontroller.ComputeStripeTierAnswer{Changed: true}, nil
}

// Whether the month subscription was read in ended before Stripe answered with later.
func computeStripePeriodMoved(subscription *stripe.Subscription, later *stripe.Subscription) bool {
	return later.Items != nil && len(later.Items.Data) == 1 && later.Items.Data[0] != nil &&
		subscription.Items.Data[0].CurrentPeriodEnd < later.Items.Data[0].CurrentPeriodEnd
}

// What update asks of Stripe for subscription, in attempt's change of request's network (see updateTier).
func (self *ComputeServerStripe) tierUpdateParams(config *ComputeStripeConfig, request *sidecarcontroller.ComputeStripeTierRequest, subscription *stripe.Subscription, attempt *sidecarmodel.ComputeTierAttempt, paid *sidecar.ComputeStoreProduct, update *computeStripeTierUpdate) *stripe.SubscriptionUpdateParams {
	proration := computeStripeProrationNone
	if update.invoice {
		proration = computeStripeProrationAlways
	}
	item := subscription.Items.Data[0]
	params := computeStripeTierPriceParams(config, item, update.to, proration)
	params.SetIdempotencyKey("compute_tier_change_" + attempt.AttemptId.String() + update.key)
	if update.priceAlone {
		params.Metadata = map[string]string{computeStripeMetadataTierStep: update.step}
		return params
	}
	metadata := computeStripeTierMetadata(request)
	metadata[computeStripeMetadataTier] = update.to.Tier.String()
	metadata[computeStripeMetadataTierFrom] = update.from
	metadata[computeStripeMetadataTierChange] = strconv.FormatInt(attempt.TimeMs, 10)
	metadata[computeStripeMetadataTierStep] = ""
	params.Metadata = metadata
	computeStripeTierRenews(params, subscription)
	switch {
	case paid == nil:
		params.BillingCycleAnchorNow = stripe.Bool(true)
		metadata[stripeMetadataNetworkId] = ""
		metadata[stripeMetadataProPayer] = ""
		metadata[stripeMetadataPlan] = ""
	case item.CurrentPeriodEnd != 0:
		// what the running period is paid at once this update is made
		if update.invoice {
			paid = update.to
		}
		metadata[computeStripeMetadataTierPaid] = paid.Tier.String()
		metadata[computeStripeMetadataTierPaidStart] = strconv.FormatInt(item.CurrentPeriodStart, 10)
		metadata[computeStripeMetadataTierPaidEnd] = strconv.FormatInt(item.CurrentPeriodEnd, 10)
	}
	return params
}

// An update of a tier subscription's one item to product's price a month.
func computeStripeTierPriceParams(config *ComputeStripeConfig, item *stripe.SubscriptionItem, product *sidecar.ComputeStoreProduct, proration string) *stripe.SubscriptionUpdateParams {
	return &stripe.SubscriptionUpdateParams{
		Items: []*stripe.SubscriptionUpdateItemParams{{
			ID: stripe.String(item.ID),
			PriceData: &stripe.SubscriptionUpdateItemPriceDataParams{
				Currency:    stripe.String(computeStripeCurrency),
				Product:     stripe.String(config.ProductId),
				UnitAmount:  stripe.Int64(product.PriceNanoUsd / computeStripeNanoUsdPerCent),
				TaxBehavior: stripe.String(computeStripeTaxExclusive),
				Recurring: &stripe.SubscriptionUpdateItemPriceDataRecurringParams{
					Interval: stripe.String(computeStripeIntervalMonth),
				},
			},
		}},
		ProrationBehavior: stripe.String(proration),
		PaymentBehavior:   stripe.String(computeStripePaymentBehaviorError),
	}
}

// Puts back the price of subscriptionId, networkId's tier, whose move past what its period was paid at was cut between
// its two updates (updateTier): the price of the tier its metadata names, which it renews as. It waits for a change
// under way; one that ended leaves no mark and nothing to do. While the second update may still run at Stripe, its
// answer lost, this is an error, and Stripe delivers the event again.
func (self *ComputeServerStripe) tierStepBack(ctx context.Context, client *stripe.Client, networkId server.Id, subscriptionId string) error {
	env := self.deps.Env()
	clock, err := env.Clock()
	if err != nil {
		return err
	}
	redis, err := env.Redis()
	if err != nil {
		return err
	}
	config, err := self.deps.Config()
	if err != nil {
		return err
	}
	lockCtx, cancel := context.WithTimeout(ctx, self.settings.RequestTimeout)
	defer cancel()
	unlock, err := sidecarmodel.ComputeTierLock(lockCtx, clock, redis, networkId, self.deps.Ledger.TierChangeLockTime, self.deps.Ledger.TierChangeLockPollTime)
	if err != nil {
		return err
	}
	defer unlock()
	// over before the lock lets another change in
	ctx, stop := context.WithTimeout(ctx, self.deps.Ledger.TierChangeTimeout)
	defer stop()
	subscription, err := client.V1Subscriptions.Retrieve(ctx, subscriptionId, nil)
	if err != nil {
		return fmt.Errorf("compute stripe: the tier's subscription %s: %w", subscriptionId, err)
	}
	step := subscription.Metadata[computeStripeMetadataTierStep]
	if step == "" || !computeStripeTierRuns(subscription, networkId) {
		return nil
	}
	stepMs, err := strconv.ParseInt(step, 10, 64)
	tier, ok := sidecar.ParseComputeTier(subscription.Metadata[computeStripeMetadataTier])
	product, sold := self.tierProduct(tier)
	if err != nil || !ok || !sold || subscription.Items == nil || len(subscription.Items.Data) != 1 || subscription.Items.Data[0] == nil {
		return fmt.Errorf("compute stripe: %s is between two tiers and names none to put back", subscriptionId)
	}
	if clock.Now().Sub(time.UnixMilli(stepMs)) < self.deps.Ledger.TierChangeLockTime {
		return fmt.Errorf("compute stripe: a move of %s to another tier may still be under way", subscriptionId)
	}
	// a repeat of the move must be one of its own: under the first one's key Stripe would answer its first update from
	// the kept answer, and invoice the second from the price put back here
	attempt, err := sidecarmodel.ComputeTierAttemptStanding(ctx, redis, networkId)
	if err != nil {
		return err
	}
	if attempt != nil && attempt.SubscriptionId == subscriptionId {
		if err := sidecarmodel.ComputeTierAttemptEnd(ctx, redis, networkId, attempt); err != nil {
			return err
		}
	}
	params := computeStripeTierPriceParams(config, subscription.Items.Data[0], product, computeStripeProrationNone)
	params.Metadata = map[string]string{computeStripeMetadataTierStep: ""}
	params.SetIdempotencyKey("compute_tier_step_back_" + subscriptionId + "_" + step)
	if _, err := client.V1Subscriptions.Update(ctx, subscriptionId, params); err != nil {
		return fmt.Errorf("compute stripe: put %s back to %s: %w", subscriptionId, tier.Name(), err)
	}
	glog.Infof("[compute]stripe: a move of %s was cut short, and it renews as %s again\n", subscriptionId, tier.Name())
	return nil
}

// Whether err is Stripe's answer that the object is gone or already in the state asked for.
func computeStripeGone(err error) bool {
	var stripeErr *stripe.Error
	return errors.As(err, &stripeErr) && (stripeErr.Code == stripe.ErrorCodeResourceMissing || stripeErr.HTTPStatusCode == 404)
}

// Whether Stripe's error says that the request changed nothing: a refusal of its own, and neither a request of the same key
// still running, a limit nor a key used before.
func computeStripeRefused(err error) (stripeErr *stripe.Error, refused bool) {
	if !errors.As(err, &stripeErr) || stripeErr.Type == stripe.ErrorTypeIdempotency {
		return stripeErr, false
	}
	switch stripeErr.HTTPStatusCode {
	case http.StatusBadRequest, http.StatusPaymentRequired, http.StatusForbidden, http.StatusNotFound:
		return stripeErr, true
	}
	return stripeErr, false
}

// Whether err is Stripe's answer to a refund of a charge that has gone back to its payer already: refunded whole, or taken
// back by their bank, after which Stripe refunds it no more.
func computeStripeGivenBack(err error) bool {
	var stripeErr *stripe.Error
	return errors.As(err, &stripeErr) && (stripeErr.Code == stripe.ErrorCodeChargeAlreadyRefunded || stripeErr.Code == stripe.ErrorCodeChargeDisputed)
}

// See sidecarcontroller.ComputeStripeRenew (and the file header).
func (self *ComputeServerStripe) CancelSubscription(ctx context.Context, subscriptionId string) error {
	client, err := self.client()
	if err != nil {
		return err
	}
	subscription, err := client.V1Subscriptions.Retrieve(ctx, subscriptionId, nil)
	if computeStripeGone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("compute stripe: the subscription %s: %w", subscriptionId, err)
	}
	if subscription.Status == stripe.SubscriptionStatusCanceled || subscription.Status == stripe.SubscriptionStatusIncompleteExpired {
		return nil
	}
	if _, err := client.V1Subscriptions.Cancel(ctx, subscriptionId, nil); err != nil && !computeStripeGone(err) {
		return fmt.Errorf("compute stripe: the cancel of %s: %w", subscriptionId, err)
	}
	return nil
}

// See sidecarcontroller.ComputeStripeRenew (and the file header).
func (self *ComputeServerStripe) DetachCard(ctx context.Context, paymentMethodId string) error {
	client, err := self.client()
	if err != nil {
		return err
	}
	method, err := client.V1PaymentMethods.Retrieve(ctx, paymentMethodId, nil)
	if computeStripeGone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("compute stripe: the card %s: %w", paymentMethodId, err)
	}
	if method.Customer == nil || method.Customer.ID == "" {
		return nil
	}
	if _, err := client.V1PaymentMethods.Detach(ctx, paymentMethodId, &stripe.PaymentMethodDetachParams{}); err != nil && !computeStripeGone(err) {
		return fmt.Errorf("compute stripe: the detach of %s: %w", paymentMethodId, err)
	}
	return nil
}

// Whether a payer may still buy, as server's roles hold them (§9.10): a Team's Owner or Billing admin, or a member whose
// own role gives billing, as the frame lets buy until CACL's compute:buy grant lands; in a personal network its one person, the Owner, whose member the
// network's own devices name. A role that does not read is an error, and the job charges nothing that run.
type ComputeServerPayers struct{}

var _ sidecarcontroller.ComputeAutoRenewPayers = ComputeServerPayers{}

// See sidecarcontroller.ComputeAutoRenewPayers.
func (self ComputeServerPayers) MayBuy(env operator.Env, ctx context.Context, networkId operator.Id, memberId operator.Id) (bool, error) {
	mayBuy := false
	var readErr error
	server.HandleError(func() {
		if !server.SidecarMg6Linked() || !model.NetworkIsTeam(ctx, networkId) {
			mayBuy = true
			return
		}
		access, ok := model.MemberRole(ctx, networkId, memberId)
		mayBuy = ok && access.Permits(model.RolePermissionBilling)
	}, func(err error) {
		readErr = err
	})
	if readErr != nil {
		return false, fmt.Errorf("compute stripe: the payer's role did not read: %w", readErr)
	}
	return mayBuy, nil
}

var installComputeAutoRenewOnce sync.Once

// Registers the process's Stripe for auto-renew, its payer check and the stores the other plans' work calls
// (compute_plan_stores.go) with sidecar/controller, once a process, with the
// ledger's keys the job hashes payers with: for the api's compute routes and webhook, and taskworker's
// compute_auto_renew. A second call does nothing.
func InstallComputeAutoRenew() {
	installComputeAutoRenewOnce.Do(func() {
		InstallComputeLedgerSecrets()
		sidecarcontroller.RegisterComputeTierEnclavePrice(computeServerTierEnclavePrice{})
		sidecarcontroller.RegisterComputeStripeRenew(computeStripeProcess())
		sidecarcontroller.RegisterComputePlanStores(NewComputeServerPlanStores(nil, nil, nil))
		sidecarcontroller.RegisterComputePaygoStripe(computeStripeProcess())
		sidecarcontroller.RegisterComputeAutoRenewPayers(ComputeServerPayers{})
	})
}

// A tier's or a top-up's metadata as the webhook reads it: the network, the payer and the tier or P; and a tier moved
// in place, the tier it replaced and when.
type computeStripeRenewal struct {
	networkId server.Id
	memberId  server.Id
	credits   int64
	tier      sidecar.ComputeTier
	from      sidecar.ComputeTier
	changed   time.Time
	// The month the change was made in, zero where the change wrote none.
	periodStart time.Time
	periodEnd   time.Time
}

// The renewal metadata names, refused where it is not compute's whole format, names another renewal, or what the
// settings do not sell: a top-up's pack is a positive count up to the largest pack, a tier one of the tiers.
func computeStripeRenewalOf(ledger *sidecarmodel.ComputeLedgerSettings, metadata map[string]string, renewal string) (*computeStripeRenewal, error) {
	if !computeStripeMarked(metadata) || metadata[computeStripeMetadataRenewal] != renewal {
		return nil, errors.New("compute stripe: not this renewal")
	}
	networkId, err := server.ParseId(metadata[computeStripeMetadataNetwork])
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the renewal's network: %w", err)
	}
	memberId, err := server.ParseId(metadata[computeStripeMetadataMember])
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the renewal's member: %w", err)
	}
	parsed := &computeStripeRenewal{networkId: networkId, memberId: memberId}
	switch renewal {
	case computeStripeRenewThreshold:
		parsed.credits, err = strconv.ParseInt(metadata[computeStripeMetadataPack], 10, 64)
		if err != nil || parsed.credits <= 0 || len(ledger.StripePackCredits) == 0 || slices.Max(ledger.StripePackCredits) < parsed.credits {
			return nil, fmt.Errorf("compute stripe: a top-up's pack")
		}
	case computeStripeRenewTier:
		tier, ok := sidecar.ParseComputeTier(metadata[computeStripeMetadataTier])
		if !ok {
			return nil, fmt.Errorf("compute stripe: a tier's word")
		}
		if _, ok := sidecar.ComputeStoreProductOfTier(sidecarcontroller.ComputeTierProductSettings(ledger), tier); !ok {
			return nil, fmt.Errorf("compute stripe: a tier no longer sold")
		}
		parsed.tier = tier
		if from, ok := sidecar.ParseComputeTier(metadata[computeStripeMetadataTierFrom]); ok {
			if changeMs, err := strconv.ParseInt(metadata[computeStripeMetadataTierChange], 10, 64); err == nil && 0 < changeMs {
				parsed.from = from
				parsed.changed = time.UnixMilli(changeMs).UTC()
			}
		}
		if start, err := strconv.ParseInt(metadata[computeStripeMetadataTierPaidStart], 10, 64); err == nil && 0 < start {
			parsed.periodStart = time.Unix(start, 0).UTC()
		}
		if end, err := strconv.ParseInt(metadata[computeStripeMetadataTierPaidEnd], 10, 64); err == nil && 0 < end {
			parsed.periodEnd = time.Unix(end, 0).UTC()
		}
	}
	return parsed, nil
}

// A tier's invoice as the webhook reads it.
type computeStripeInvoiceObject struct {
	Customer      json.RawMessage `json:"customer"`
	Id            string          `json:"id"`
	Subtotal      int64           `json:"subtotal"`
	Status        string          `json:"status"`
	AmountDue     *int64          `json:"amount_due"`
	AmountPaid    *int64          `json:"amount_paid"`
	Currency      string          `json:"currency"`
	BillingReason string          `json:"billing_reason"`
	// Stripe's page of it, where the payer confirms or pays it
	HostedInvoiceUrl string `json:"hosted_invoice_url"`
	// Its lines' periods: a renewal's line spans the month it pays for.
	Lines *struct {
		Data []*struct {
			Amount int64 `json:"amount"`
			Period *struct {
				Start int64 `json:"start"`
				End   int64 `json:"end"`
			} `json:"period"`
		} `json:"data"`
	} `json:"lines"`
	Parent *struct {
		SubscriptionDetails *struct {
			Metadata     map[string]string `json:"metadata"`
			Subscription json.RawMessage   `json:"subscription"`
		} `json:"subscription_details"`
	} `json:"parent"`
}

// Whether the invoice sells nothing: no line of it has an amount, as where a plan's next bill was moved. One that unused
// time paid for sells a month all the same.
func (self *computeStripeInvoiceObject) free() bool {
	if self.Lines == nil || self.Subtotal != 0 || (self.AmountPaid != nil && *self.AmountPaid != 0) {
		return false
	}
	for _, line := range self.Lines.Data {
		if line != nil && line.Amount != 0 {
			return false
		}
	}
	return true
}

// The renewals' events (see the file header), which compute's branch asks before its own: handled false where the
// event is no renewal of compute's.
func (self *ComputeServerStripe) renewWebhook(ctx context.Context, event *StripeWebhookArgs, object *computeStripeEventObject) (bool, error) {
	switch event.Type {
	case "payment_intent.succeeded", "payment_intent.amount_capturable_updated", "payment_intent.canceled", "payment_intent.payment_failed":
		if !computeStripeMarked(object.Metadata) || object.Metadata[computeStripeMetadataRenewal] == "" {
			return false, nil
		}
		if event.Type == "payment_intent.succeeded" {
			return true, self.topUpSucceeded(ctx, object.Id)
		}
		return true, nil
	case "checkout.session.completed":
		if !computeStripeMarked(object.Metadata) || object.Metadata[computeStripeMetadataRenewal] != computeStripeRenewTier {
			return false, nil
		}
		if err := self.monthlySubscribed(ctx, event.Data.Object); err != nil {
			return true, err
		}
		return true, self.tierPaidTwice(ctx, object.Metadata[computeStripeMetadataNetwork])
	case "invoice.paid", "invoice.payment_failed", "invoice.payment_action_required", "invoice.voided", "invoice.marked_uncollectible":
		invoice := &computeStripeInvoiceObject{}
		if err := json.Unmarshal(event.Data.Object, invoice); err != nil || invoice.Parent == nil || invoice.Parent.SubscriptionDetails == nil {
			return false, nil
		}
		details := invoice.Parent.SubscriptionDetails
		if !computeStripeMarked(details.Metadata) || details.Metadata[computeStripeMetadataRenewal] != computeStripeRenewTier {
			return false, nil
		}
		if !self.deps.Active() {
			// a plan's money waits for a process that can credit it
			return true, errComputeStripeInactive
		}
		subscriptionId := stripeIdFromRaw(details.Subscription)
		switch event.Type {
		case "invoice.paid":
			if err := self.monthlyPaid(ctx, invoice, subscriptionId); err != nil {
				return true, err
			}
			return true, self.tierPaidTwice(ctx, details.Metadata[computeStripeMetadataNetwork])
		case "invoice.payment_failed":
			if invoice.BillingReason == computeStripeBillingReasonUpdate {
				return true, nil
			}
			if err := sidecarcontroller.ComputeMonthlyPaymentFailed(self.deps.Env(), ctx, self.deps.Ledger, subscriptionId, invoice.Id, stripeHostedInvoiceUrlAllowed(invoice.HostedInvoiceUrl)); err != nil {
				return true, err
			}
			return true, self.tierUpdated(ctx, subscriptionId)
		case "invoice.payment_action_required":
			return true, self.monthlyUnconfirmed(ctx, invoice, subscriptionId)
		}
		return true, nil
	case "customer.subscription.updated", "customer.subscription.deleted":
		subscription := &struct {
			Id       string            `json:"id"`
			Metadata map[string]string `json:"metadata"`
		}{}
		if err := json.Unmarshal(event.Data.Object, subscription); err != nil || !computeStripeMarked(subscription.Metadata) ||
			subscription.Metadata[computeStripeMetadataRenewal] != computeStripeRenewTier {
			return false, nil
		}
		if !self.deps.Active() {
			return true, errComputeStripeInactive
		}
		if event.Type == "customer.subscription.updated" {
			if err := self.tierUpdated(ctx, subscription.Id); err != nil || !computeStripeEndTakenBack(event.Data.PreviousAttributes) {
				return true, err
			}
			networkId, err := server.ParseId(subscription.Metadata[computeStripeMetadataNetwork])
			if err != nil {
				return true, fmt.Errorf("compute stripe: the network of %s: %w", subscription.Id, err)
			}
			// Pro paid while the tier was set to end stood to follow it, and is beside one that renews now
			return true, self.endReplacedPro(ctx, networkId, subscription.Id)
		}
		return true, self.tierEnded(ctx, subscription.Id, subscription.Metadata[computeStripeMetadataNetwork])
	}
	return false, nil
}

// customer.subscription.deleted of a tier: the network's plan ends, and the tier it holds with it. A paid invoice records
// the tier before the Checkout's completion makes the plan's row, and that completion records nothing once the
// subscription has ended, so a tier no plan names is ended here, or the network would keep it for good.
func (self *ComputeServerStripe) tierEnded(ctx context.Context, subscriptionId string, networkIdText string) error {
	env := self.deps.Env()
	if err := sidecarcontroller.ComputeMonthlyEnded(env, ctx, self.deps.Ledger, subscriptionId); err != nil {
		return err
	}
	networkId, err := server.ParseId(networkIdText)
	if err != nil {
		// no network of ours holds it
		return nil
	}
	tier, err := sidecarmodel.ComputeTierGet(env, ctx, networkId)
	if err != nil {
		return fmt.Errorf("compute stripe: the tier of the ended %s: %w", subscriptionId, err)
	}
	if tier == nil || tier.Market != sidecarmodel.ComputeMarketStripe || tier.MarketRef != subscriptionId || tier.State == sidecarmodel.ComputeTierStateEnded {
		return nil
	}
	return sidecarcontroller.ComputeTierChanged(env, ctx, self.deps.Ledger, &sidecarcontroller.ComputeTierChange{
		NetworkId: networkId, Market: tier.Market, MarketRef: tier.MarketRef, Tier: sidecarcontroller.ComputeTierOfLevel(tier.Tier),
		PeriodStart: tier.PeriodStart, PeriodEnd: tier.PeriodEnd, State: sidecarmodel.ComputeTierStateEnded,
	})
}

// The end of an event that recorded networkId's tier under subscriptionId, which ran when the event looked. It may have
// ended since, and the word of its end, handled beside this event, found nothing to end: it is ended here.
func (self *ComputeServerStripe) tierEndedMeanwhile(ctx context.Context, networkId server.Id, subscriptionId string) error {
	client, err := self.client()
	if err != nil {
		return err
	}
	ended, err := computeStripeTierEnded(ctx, client, subscriptionId)
	if err != nil || !ended {
		return err
	}
	return self.tierEnded(ctx, subscriptionId, networkId.String())
}

// The state of a tier's subscription as Stripe holds it, 0 for one that runs no more or not yet, whose own events say
// so. A cancellation set for later than its item's period leaves that period's renewal.
func computeStripeTierState(subscription *stripe.Subscription) sidecarmodel.ComputeTierState {
	switch subscription.Status {
	case stripe.SubscriptionStatusPastDue:
		return sidecarmodel.ComputeTierStateRetry
	case stripe.SubscriptionStatusActive, stripe.SubscriptionStatusTrialing:
	default:
		return 0
	}
	ending := subscription.CancelAtPeriodEnd
	if subscription.CancelAt != 0 && subscription.Items != nil {
		for _, item := range subscription.Items.Data {
			ending = ending || item != nil && subscription.CancelAt <= item.CurrentPeriodEnd
		}
	}
	if ending {
		return sidecarmodel.ComputeTierStateEnding
	}
	return sidecarmodel.ComputeTierStateActive
}

// Whether an update whose previous_attributes are previous took back or moved the end its subscription was set to.
func computeStripeEndTakenBack(previous json.RawMessage) bool {
	before := &struct {
		CancelAtPeriodEnd bool  `json:"cancel_at_period_end"`
		CancelAt          int64 `json:"cancel_at"`
	}{}
	return 0 < len(previous) && json.Unmarshal(previous, before) == nil && (before.CancelAtPeriodEnd || before.CancelAt != 0)
}

// customer.subscription.updated of a tier, and the end of each event that records one (see the file header): whether the
// subscription renews and the tier its metadata names, which a change of tier writes with it. Events come late, in any
// order and several at once, so what it records is the subscription read now, never the event's copy, and it reads
// again once it has recorded: a change made since its first read may have been recorded meanwhile by its own event, and
// must not stay overwritten with what came before it. A cut move is put back once for each event. A mark that stands all
// the same, as one written by hand at Stripe can, ends the event with an error, and Stripe delivers it again later.
func (self *ComputeServerStripe) tierUpdated(ctx context.Context, subscriptionId string) error {
	client, err := self.client()
	if err != nil {
		return err
	}
	recorded, recordedTier := sidecarmodel.ComputeTierState(0), sidecar.ComputeTier(0)
	steppedBack := false
	for {
		subscription, err := client.V1Subscriptions.Retrieve(ctx, subscriptionId, nil)
		if computeStripeGone(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("compute stripe: the tier's subscription %s: %w", subscriptionId, err)
		}
		state := computeStripeTierState(subscription)
		tier, _ := sidecar.ParseComputeTier(subscription.Metadata[computeStripeMetadataTier])
		if state == 0 || (state == recorded && tier == recordedTier) {
			return nil
		}
		if subscription.Metadata[computeStripeMetadataTierStep] != "" {
			if steppedBack {
				// asked again at once, Stripe would give the same answer until this event's time is up
				return fmt.Errorf("compute stripe: %s is marked as between two tiers after its move was put back", subscriptionId)
			}
			steppedBack = true
			networkId, err := server.ParseId(subscription.Metadata[computeStripeMetadataNetwork])
			if err != nil {
				return fmt.Errorf("compute stripe: the network of %s: %w", subscriptionId, err)
			}
			if err := self.tierStepBack(ctx, client, networkId, subscriptionId); err != nil {
				return err
			}
			continue
		}
		if err := sidecarcontroller.ComputeMonthlyStateChanged(self.deps.Env(), ctx, self.deps.Ledger, subscriptionId, state, tier); err != nil {
			return err
		}
		if state == sidecarmodel.ComputeTierStateActive {
			// a change from the next renewal whose own record was lost
			if err := self.tierWaitsRecord(ctx, subscription); err != nil {
				return err
			}
		}
		recorded, recordedTier = state, tier
	}
}

// The payer hash of intent's card, nil where it has none or the ledger holds no key.
func (self *ComputeServerStripe) payerHashOf(intent *stripe.PaymentIntent) ([]byte, error) {
	fingerprint := computeStripeFingerprint(intent)
	if fingerprint == "" {
		return nil, nil
	}
	payerHash, err := sidecarcontroller.ComputePayerHash(self.deps.Secrets(), sidecarcontroller.ComputePayerStripeCard, fingerprint)
	if errors.Is(err, sidecarcontroller.ErrComputeLedgerSecretsUnset) {
		// unkeyed, the money is final all the same: credited, counted to no payer
		return nil, nil
	}
	return payerHash, err
}

// Refunds intent's payment of a closed account, which credits nothing (§9.5), under a key of its id. A charge that has
// gone back to its payer already is done with: failed, its event would come again until Stripe gives it up.
func (self *ComputeServerStripe) refundClosed(ctx context.Context, client *stripe.Client, intentId string) error {
	sidecarcontroller.ComputeRaiseAlarm(self.deps.Env(), ComputeAlarmPurchaseClosedRefunded)
	params := &stripe.RefundCreateParams{
		PaymentIntent: stripe.String(intentId),
		Metadata:      map[string]string{ComputeStripeMetadataRefund: "closed"},
	}
	params.SetIdempotencyKey("compute_refund_closed_" + intentId)
	if _, err := client.V1Refunds.Create(ctx, params); err != nil && !computeStripeGivenBack(err) {
		return fmt.Errorf("compute stripe: the refund of %s: %w", intentId, err)
	}
	return nil
}

// payment_intent.succeeded of a top-up (see the file header).
func (self *ComputeServerStripe) topUpSucceeded(ctx context.Context, intentId string) error {
	if !self.deps.Active() {
		return errComputeStripeInactive
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	intent, err := self.intent(ctx, client, intentId)
	if err != nil {
		return err
	}
	if intent.Status != stripe.PaymentIntentStatusSucceeded {
		return nil
	}
	env := self.deps.Env()
	renewal, err := computeStripeRenewalOf(self.deps.Ledger, intent.Metadata, computeStripeRenewThreshold)
	if err != nil || intent.Currency != stripe.Currency(computeStripeCurrency) || intent.AmountReceived < renewal.credits*computeStripeCentsPerCredit {
		// taken, and nothing of ours names what it bought: a person refunds it; a retry does no better
		sidecarcontroller.ComputeRaiseAlarm(env, ComputeAlarmPurchaseMismatch)
		glog.Errorf("[compute]stripe top-up %s names no top-up of ours\n", intent.ID)
		return nil
	}
	payerHash, err := self.payerHashOf(intent)
	if err != nil {
		return err
	}
	_, err = sidecarcontroller.ComputeTopUpCredit(env, ctx, self.deps.Ledger, &sidecarcontroller.ComputeTopUpCreditRequest{
		NetworkId: renewal.networkId, PaymentIntentId: intent.ID,
		AmountNanoUsd: renewal.credits * sidecarmodel.ComputeCreditNanoUsd, PayerHash: payerHash,
	})
	if errors.Is(err, sidecarcontroller.ErrComputeAccountClosed) {
		return self.refundClosed(ctx, client, intent.ID)
	}
	if err != nil {
		return err
	}
	computeStripeSetBilledRegion(ctx, renewal.networkId, intent)
	return self.lotWentBackBefore(ctx, client, intent.ID)
}

// Whether subscriptionId has ended at Stripe for good. An event of it that comes late, or a second time, would put it in
// the place of the plan bought since, and cancel that.
func computeStripeTierEnded(ctx context.Context, client *stripe.Client, subscriptionId string) (bool, error) {
	subscription, err := client.V1Subscriptions.Retrieve(ctx, subscriptionId, nil)
	if computeStripeGone(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("compute stripe: the tier's subscription %s: %w", subscriptionId, err)
	}
	return stripeSubscriptionTerminal(string(subscription.Status)), nil
}

// checkout.session.completed of a tier (see the file header): the subscription recorded, then the network's Pro
// subscriptions on Stripe replaced.
func (self *ComputeServerStripe) monthlySubscribed(ctx context.Context, raw json.RawMessage) error {
	session := &struct {
		Mode         string            `json:"mode"`
		Metadata     map[string]string `json:"metadata"`
		Subscription json.RawMessage   `json:"subscription"`
		Customer     json.RawMessage   `json:"customer"`
	}{}
	if err := json.Unmarshal(raw, session); err != nil || session.Mode != computeStripeSessionModeSubsc {
		return nil
	}
	if !self.deps.Active() {
		return errComputeStripeInactive
	}
	env := self.deps.Env()
	renewal, err := computeStripeRenewalOf(self.deps.Ledger, session.Metadata, computeStripeRenewTier)
	subscriptionId, customerId := stripeIdFromRaw(session.Subscription), stripeIdFromRaw(session.Customer)
	if err != nil || subscriptionId == "" || customerId == "" {
		sidecarcontroller.ComputeRaiseAlarm(env, ComputeAlarmPurchaseMismatch)
		return nil
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	ended, err := computeStripeTierEnded(ctx, client, subscriptionId)
	if err != nil {
		return err
	}
	if ended {
		// a delivery before this one may have recorded the plan and got no further, the word of its end come and gone
		// meanwhile: a repeat is the last to look at it
		return self.tierEnded(ctx, subscriptionId, renewal.networkId.String())
	}
	err = sidecarcontroller.ComputeMonthlySubscribed(env, ctx, self.deps.Ledger, &sidecarcontroller.ComputeMonthlySubscription{
		NetworkId: renewal.networkId, PayerMemberId: renewal.memberId, Tier: renewal.tier,
		StripeCustomerId: customerId, StripeSubscriptionId: subscriptionId,
	})
	if err != nil {
		return err
	}
	if err := self.replacePro(ctx, renewal.networkId); err != nil {
		return err
	}
	if err := self.endReplacedPro(ctx, renewal.networkId, subscriptionId); err != nil {
		return err
	}
	if err := self.tierUpdated(ctx, subscriptionId); err != nil {
		return err
	}
	return self.tierEndedMeanwhile(ctx, renewal.networkId, subscriptionId)
}

// Cancels networkId's Pro subscriptions on Stripe at once, Stripe prorating the unused part as the customer's credit,
// since the tier includes Pro (§48.6): every subscription Pro's checkout made for the network (its network_id
// metadata), live and none of compute's. One gone or cancelled already is no error; a delivery after the first finds
// none live.
func (self *ComputeServerStripe) replacePro(ctx context.Context, networkId server.Id) error {
	client, err := self.client()
	if err != nil {
		return err
	}
	params := &stripe.SubscriptionSearchParams{}
	params.Query = fmt.Sprintf("metadata['%s']:'%s'", stripeMetadataNetworkId, networkId)
	for subscription, err := range client.V1Subscriptions.Search(ctx, params).All(ctx) {
		if err != nil {
			return fmt.Errorf("compute stripe: the Pro subscriptions of %s: %w", networkId, err)
		}
		if !computeStripeProSubscription(subscription, networkId) {
			continue
		}
		if err := self.replaceProSubscription(ctx, client, networkId, subscription.ID); err != nil {
			return err
		}
	}
	return nil
}

// Cancels subscriptionId as replacePro does, where Stripe holds it now as a live Pro of networkId's.
func (self *ComputeServerStripe) replaceProSubscription(ctx context.Context, client *stripe.Client, networkId server.Id, subscriptionId string) error {
	current, err := client.V1Subscriptions.Retrieve(ctx, subscriptionId, nil)
	if computeStripeGone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("compute stripe: verify replaced Pro: %w", err)
	}
	if !computeStripeProSubscription(current, networkId) {
		return nil
	}
	cancel := &stripe.SubscriptionCancelParams{
		InvoiceNow: stripe.Bool(true), Prorate: stripe.Bool(true),
		CancellationDetails: &stripe.SubscriptionCancelCancellationDetailsParams{Comment: stripe.String(computeStripeProReplaced)},
	}
	if _, err := client.V1Subscriptions.Cancel(ctx, subscriptionId, cancel); err != nil && !computeStripeGone(err) {
		return fmt.Errorf("compute stripe: the replaced Pro subscription %s: %w", subscriptionId, err)
	}
	glog.Infof("[compute]stripe: %s's tier replaced its Pro subscription %s, prorated\n", networkId, subscriptionId)
	return nil
}

// invoice.paid of a Pro subscription, once Pro's own handler has credited it, where the network's tier renews on Stripe
// (§48.6). Pro paid for since the tier began, on a page of Pro's Checkout left open, is a payment for what the tier
// includes: it is cancelled and refunded whole, on its own customer, whose credit would pay for nothing, and the window its
// invoice opened ends. Pro from before that the tier missed is replaced as replacePro does, and one replaced before whose
// invoice is credited late has its window ended (settlePro).
func (self *ComputeServerStripe) proPaid(ctx context.Context, event *StripeWebhookArgs) error {
	if event == nil || event.Data == nil || !self.deps.Active() {
		return nil
	}
	invoice := &computeStripeInvoiceObject{}
	if err := json.Unmarshal(event.Data.Object, invoice); err != nil || invoice.Parent == nil || invoice.Parent.SubscriptionDetails == nil {
		return nil
	}
	details := invoice.Parent.SubscriptionDetails
	networkId, err := server.ParseId(details.Metadata[stripeMetadataNetworkId])
	subscriptionId := stripeIdFromRaw(details.Subscription)
	if err != nil || subscriptionId == "" || computeStripeMarked(details.Metadata) || stripeTeamMarked(details.Metadata) {
		return nil
	}
	tier, err := self.tierBesidePro(ctx, networkId)
	if err != nil || tier == nil {
		return err
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	pro, err := client.V1Subscriptions.Retrieve(ctx, subscriptionId, nil)
	if computeStripeGone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("compute stripe: the Pro paid beside a tier %s: %w", subscriptionId, err)
	}
	if _, err := self.settlePro(ctx, client, networkId, tier, pro); err != nil {
		return err
	}
	return self.endReplacedPro(ctx, networkId, tier.MarketRef)
}

// networkId's tier where it renews on Stripe, so no Pro there is paid beside it. Nil for none, for one that is ending,
// which leaves the Pro bought to follow it, and for one a store sells, beside which its person cancels Pro.
func (self *ComputeServerStripe) tierBesidePro(ctx context.Context, networkId server.Id) (*sidecarmodel.ComputeTier, error) {
	tier, err := sidecarmodel.ComputeTierGet(self.deps.Env(), ctx, networkId)
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the tier beside a paid Pro: %w", err)
	}
	if tier == nil || tier.Market != sidecarmodel.ComputeMarketStripe ||
		(tier.State != sidecarmodel.ComputeTierStateActive && tier.State != sidecarmodel.ComputeTierStateRetry) {
		return nil, nil
	}
	return tier, nil
}

// Settles pro, a Pro subscription of networkId's, beside tier, nil for one that leaves Pro alone, and answers whether the
// tier took its place, so what it paid for ends. A live one paid before the tier began is replaced as replacePro does.
// One paid since paid for what the tier includes: it is cancelled and given back whole. One cancelled so before may not
// have come to the refund, and is given back again, which gives nothing twice. When each was paid is what Stripe holds,
// pro's latest invoice and the anchor of the tier's months: the tier's row moves on with every month, and an event may
// come days after its payment. A payer may write any comment on a cancellation of their own, so it is not enough alone.
func (self *ComputeServerStripe) settlePro(ctx context.Context, client *stripe.Client, networkId server.Id, tier *sidecarmodel.ComputeTier, pro *stripe.Subscription) (bool, error) {
	live, comment := computeStripeProSubscription(pro, networkId), ""
	if pro.CancellationDetails != nil {
		comment = pro.CancellationDetails.Comment
	}
	if !live && comment == computeStripeProReplaced {
		return true, nil
	}
	if tier == nil || (!live && comment != computeStripeProBeside) {
		return false, nil
	}
	began, paid := tier.PeriodStart, time.Unix(pro.Created, 0)
	subscription, err := client.V1Subscriptions.Retrieve(ctx, tier.MarketRef, nil)
	if err != nil && !computeStripeGone(err) {
		return false, fmt.Errorf("compute stripe: the tier beside a paid Pro %s: %w", tier.MarketRef, err)
	}
	if err == nil && subscription.BillingCycleAnchor != 0 {
		began = time.Unix(subscription.BillingCycleAnchor, 0)
	}
	invoice := (*stripe.Invoice)(nil)
	if pro.LatestInvoice != nil && pro.LatestInvoice.ID != "" {
		invoice, err = client.V1Invoices.Retrieve(ctx, pro.LatestInvoice.ID, nil)
		if err != nil {
			return false, fmt.Errorf("compute stripe: the invoice of the Pro paid beside a tier %s: %w", pro.ID, err)
		}
		if invoice.StatusTransitions != nil && invoice.StatusTransitions.PaidAt != 0 {
			paid = time.Unix(invoice.StatusTransitions.PaidAt, 0)
		}
	}
	if paid.Before(began) {
		if !live {
			// given back beside a tier before this one, or its payer's own words: what it paid for stays
			return false, nil
		}
		return true, self.replaceProSubscription(ctx, client, networkId, pro.ID)
	}
	if live {
		cancel := &stripe.SubscriptionCancelParams{
			InvoiceNow: stripe.Bool(false), Prorate: stripe.Bool(false),
			CancellationDetails: &stripe.SubscriptionCancelCancellationDetailsParams{Comment: stripe.String(computeStripeProBeside)},
		}
		if _, err := client.V1Subscriptions.Cancel(ctx, pro.ID, cancel); err != nil {
			return false, fmt.Errorf("compute stripe: the Pro paid beside a tier %s: %w", pro.ID, err)
		}
	}
	if err := self.giveBackPro(ctx, client, pro, invoice); err != nil {
		return false, err
	}
	glog.Infof("[compute]stripe: Pro %s, paid beside %s's tier, is given back\n", pro.ID, networkId)
	return true, nil
}

// Gives back what invoice took for pro, nil for none: from its payer's card, refunded, and from the credit Stripe held for
// them, which is theirs again. A trial's first invoice took neither. Made again it gives back nothing more: a refunded
// charge says so, as one its payer's bank took back does, and the credit given back names its invoice, since Stripe may
// forget a key within the days an event comes again.
func (self *ComputeServerStripe) giveBackPro(ctx context.Context, client *stripe.Client, pro *stripe.Subscription, invoice *stripe.Invoice) error {
	if invoice == nil || invoice.Status != stripe.InvoiceStatusPaid {
		return nil
	}
	if 0 < invoice.AmountPaid {
		intentId, err := self.invoiceIntent(ctx, client, invoice.ID)
		if err != nil {
			return err
		}
		if intentId == "" {
			return fmt.Errorf("compute stripe: the paid invoice %s lists no payment yet", invoice.ID)
		}
		params := &stripe.RefundCreateParams{
			PaymentIntent: stripe.String(intentId),
			Metadata:      map[string]string{ComputeStripeMetadataRefund: "pro"},
		}
		params.SetIdempotencyKey("compute_refund_pro_" + intentId)
		if _, err := client.V1Refunds.Create(ctx, params); err != nil && !computeStripeGivenBack(err) {
			return fmt.Errorf("compute stripe: the refund of the Pro paid beside a tier %s: %w", intentId, err)
		}
	}
	// a balance below nothing is what Stripe owes the customer, so what the invoice took of it raised it
	credit := invoice.EndingBalance - invoice.StartingBalance
	if credit <= 0 || pro.Customer == nil || pro.Customer.ID == "" {
		return nil
	}
	listParams := &stripe.CustomerBalanceTransactionListParams{Customer: stripe.String(pro.Customer.ID)}
	for given, err := range client.V1CustomerBalanceTransactions.List(ctx, listParams).All(ctx) {
		if err != nil {
			return fmt.Errorf("compute stripe: the credit of the Pro paid beside a tier %s: %w", pro.ID, err)
		}
		if given.Metadata[ComputeStripeMetadataRefund] == invoice.ID {
			return nil
		}
	}
	params := &stripe.CustomerBalanceTransactionCreateParams{
		Customer: stripe.String(pro.Customer.ID),
		Amount:   stripe.Int64(-credit),
		Currency: stripe.String(string(invoice.Currency)),
		Metadata: map[string]string{ComputeStripeMetadataRefund: invoice.ID},
	}
	params.SetIdempotencyKey("compute_refund_pro_credit_" + invoice.ID)
	if _, err := client.V1CustomerBalanceTransactions.Create(ctx, params); err != nil {
		return fmt.Errorf("compute stripe: the credit of the Pro paid beside a tier %s: %w", pro.ID, err)
	}
	return nil
}

// Ends the Pro networkId's tier replaced on Stripe, once the tier's own Pro is open, so there is no gap (§48.6). Its
// unused part is the payer's credit, which pays for the tier, so a window left open to the old period's end would give
// the network the same months of Pro again once the tier is cancelled. The replaced Pro is the subscription moved in
// place, tierSubscriptionId itself, or one cancelled for the tier, which the cancellation's comment names. One that
// still runs was paid for when no tier was recorded yet, between a tier's Checkout and its first invoice, or before
// Stripe's index had it, or while the tier was set to end: nothing else would look at it again, so it is settled here
// (settlePro). Pro its payer cancelled keeps the period paid for, and so does another store's or a coin's. Whichever of
// the tier's two events comes last ends it, and a repeat finds nothing open.
func (self *ComputeServerStripe) endReplacedPro(ctx context.Context, networkId server.Id, tierSubscriptionId string) error {
	invoiceIds, tierPro := []string{}, false
	for _, renewal := range model.GetActiveSubscriptionRenewals(ctx, networkId, model.SubscriptionTypeSupporter) {
		switch renewal.Market {
		case model.SubscriptionMarketComputeTier:
			tierPro = true
		case model.SubscriptionMarketStripe:
			if renewal.TransactionId != "" {
				invoiceIds = append(invoiceIds, renewal.TransactionId)
			}
		}
	}
	if !tierPro || len(invoiceIds) == 0 {
		return nil
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	tier, err := self.tierBesidePro(ctx, networkId)
	if err != nil {
		return err
	}
	replaced := []string{}
	for _, invoiceId := range invoiceIds {
		invoice, err := client.V1Invoices.Retrieve(ctx, invoiceId, nil)
		if computeStripeGone(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("compute stripe: the replaced Pro's invoice %s: %w", invoiceId, err)
		}
		if invoice.Parent == nil || invoice.Parent.SubscriptionDetails == nil || invoice.Parent.SubscriptionDetails.Subscription == nil {
			continue
		}
		proId := invoice.Parent.SubscriptionDetails.Subscription.ID
		if proId != tierSubscriptionId {
			pro, err := client.V1Subscriptions.Retrieve(ctx, proId, nil)
			if computeStripeGone(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("compute stripe: the replaced Pro subscription %s: %w", proId, err)
			}
			settled, err := self.settlePro(ctx, client, networkId, tier, pro)
			if err != nil {
				return err
			}
			if !settled {
				continue
			}
		}
		replaced = append(replaced, invoiceId)
	}
	server.HandleError(func() {
		ended := model.EndReconciledEntitlementForTransactions(ctx, model.SubscriptionMarketStripe, replaced, server.NowUtc())
		if 0 < len(ended) {
			glog.Infof("[compute]stripe: %s's tier replaced the Pro that %v paid for\n", networkId, replaced)
		}
	}, func(endErr error) {
		err = fmt.Errorf("compute stripe: the end of %s's replaced Pro: %w", networkId, endErr)
	})
	return err
}

// The PaymentIntent that paid invoiceId: its paid payment's, "" where none is listed yet.
func (self *ComputeServerStripe) invoiceIntent(ctx context.Context, client *stripe.Client, invoiceId string) (string, error) {
	params := &stripe.InvoicePaymentListParams{Invoice: stripe.String(invoiceId)}
	for payment, err := range client.V1InvoicePayments.List(ctx, params).All(ctx) {
		if err != nil {
			return "", fmt.Errorf("compute stripe: the payments of %s: %w", invoiceId, err)
		}
		if payment.Status == "paid" && payment.Payment != nil && payment.Payment.PaymentIntent != nil && payment.Payment.PaymentIntent.ID != "" {
			return payment.Payment.PaymentIntent.ID, nil
		}
	}
	return "", nil
}

// The billing period a tier's invoice pays for: its line's, the one with the latest end.
func computeStripeInvoicePeriod(invoice *computeStripeInvoiceObject) (time.Time, time.Time, int64) {
	var start, end, amount int64
	if invoice.Lines != nil {
		for _, line := range invoice.Lines.Data {
			if line != nil && line.Amount > 0 && line.Period != nil && line.Period.Start < line.Period.End && end < line.Period.End {
				start, end, amount = line.Period.Start, line.Period.End, line.Amount
			}
		}
	}
	if end == 0 {
		return time.Time{}, time.Time{}, 0
	}
	return time.Unix(start, 0).UTC(), time.Unix(end, 0).UTC(), amount
}

// invoice.payment_action_required of a tier (see the file header). The payer confirms a first month or a change where
// they bought it. A renewal they aren't there for, and it is unpaid until they confirm it: as a failed one, unless it
// was paid since.
func (self *ComputeServerStripe) monthlyUnconfirmed(ctx context.Context, invoice *computeStripeInvoiceObject, subscriptionId string) error {
	if invoice.BillingReason != stripeBillingReasonSubscriptionCycle {
		return nil
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	current, err := client.V1Invoices.Retrieve(ctx, invoice.Id, nil)
	if err != nil {
		return fmt.Errorf("compute stripe: the unconfirmed invoice %s: %w", invoice.Id, err)
	}
	if current.Status != stripe.InvoiceStatusOpen {
		return nil
	}
	return sidecarcontroller.ComputeMonthlyPaymentFailed(self.deps.Env(), ctx, self.deps.Ledger, subscriptionId, invoice.Id, stripeHostedInvoiceUrlAllowed(invoice.HostedInvoiceUrl))
}

// invoice.paid of a tier (see the file header).
func (self *ComputeServerStripe) monthlyPaid(ctx context.Context, invoice *computeStripeInvoiceObject, subscriptionId string) error {
	env := self.deps.Env()
	if invoice.free() {
		return nil
	}
	renewal, err := computeStripeRenewalOf(self.deps.Ledger, invoice.Parent.SubscriptionDetails.Metadata, computeStripeRenewTier)
	periodStart, periodEnd, periodPrice := computeStripeInvoicePeriod(invoice)
	if err != nil || invoice.Id == "" || invoice.Currency != computeStripeCurrency || periodPrice <= 0 {
		sidecarcontroller.ComputeRaiseAlarm(env, ComputeAlarmPurchaseMismatch)
		glog.Errorf("[compute]stripe invoice %s names no tier of ours\n", invoice.Id)
		return nil
	}
	update := invoice.BillingReason == computeStripeBillingReasonUpdate
	if !update {
		// a month's tier is the one whose price it paid: Stripe charges a renewal's invoice about an hour after the
		// month begins and copies the subscription's metadata then, so a tier moved to meanwhile is not what it paid
		for _, sold := range sidecar.ComputeStoreProducts(sidecarcontroller.ComputeTierProductSettings(self.deps.Ledger)) {
			if sold.PriceNanoUsd == periodPrice*computeStripeNanoUsdPerCent && sold.Tier.String() != "" {
				renewal.tier = sold.Tier
			}
		}
	}
	product, _ := self.tierProduct(renewal.tier)
	fromPro := update && invoice.Parent.SubscriptionDetails.Metadata[computeStripeMetadataTierFrom] == computeStripeFromPro
	upgrade := update && !fromPro
	priceCents := product.PriceNanoUsd / computeStripeNanoUsdPerCent
	if (!update && invoice.Subtotal < priceCents) || (fromPro && periodPrice != priceCents) {
		sidecarcontroller.ComputeRaiseAlarm(env, ComputeAlarmPurchaseMismatch)
		glog.Errorf("[compute]stripe invoice %s pays less than its tier\n", invoice.Id)
		return nil
	}
	amount := int64(0)
	if upgrade {
		// an upgrade's prorated invoice: the two tiers' difference for the rest of the month, as it charged
		if renewal.from == 0 || renewal.changed.IsZero() {
			sidecarcontroller.ComputeRaiseAlarm(env, ComputeAlarmPurchaseMismatch)
			glog.Errorf("[compute]stripe invoice %s changes a tier from none named\n", invoice.Id)
			return nil
		}
		amount, err = self.tierUpgradeGrant(env, ctx, renewal, periodEnd, invoice.Subtotal)
		if err != nil {
			return err
		}
		if amount <= 0 {
			return nil
		}
	}
	client, err := self.client()
	if err != nil {
		return err
	}
	// Stripe may apply unused yearly Pro time to this invoice and the next
	// ones. With nothing due, there is no PaymentIntent to wait for. The
	// invoice id itself is unique, and never the target of a card refund.
	creditPaid := invoice.Status == "paid" && invoice.AmountDue != nil && *invoice.AmountDue == 0 && invoice.AmountPaid != nil && *invoice.AmountPaid == 0
	paymentRef := invoice.Id
	var payerHash []byte
	// nil where credit paid the whole invoice, which says nothing of where the money came from
	var paid *stripe.PaymentIntent
	if !creditPaid {
		paymentRef, err = self.invoiceIntent(ctx, client, invoice.Id)
		if err != nil {
			return err
		}
		if paymentRef == "" {
			return fmt.Errorf("compute stripe: the paid invoice %s lists no payment yet", invoice.Id)
		}
		intent, err := self.intent(ctx, client, paymentRef)
		if err != nil {
			return err
		}
		payerHash, err = self.payerHashOf(intent)
		if err != nil {
			return err
		}
		paid = intent
	}
	ended, err := computeStripeTierEnded(ctx, client, subscriptionId)
	if err != nil {
		return err
	}
	if fromPro {
		// There is no checkout.session.completed for a move. The paid invoice
		// carries the same customer and the subscription's new payer metadata.
		customer := stripeIdFromRaw(invoice.Customer)
		if customer == "" || subscriptionId == "" {
			return errors.New("compute stripe: Pro change has no customer or subscription")
		}
		if !ended {
			err := sidecarcontroller.ComputeMonthlySubscribed(env, ctx, self.deps.Ledger, &sidecarcontroller.ComputeMonthlySubscription{
				NetworkId: renewal.networkId, PayerMemberId: renewal.memberId, Tier: renewal.tier,
				StripeCustomerId: customer, StripeSubscriptionId: subscriptionId,
			})
			if err != nil {
				return err
			}
		}
		// a renewal of Pro that failed before the move is owed no more, and nothing of Pro's reads this subscription again
		stripeResolveSubscriptionPaymentFailuresFunc(ctx, subscriptionId, model.StripeInvoicePaymentFailureResolveSubscriptionEnded, stripeDunningNow())
	}
	grant := &sidecarcontroller.ComputeMonthlyGrantRequest{
		NetworkId: renewal.networkId, PaymentIntentId: paymentRef, Tier: renewal.tier, AmountNanoUsd: amount, PayerHash: payerHash,
		SubscriptionId: subscriptionId, PeriodStart: periodStart, PeriodEnd: periodEnd,
		GrantSettings: self.deps.TierGrant, EnclavePrice: self.deps.TierEnclavePrice,
	}
	if ended {
		// its end has come and gone: the period would stand as the network's plan with nothing left to end it
		grant.SubscriptionId, grant.PeriodStart, grant.PeriodEnd = "", time.Time{}, time.Time{}
	}
	_, _, err = sidecarcontroller.ComputeMonthlyGrant(env, ctx, self.deps.Ledger, grant)
	if errors.Is(err, sidecarcontroller.ErrComputeAccountClosed) {
		if subscriptionId != "" {
			if err := self.CancelSubscription(ctx, subscriptionId); err != nil {
				return err
			}
		}
		if creditPaid {
			return nil
		}
		return self.refundClosed(ctx, client, paymentRef)
	}
	if err != nil {
		return err
	}
	computeStripeSetBilledRegion(ctx, renewal.networkId, paid)
	// last, once all that the invoice brings stands: its payment may have gone back before, and then takes with it what
	// its own event would have. What credit paid took nothing that could go back
	wentBack := func() error {
		if paid == nil {
			return nil
		}
		return self.lotWentBackBefore(ctx, client, paymentRef)
	}
	// the period's Pro, after its grant, once by the invoice's id; an upgrade's invoice keeps the period its renewal
	// granted, which already holds Pro
	if upgrade {
		if err := self.tierEndedMeanwhile(ctx, renewal.networkId, subscriptionId); err != nil {
			return err
		}
		return wentBack()
	}
	_, err = ComputeTierGrantPro(ctx, self.deps.TierPro, &ComputeTierProPeriod{
		NetworkId: renewal.networkId, Tier: renewal.tier, StartTime: periodStart, PaidEndTime: periodEnd,
		Grace: self.deps.TierPro.StripeGrace, TransactionId: invoice.Id, PurchaseToken: subscriptionId,
	})
	if err != nil {
		return err
	}
	if err := self.endReplacedPro(ctx, renewal.networkId, subscriptionId); err != nil {
		return err
	}
	if err := self.tierUpdated(ctx, subscriptionId); err != nil {
		return err
	}
	if err := self.tierEndedMeanwhile(ctx, renewal.networkId, subscriptionId); err != nil {
		return err
	}
	return wentBack()
}

// What an upgrade's prorated invoice credits: the two tiers' difference for the part of the month, ending periodEnd,
// from the change on, which is the part of their prices' difference it charged (ComputeTierRestOfMonth). Stripe charges
// from the price it finds, and the metadata names the one the change read: another device's change that landed between
// them was charged on an invoice of its own. So the tier left is the one whose difference comes nearest subtotal, the
// invoice's in cents, and an invoice of nothing, for a tier charged already, credits nothing.
func (self *ComputeServerStripe) tierUpgradeGrant(env operator.Env, ctx context.Context, renewal *computeStripeRenewal, periodEnd time.Time, subtotal int64) (int64, error) {
	product, _ := self.tierProduct(renewal.tier)
	fromProduct, ok := self.tierProduct(renewal.from)
	if !ok {
		return 0, nil
	}
	periodStart := renewal.periodStart
	if periodStart.IsZero() || (!renewal.periodEnd.IsZero() && !renewal.periodEnd.Equal(periodEnd)) {
		// a change that wrote none, or read the month before: a calendar month, which one ending on a short month's last day
		// can miss by days
		periodStart = computePlayMonths(periodEnd, -1)
	}
	period, rest := int64(periodEnd.Sub(periodStart)), int64(periodEnd.Sub(renewal.changed))
	missed := func(left *sidecar.ComputeStoreProduct) int64 {
		charged := sidecarcontroller.ComputeTierRestOfMonth(product.PriceNanoUsd, left.PriceNanoUsd, period, rest)
		return max(charged-subtotal*computeStripeNanoUsdPerCent, subtotal*computeStripeNanoUsdPerCent-charged)
	}
	for _, sold := range sidecar.ComputeStoreProducts(sidecarcontroller.ComputeTierProductSettings(self.deps.Ledger)) {
		if sold.Tier.String() != "" && missed(sold) < missed(fromProduct) {
			fromProduct = sold
		}
	}
	grant, err := sidecarcontroller.ComputeTierGrant(env, ctx, self.deps.Ledger, self.deps.TierGrant, self.deps.TierEnclavePrice, product)
	if err != nil {
		return 0, err
	}
	fromGrant, err := sidecarcontroller.ComputeTierGrant(env, ctx, self.deps.Ledger, self.deps.TierGrant, self.deps.TierEnclavePrice, fromProduct)
	if err != nil {
		return 0, err
	}
	return sidecarcontroller.ComputeTierRestOfMonth(grant.GrantNanoUsd, fromGrant.GrantNanoUsd, period, rest), nil
}
