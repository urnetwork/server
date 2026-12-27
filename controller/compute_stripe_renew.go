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
//	                    metadata naming the tier it replaced and when. While its next bill is moved past another plan's
//	                    paid days (compute_plan_stores.go) an upgrade is a new session instead: Stripe prorates nothing
//	                    in those days, and the new plan is moved past them in its turn
//	CancelSubscription  the plan's subscription cancelled at once, so no invoice follows; one gone is no error
//	DetachCard          a saved card detached from its customer; one detached already is no error
//
// The webhook's renewals (renewWebhook, which compute's branch asks first):
//
//	payment_intent.succeeded of a top-up   its lot credited once and counted among threshold's day and month
//	                                       (sidecar/controller's ComputeTopUpCredit), whichever of it and the job comes
//	                                       first; a closed account's refunded
//	payment_intent.* else of a top-up      acknowledged: the job records a top-up's failures from its own answer
//	checkout.session.completed of a tier   the subscription recorded, monthly on (ComputeMonthlySubscribed); then the
//	                                       network's Pro subscriptions on Stripe cancelled at once with Stripe's
//	                                       proration, so the tier replaces Pro and no one pays for Pro twice (§48.6)
//	invoice.paid of a tier                 the tier's month's grant as a kind-2 lot, its market_ref the invoice's
//	                                       PaymentIntent (ComputeMonthlyGrant), an upgrade's prorated invoice the new
//	                                       tier's grant less the old tier's unused part (ComputeTierPlanChange), and
//	                                       the invoice's period recorded in compute_tier; then the period's Pro through
//	                                       Pro's cycle chain (ComputeTierGrantPro); a closed account's refunded and its
//	                                       tier cancelled. One of nothing, for the days a plan's next bill was moved by
//	                                       (compute_plan_stores.go), acknowledged: it sold no month
//	invoice.payment_failed of a plan       the billing contacts told and the tier in its retry
//	                                       (ComputeMonthlyPaymentFailed); Stripe's billing retry follows
//	invoice.payment_action_required        the same for a renewal that waits for the payer to confirm it with their bank
//	                                       (monthlyUnconfirmed); that of a first month or a change acknowledged
//	invoice.voided, .marked_uncollectible  acknowledged, so Pro's dunning never reads a compute invoice
//	customer.subscription.deleted          monthly off and the tier ended (ComputeMonthlyEnded)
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
	// The tier renewal's word.
	computeStripeRenewTier = "tier"
	// Pro itself, distinct from the compute tier named pro.
	computeStripeFromPro = "urnetwork_pro"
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
	priceCents := request.PriceNanoUsd / computeStripeNanoUsdPerCent
	if request.ReplacesSubscriptionId != "" {
		return self.tierChange(ctx, client, config, request, product, priceCents)
	}
	pro, err := self.proToMove(ctx, client, request)
	if err != nil {
		return nil, err
	}
	if pro != nil {
		return self.updateTier(ctx, client, config, request, pro, priceCents, computeStripeFromPro, true)
	}
	return self.tierSession(ctx, client, config, request, priceCents)
}

// Opens a Checkout session that subscribes request's network to its tier (see the file header).
func (self *ComputeServerStripe) tierSession(ctx context.Context, client *stripe.Client, config *ComputeStripeConfig, request *sidecarcontroller.ComputeStripeTierRequest, priceCents int64) (*sidecarcontroller.ComputeStripeTierAnswer, error) {
	customerId, err := self.customer(ctx, client, request.NetworkId, request.MemberId)
	if err != nil {
		return nil, err
	}
	metadata := computeStripeTierMetadata(request)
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
				UnitAmount:  stripe.Int64(priceCents),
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
		ExpiresAt:  stripe.Int64(server.NowUtc().Add(self.settings.CheckoutExpireTime).Unix()),
	}
	session, err := client.V1CheckoutSessions.Create(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the tier's checkout session: %w", err)
	}
	if session.URL == "" || session.ExpiresAt <= 0 {
		return nil, errors.New("compute stripe: a tier's checkout session with no url or expiry")
	}
	return &sidecarcontroller.ComputeStripeTierAnswer{Session: &sidecarcontroller.ComputeStripeCheckoutSession{
		SessionId:  session.ID,
		Url:        session.URL,
		ExpireTime: time.Unix(session.ExpiresAt, 0).UTC(),
	}}, nil
}

// Team uses the same network metadata as Pro. Neither a Team nor an existing compute
// subscription can be changed or cancelled as Pro.
func computeStripeProSubscription(sub *stripe.Subscription, networkId server.Id) bool {
	return sub != nil && sub.ID != "" && sub.Metadata[stripeMetadataNetworkId] == networkId.String() &&
		!stripeTeamMarked(sub.Metadata) && !computeStripeMarked(sub.Metadata) && !stripeSubscriptionTerminal(string(sub.Status))
}

// Only the member paying for the network's one active Pro subscription can move it
// to a compute tier. Older subscriptions without a payer take the Checkout path.
// Re-read the candidate because the search index can lag a subscription update.
func (self *ComputeServerStripe) proToMove(ctx context.Context, client *stripe.Client, request *sidecarcontroller.ComputeStripeTierRequest) (*stripe.Subscription, error) {
	if request.MemberId == (server.Id{}) || request.NetworkId == (server.Id{}) {
		return nil, sidecarcontroller.ErrComputeCheckoutArgs
	}
	params := &stripe.SubscriptionSearchParams{}
	params.Query = fmt.Sprintf("metadata['%s']:'%s'", stripeMetadataNetworkId, request.NetworkId)
	id := ""
	for sub, err := range client.V1Subscriptions.Search(ctx, params).All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("compute stripe: find Pro: %w", err)
		}
		if !computeStripeProSubscription(sub, request.NetworkId) {
			continue
		}
		if id != "" || sub.Metadata[stripeMetadataProPayer] != request.MemberId.String() {
			return nil, nil
		}
		id = sub.ID
	}
	if id == "" {
		return nil, nil
	}
	sub, err := client.V1Subscriptions.Retrieve(ctx, id, nil)
	if err != nil {
		return nil, fmt.Errorf("compute stripe: read Pro: %w", err)
	}
	if !computeStripeProSubscription(sub, request.NetworkId) || sub.Metadata[stripeMetadataProPayer] != request.MemberId.String() ||
		sub.Status != stripe.SubscriptionStatusActive || sub.CancelAtPeriodEnd || sub.CancelAt != 0 ||
		sub.Customer == nil || sub.Customer.ID == "" || sub.Items == nil || sub.Items.HasMore || len(sub.Items.Data) != 1 ||
		sub.Items.Data[0] == nil || sub.Items.Data[0].ID == "" || sub.Currency != stripe.CurrencyUSD {
		return nil, nil
	}
	return sub, nil
}

// Moves the network's tier subscription on Stripe to request's tier in place (see the file header): its one item's
// price to the new tier's, an upgrade invoiced at once with Stripe's proration, a downgrade from the next renewal.
func (self *ComputeServerStripe) tierChange(ctx context.Context, client *stripe.Client, config *ComputeStripeConfig, request *sidecarcontroller.ComputeStripeTierRequest, product *sidecar.ComputeStoreProduct, priceCents int64) (*sidecarcontroller.ComputeStripeTierAnswer, error) {
	subscription, err := client.V1Subscriptions.Retrieve(ctx, request.ReplacesSubscriptionId, nil)
	if err != nil {
		return nil, fmt.Errorf("compute stripe: the tier's subscription %s: %w", request.ReplacesSubscriptionId, err)
	}
	if !computeStripeMarked(subscription.Metadata) || subscription.Metadata[computeStripeMetadataRenewal] != computeStripeRenewTier ||
		subscription.Metadata[computeStripeMetadataNetwork] != request.NetworkId.String() || subscription.Metadata[computeStripeMetadataMember] != request.MemberId.String() ||
		subscription.Items == nil || len(subscription.Items.Data) != 1 || subscription.Items.Data[0] == nil || subscription.Items.Data[0].ID == "" {
		return nil, fmt.Errorf("compute stripe: %s is no tier subscription of %s", request.ReplacesSubscriptionId, request.NetworkId)
	}
	from, ok := sidecar.ParseComputeTier(subscription.Metadata[computeStripeMetadataTier])
	if !ok {
		return nil, fmt.Errorf("compute stripe: %s names no tier", request.ReplacesSubscriptionId)
	}
	fromProduct, ok := self.tierProduct(from)
	if !ok || from == product.Tier {
		return nil, fmt.Errorf("compute stripe: %s holds %s already, or a tier no longer sold", request.ReplacesSubscriptionId, from.Name())
	}
	upgrade := fromProduct.GroupLevel < product.GroupLevel
	if upgrade && subscription.Status == stripe.SubscriptionStatusTrialing {
		return self.tierSession(ctx, client, config, request, priceCents)
	}
	return self.updateTier(ctx, client, config, request, subscription, priceCents, from.String(), upgrade)
}

// The first compute month starts now when moving from Pro. Stripe credits the unused
// Pro period and bills the full tier month, even for a yearly Pro subscription.
func (self *ComputeServerStripe) updateTier(ctx context.Context, client *stripe.Client, config *ComputeStripeConfig, request *sidecarcontroller.ComputeStripeTierRequest, subscription *stripe.Subscription, priceCents int64, from string, upgrade bool) (*sidecarcontroller.ComputeStripeTierAnswer, error) {
	metadata := computeStripeTierMetadata(request)
	metadata[computeStripeMetadataTierFrom] = from
	metadata[computeStripeMetadataTierChange] = strconv.FormatInt(server.NowUtc().UnixMilli(), 10)
	proration := computeStripeProrationNone
	if upgrade {
		proration = computeStripeProrationAlways
	}
	params := &stripe.SubscriptionUpdateParams{
		Items: []*stripe.SubscriptionUpdateItemParams{{
			ID: stripe.String(subscription.Items.Data[0].ID),
			PriceData: &stripe.SubscriptionUpdateItemPriceDataParams{
				Currency:    stripe.String(computeStripeCurrency),
				Product:     stripe.String(config.ProductId),
				UnitAmount:  stripe.Int64(priceCents),
				TaxBehavior: stripe.String(computeStripeTaxExclusive),
				Recurring: &stripe.SubscriptionUpdateItemPriceDataRecurringParams{
					Interval: stripe.String(computeStripeIntervalMonth),
				},
			},
		}},
		ProrationBehavior: stripe.String(proration),
		PaymentBehavior:   stripe.String(computeStripePaymentBehaviorError),
		Metadata:          metadata,
	}
	if from == computeStripeFromPro {
		params.BillingCycleAnchorNow = stripe.Bool(true)
		metadata[stripeMetadataNetworkId] = ""
		metadata[stripeMetadataProPayer] = ""
		metadata[stripeMetadataPlan] = ""
	}
	params.SetIdempotencyKey(fmt.Sprintf("compute_tier_change_%s_%s_%s", subscription.ID, from, request.Tier))
	if _, err := client.V1Subscriptions.Update(ctx, subscription.ID, params); err != nil {
		return nil, fmt.Errorf("compute stripe: the tier change of %s: %w", subscription.ID, err)
	}
	return &sidecarcontroller.ComputeStripeTierAnswer{Changed: true}, nil
}

// Whether err is Stripe's answer that the object is gone or already in the state asked for.
func computeStripeGone(err error) bool {
	var stripeErr *stripe.Error
	return errors.As(err, &stripeErr) && (stripeErr.Code == stripe.ErrorCodeResourceMissing || stripeErr.HTTPStatusCode == 404)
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
		return true, self.monthlySubscribed(ctx, event.Data.Object)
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
			return true, self.monthlyPaid(ctx, invoice, subscriptionId)
		case "invoice.payment_failed":
			return true, sidecarcontroller.ComputeMonthlyPaymentFailed(self.deps.Env(), ctx, self.deps.Ledger, subscriptionId, invoice.Id, stripeHostedInvoiceUrlAllowed(invoice.HostedInvoiceUrl))
		case "invoice.payment_action_required":
			return true, self.monthlyUnconfirmed(ctx, invoice, subscriptionId)
		}
		return true, nil
	case "customer.subscription.deleted":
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
		return true, sidecarcontroller.ComputeMonthlyEnded(self.deps.Env(), ctx, self.deps.Ledger, subscription.Id)
	}
	return false, nil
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

// Refunds intent's payment of a closed account, which credits nothing (§9.5), under a key of its id.
func (self *ComputeServerStripe) refundClosed(ctx context.Context, client *stripe.Client, intentId string) error {
	sidecarcontroller.ComputeRaiseAlarm(self.deps.Env(), ComputeAlarmPurchaseClosedRefunded)
	params := &stripe.RefundCreateParams{
		PaymentIntent: stripe.String(intentId),
		Metadata:      map[string]string{ComputeStripeMetadataRefund: "closed"},
	}
	params.SetIdempotencyKey("compute_refund_closed_" + intentId)
	if _, err := client.V1Refunds.Create(ctx, params); err != nil {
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
	if err == nil {
		computeStripeSetBilledRegion(ctx, renewal.networkId, intent)
	}
	return err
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
	err = sidecarcontroller.ComputeMonthlySubscribed(env, ctx, self.deps.Ledger, &sidecarcontroller.ComputeMonthlySubscription{
		NetworkId: renewal.networkId, PayerMemberId: renewal.memberId, Tier: renewal.tier,
		StripeCustomerId: customerId, StripeSubscriptionId: subscriptionId,
	})
	if err != nil {
		return err
	}
	return self.replacePro(ctx, renewal.networkId)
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
		current, err := client.V1Subscriptions.Retrieve(ctx, subscription.ID, nil)
		if computeStripeGone(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("compute stripe: verify replaced Pro: %w", err)
		}
		if !computeStripeProSubscription(current, networkId) {
			continue
		}
		cancel := &stripe.SubscriptionCancelParams{InvoiceNow: stripe.Bool(true), Prorate: stripe.Bool(true)}
		if _, err := client.V1Subscriptions.Cancel(ctx, subscription.ID, cancel); err != nil && !computeStripeGone(err) {
			return fmt.Errorf("compute stripe: the replaced Pro subscription %s: %w", subscription.ID, err)
		}
		glog.Infof("[compute]stripe: %s's tier replaced its Pro subscription %s, prorated\n", networkId, subscription.ID)
	}
	return nil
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
		// an upgrade's prorated invoice: the new tier's grant less the old tier's for the part of its month given back
		if renewal.from == 0 || renewal.changed.IsZero() {
			sidecarcontroller.ComputeRaiseAlarm(env, ComputeAlarmPurchaseMismatch)
			glog.Errorf("[compute]stripe invoice %s changes a tier from none named\n", invoice.Id)
			return nil
		}
		amount, err = self.tierUpgradeGrant(env, ctx, renewal, periodEnd)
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
	if fromPro {
		// There is no checkout.session.completed for a move. The paid invoice
		// carries the same customer and the subscription's new payer metadata.
		customer := stripeIdFromRaw(invoice.Customer)
		if customer == "" || subscriptionId == "" {
			return errors.New("compute stripe: Pro change has no customer or subscription")
		}
		err := sidecarcontroller.ComputeMonthlySubscribed(env, ctx, self.deps.Ledger, &sidecarcontroller.ComputeMonthlySubscription{
			NetworkId: renewal.networkId, PayerMemberId: renewal.memberId, Tier: renewal.tier,
			StripeCustomerId: customer, StripeSubscriptionId: subscriptionId,
		})
		if err != nil {
			return err
		}
		// a renewal of Pro that failed before the move is owed no more, and nothing of Pro's reads this subscription again
		stripeResolveSubscriptionPaymentFailuresFunc(ctx, subscriptionId, model.StripeInvoicePaymentFailureResolveSubscriptionEnded, stripeDunningNow())
	}
	_, _, err = sidecarcontroller.ComputeMonthlyGrant(env, ctx, self.deps.Ledger, &sidecarcontroller.ComputeMonthlyGrantRequest{
		NetworkId: renewal.networkId, PaymentIntentId: paymentRef, Tier: renewal.tier, AmountNanoUsd: amount, PayerHash: payerHash,
		SubscriptionId: subscriptionId, PeriodStart: periodStart, PeriodEnd: periodEnd,
		GrantSettings: self.deps.TierGrant, EnclavePrice: self.deps.TierEnclavePrice,
	})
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
	// the period's Pro, after its grant, once by the invoice's id; an upgrade's invoice keeps the period its renewal
	// granted, which already holds Pro
	if upgrade {
		return nil
	}
	_, err = ComputeTierGrantPro(ctx, self.deps.TierPro, &ComputeTierProPeriod{
		NetworkId: renewal.networkId, Tier: renewal.tier, StartTime: periodStart, PaidEndTime: periodEnd,
		Grace: self.deps.TierPro.StripeGrace, TransactionId: invoice.Id, PurchaseToken: subscriptionId,
	})
	return err
}

// What an upgrade's prorated invoice credits: the new tier's grant less the old tier's for the part of the month,
// ending periodEnd, from the change on (ComputeTierPlanChange).
func (self *ComputeServerStripe) tierUpgradeGrant(env operator.Env, ctx context.Context, renewal *computeStripeRenewal, periodEnd time.Time) (int64, error) {
	product, _ := self.tierProduct(renewal.tier)
	fromProduct, ok := self.tierProduct(renewal.from)
	if !ok {
		return 0, nil
	}
	grant, err := sidecarcontroller.ComputeTierGrant(env, ctx, self.deps.Ledger, self.deps.TierGrant, self.deps.TierEnclavePrice, product)
	if err != nil {
		return 0, err
	}
	fromGrant, err := sidecarcontroller.ComputeTierGrant(env, ctx, self.deps.Ledger, self.deps.TierGrant, self.deps.TierEnclavePrice, fromProduct)
	if err != nil {
		return 0, err
	}
	periodStart := periodEnd.AddDate(0, -1, 0)
	return sidecarcontroller.ComputeTierPlanChange(grant.GrantNanoUsd, fromGrant.GrantNanoUsd, int64(periodEnd.Sub(periodStart)), int64(periodEnd.Sub(renewal.changed))), nil
}
