package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"

	"github.com/stripe/stripe-go/v85"
)

// Stripe for the onboarding program: the inline payment sheet (the non-Play
// Android flavors, Windows and Linux), the per-tier price ids, the welcome-offer
// coupon, and the webhook steps that finalize the price tier with the card's
// billing country before the trial ends. The existing Checkout path keeps
// working and applies the same tier and coupon (see StripeCreateCheckoutSession).
// Stripe is a rail without a store: the tier is the one the server's country
// signals agree on, never a country the client sends (price_tier_signals.go).

// Subscription metadata keys the onboarding code stamps on Stripe subscriptions.
const (
	stripeMetadataNetworkId = "network_id"
	stripeMetadataPlan      = "plan"
	stripeMetadataPriceTier = "price_tier"
	// what decided the tier, without its countries (stripePriceTierEvidence)
	stripeMetadataPriceTierEvidence = "price_tier_evidence"
	stripeMetadataOnboardingOffer   = "onboarding_offer"
	// payment_sheet: "pending" until the sheet's SetupIntent succeeds and the
	// payment method is attached; "attached" after. While pending, the $0 trial
	// invoice is NOT credited -- an abandoned sheet must not hand out a trial.
	stripeMetadataPaymentSheet = "payment_sheet"
	stripePaymentSheetPending  = "pending"
	stripePaymentSheetAttached = "attached"
	// the provider idempotency key a keyed sheet request made its
	// subscription with (provider_idempotency.go): a run of that request
	// again does not cancel the subscription Stripe then answers it with
	stripeMetadataIdempotencyKey = "idempotency_key"
)

// The default Stripe API version for the sheet's ephemeral key; the mobile SDKs
// pass the version they need, and the sheet endpoint honors it.
const stripeEphemeralKeyDefaultVersion = "2023-08-16"

// stripeSubscriptionPricesByTier reads the per-tier price ids from
// config/<env>/stripe.yml: `subscription_prices.yearly/monthly` are the standard
// tier's, and `subscription_prices.<tier>.yearly/monthly` any other tier's.
// Optional: a tier without configured ids gets prices created (or found by
// lookup key) under the standard product on first use.
var stripeSubscriptionPricesByTier = sync.OnceValue(func() map[string]map[string]string {
	prices := map[string]map[string]string{}
	resource, err := server.Config.SimpleResource("stripe.yml")
	if err != nil {
		return prices
	}
	c, err := resource.ParseE()
	if err != nil {
		return prices
	}
	sub, ok := c["subscription_prices"].(map[string]any)
	if !ok {
		return prices
	}
	standard := map[string]string{}
	for _, plan := range []string{model.PlanYearly, model.PlanMonthly} {
		if id, ok := sub[plan].(string); ok {
			standard[plan] = id
		}
	}
	prices[model.PriceTierStandard] = standard
	for key, value := range sub {
		tierPrices, ok := value.(map[string]any)
		if !ok {
			continue
		}
		m := map[string]string{}
		for _, plan := range []string{model.PlanYearly, model.PlanMonthly} {
			if id, ok := tierPrices[plan].(string); ok {
				m[plan] = id
			}
		}
		prices[key] = m
	}
	return prices
})

// stripeTierPriceCache caches created/found price ids per "<tier>/<plan>".
var stripeTierPriceCache sync.Map

func stripePriceLookupKey(tier string, plan string) string {
	return fmt.Sprintf("ur_pro_%s_%s", plan, tier)
}

// StripePriceIdForTier is the Stripe price id that charges a tier's plan price.
// Configured ids win; otherwise the price is found by lookup key or created under
// the standard price's product with the tier's USD amount.
func StripePriceIdForTier(tier *model.ProPriceTier, plan string) (string, error) {
	if plan != model.PlanYearly && plan != model.PlanMonthly {
		return "", fmt.Errorf("unknown plan %q", plan)
	}
	configured := stripeSubscriptionPricesByTier()
	if id := configured[tier.Name][plan]; id != "" {
		return id, nil
	}
	cacheKey := tier.Name + "/" + plan
	if id, ok := stripeTierPriceCache.Load(cacheKey); ok {
		return id.(string), nil
	}
	amountUsd := tier.PriceUsd(plan)
	if amountUsd <= 0 {
		return "", fmt.Errorf("no price configured for %s %s", tier.Name, plan)
	}
	standardId := configured[model.PriceTierStandard][plan]
	if standardId == "" {
		return "", fmt.Errorf("no standard %s price configured", plan)
	}

	stripeApi := stripeClient()
	lookupKey := stripePriceLookupKey(tier.Name, plan)
	listParams := &stripe.PriceListParams{LookupKeys: []*string{stripe.String(lookupKey)}}
	iter := stripeApi.Prices.List(listParams)
	for iter.Next() {
		p := iter.Price()
		if p.Active {
			stripeTierPriceCache.Store(cacheKey, p.ID)
			return p.ID, nil
		}
	}
	if err := iter.Err(); err != nil {
		return "", err
	}

	standard, err := stripeApi.Prices.Get(standardId, nil)
	if err != nil {
		return "", err
	}
	if standard.Product == nil {
		return "", fmt.Errorf("standard price %s has no product", standardId)
	}
	interval := stripe.PriceRecurringIntervalYear
	if plan == model.PlanMonthly {
		interval = stripe.PriceRecurringIntervalMonth
	}
	created, err := stripeApi.Prices.New(&stripe.PriceParams{
		Product:    stripe.String(standard.Product.ID),
		Currency:   stripe.String(string(stripe.CurrencyUSD)),
		UnitAmount: stripe.Int64(int64(math.Round(amountUsd * 100))),
		Recurring:  &stripe.PriceRecurringParams{Interval: stripe.String(string(interval))},
		LookupKey:  stripe.String(lookupKey),
		Nickname:   stripe.String(fmt.Sprintf("Pro %s (%s)", plan, tier.Name)),
		Metadata: map[string]string{
			stripeMetadataPriceTier: tier.Name,
			stripeMetadataPlan:      plan,
		},
	})
	if err != nil {
		return "", err
	}
	glog.Infof("[stripe]created %s price %s for tier %s (%s)\n", plan, created.ID, tier.Name, lookupKey)
	stripeTierPriceCache.Store(cacheKey, created.ID)
	return created.ID, nil
}

// ----- the welcome-offer coupon -----

var stripeCouponCache sync.Map

// StripeOnboardingCouponId creates or fetches the welcome-offer coupon
// (onboarding.yml offer.stripe_coupon_id, percent_off). Duration is `repeating`
// for 2 months: applied at subscription creation it discounts the first paid
// yearly invoice at day 14 and nothing a year later, whether or not the $0 trial
// invoice counts as an application. SEAM: a Stripe TEST-MODE run confirming that
// the $0 trial invoice does not consume a `once` coupon would allow `once`; no
// test key is configured, so `repeating` it is.
func StripeOnboardingCouponId() (string, error) {
	cfg := model.Onboarding()
	id := strings.TrimSpace(cfg.Offer.StripeCouponId)
	if id == "" || !cfg.OfferEnabled() {
		return "", fmt.Errorf("the welcome offer is not configured")
	}
	if cached, ok := stripeCouponCache.Load(id); ok {
		return cached.(string), nil
	}
	stripeApi := stripeClient()
	existing, err := stripeApi.Coupons.Get(id, nil)
	if err == nil && existing != nil && existing.Valid {
		if math.Abs(existing.PercentOff-float64(cfg.Offer.PercentOff)) > 0.001 {
			return "", fmt.Errorf("coupon %s is %g%% off, config says %d%%", id, existing.PercentOff, cfg.Offer.PercentOff)
		}
		stripeCouponCache.Store(id, existing.ID)
		return existing.ID, nil
	}
	var stripeErr *stripe.Error
	if err != nil && !(errors.As(err, &stripeErr) && stripeErr.HTTPStatusCode == 404) {
		return "", err
	}
	created, err := stripeApi.Coupons.New(&stripe.CouponParams{
		ID:               stripe.String(id),
		Name:             stripe.String(fmt.Sprintf("Welcome offer: %d%% off", cfg.Offer.PercentOff)),
		PercentOff:       stripe.Float64(float64(cfg.Offer.PercentOff)),
		Duration:         stripe.String(string(stripe.CouponDurationRepeating)),
		DurationInMonths: stripe.Int64(2),
		Metadata:         map[string]string{"program": "onboarding"},
	})
	if err != nil {
		return "", err
	}
	glog.Infof("[stripe]created welcome-offer coupon %s\n", created.ID)
	stripeCouponCache.Store(id, created.ID)
	return created.ID, nil
}

// stripeOnboardingDiscount is the coupon to apply for a purchase: the network's
// eligible offer on a yearly plan, else "".
func stripeOnboardingDiscount(clientSession *session.ClientSession, plan string) (couponId string, offer *model.OnboardingOffer) {
	if plan != model.PlanYearly {
		return "", nil
	}
	offer = EligibleOnboardingOffer(clientSession, clientSession.ByJwt.NetworkId)
	if offer == nil {
		return "", nil
	}
	id, err := StripeOnboardingCouponId()
	if err != nil {
		glog.Errorf("[stripe]welcome-offer coupon unavailable: %s\n", err)
		return "", nil
	}
	return id, offer
}

// ----- GET /subscription/stripe/prices -----

type StripePricesResult struct {
	Tier           string  `json:"tier"`
	Currency       string  `json:"currency"`
	YearlyPriceId  string  `json:"yearly_price_id"`
	MonthlyPriceId string  `json:"monthly_price_id"`
	YearlyUsd      float64 `json:"yearly_usd"`
	MonthlyUsd     float64 `json:"monthly_usd"`
	PublishableKey string  `json:"publishable_key"`
	// the free trial the yearly plan's subscription starts with, in days
	// (stripePurchaseTrial), what the plan card promises before the purchase
	// starts; 0 is no trial: the purchase is charged at once. The monthly plan
	// has none, and nor has a network with paid days left, or one that had its
	// free trial.
	YearlyTrialDays int `json:"yearly_trial_days"`
	// the network had its free trial, at any store: each account gets one
	YearlyTrialUsed bool `json:"yearly_trial_used"`
	// Checkout and the payment sheet take skip_trial. An app offers to pay at once
	// only where this is true: a server from before the field starts the trial
	// whatever is asked of it.
	YearlySkipTrial bool `json:"yearly_skip_trial"`
	// the welcome-offer coupon, when the caller's offer is redeemable
	OnboardingCouponId string           `json:"onboarding_coupon_id,omitempty"`
	OfferEligible      bool             `json:"offer_eligible"`
	Error              *OnboardingError `json:"error,omitempty"`
}

// stripePricesResult is the prices answer for a tier and its two price ids,
// before the welcome offer: the tier's amounts, and the yearly plan's trial
// as the payment sheet and Checkout start it.
func stripePricesResult(tier *model.ProPriceTier, yearlyPriceId string, monthlyPriceId string, publishableKey string) *StripePricesResult {
	return &StripePricesResult{
		Tier:            tier.Name,
		Currency:        model.PriceTierCurrency,
		YearlyPriceId:   yearlyPriceId,
		MonthlyPriceId:  monthlyPriceId,
		YearlyUsd:       tier.YearlyUsd,
		MonthlyUsd:      tier.MonthlyUsd,
		PublishableKey:  publishableKey,
		YearlyTrialDays: stripePlanTrialDays(model.PlanYearly),
		YearlySkipTrial: true,
	}
}

// StripePrices returns the caller's tier's Stripe price ids: the tier the
// payment sheet and Checkout charge, never the storefront country's, and the
// yearly plan's free trial.
func StripePrices(storefrontCountry string, clientSession *session.ClientSession) (*StripePricesResult, error) {
	tier := ResolvePurchasePriceTier(clientSession, storefrontCountry)
	yearly, err := StripePriceIdForTier(tier.Tier, model.PlanYearly)
	if err != nil {
		glog.Errorf("[stripe]no yearly price for tier %s: %s\n", tier.Tier.Name, err)
		return &StripePricesResult{Error: &OnboardingError{Message: "Prices are not configured."}}, nil
	}
	monthly, err := StripePriceIdForTier(tier.Tier, model.PlanMonthly)
	if err != nil {
		glog.Errorf("[stripe]no monthly price for tier %s: %s\n", tier.Tier.Name, err)
		return &StripePricesResult{Error: &OnboardingError{Message: "Prices are not configured."}}, nil
	}
	result := stripePricesResult(tier.Tier, yearly, monthly, stripePublishableKey())
	result.YearlyTrialDays, result.YearlyTrialUsed = stripePurchaseTrial(clientSession.Ctx, clientSession.ByJwt.NetworkId, model.PlanYearly)
	if couponId, offer := stripeOnboardingDiscount(clientSession, model.PlanYearly); offer != nil {
		result.OnboardingCouponId = couponId
		result.OfferEligible = couponId != ""
	}
	return result, nil
}

// ----- POST /subscription/stripe/payment-sheet -----

type StripePaymentSheetArgs struct {
	// yearly | monthly
	Plan string `json:"plan"`
	// a store's storefront country. Stripe is not a store, so the price tier
	// is never taken from it (price_tier_signals.go)
	StorefrontCountry string `json:"storefront_country,omitempty"`
	// the Stripe API version the mobile SDK requires for its ephemeral key
	StripeVersion string `json:"stripe_version,omitempty"`
	// starts the yearly plan without its free trial: the first year is charged at
	// once, with any way to pay that Stripe offers, and the account keeps its trial
	// for later. The monthly plan has none, so this changes nothing there.
	SkipTrial bool `json:"skip_trial,omitempty"`
}

type StripePaymentSheetResult struct {
	CustomerId         string `json:"customer_id,omitempty"`
	EphemeralKeySecret string `json:"ephemeral_key_secret,omitempty"`
	// the yearly plan (with its trial) collects the card through a SetupIntent;
	// the monthly plan (no trial) charges its first invoice through a
	// PaymentIntent. IntentType says which secret is set.
	SetupIntentClientSecret   string `json:"setup_intent_client_secret,omitempty"`
	PaymentIntentClientSecret string `json:"payment_intent_client_secret,omitempty"`
	// setup | payment
	IntentType     string `json:"intent_type,omitempty"`
	SubscriptionId string `json:"subscription_id,omitempty"`
	PublishableKey string `json:"publishable_key,omitempty"`
	Tier           string `json:"tier,omitempty"`
	Currency       string `json:"currency,omitempty"`
	Plan           string `json:"plan,omitempty"`
	// what the first period costs (the offer applied when eligible) and the
	// regular price of a period
	AmountFirstPeriodUsd float64 `json:"amount_first_period_usd"`
	RegularPeriodUsd     float64 `json:"regular_period_usd"`
	TrialDays            int     `json:"trial_days"`
	// TrialEndAt is set when the plan carries a trial
	TrialEndAt   *time.Time `json:"trial_end_at,omitempty"`
	OfferApplied bool       `json:"offer_applied"`
	// the network's win-back offer discounts the first month (monthly plan)
	WinbackOfferApplied bool             `json:"winback_offer_applied"`
	Error               *OnboardingError `json:"error,omitempty"`
}

// stripePaymentSheetError is a refused payment sheet: a `PurchaseErrorCode*`
// and its message.
func stripePaymentSheetError(code string, message string) *StripePaymentSheetResult {
	return &StripePaymentSheetResult{Error: &OnboardingError{Code: code, Message: message}}
}

// StripePaymentSheet prepares an inline Stripe PaymentSheet purchase of Pro: the
// customer (created once, metadata network_id), the subscription at the caller's
// tier price (yearly with the 14-day trial and the welcome coupon when eligible;
// monthly without a trial), and the intent the sheet confirms. The trial is not
// credited until the card is attached (see the payment_sheet metadata).
func StripePaymentSheet(
	args *StripePaymentSheetArgs,
	clientSession *session.ClientSession,
) (*StripePaymentSheetResult, error) {
	plan := strings.ToLower(strings.TrimSpace(args.Plan))
	if plan != model.PlanYearly && plan != model.PlanMonthly {
		return stripePaymentSheetError(PurchaseErrorCodeInvalidRequest, "Unknown plan."), nil
	}
	networkId := clientSession.ByJwt.NetworkId
	if refusal := proRefusalForTeam(clientSession.Ctx, networkId); refusal != nil {
		return stripePaymentSheetError(refusal.Code, refusal.Message), nil
	}
	// the yearly plan's trial, the number the prices answer promised
	trialDays := stripePurchaseTrialDays(clientSession.Ctx, networkId, plan, args.SkipTrial)
	// each sheet is a new card check: a network or address that a burst of
	// declined cards held starts none, and it spends the purchase start's
	// budgets with the Checkout sessions, one with a free trial the trial's
	// too (subscription_stripe_purchase_limit.go)
	purchaseStart := newStripePurchaseStart(clientSession, stripePurchaseEntryPaymentSheet, &networkId, 0 < trialDays)
	if refusal := purchaseStart.holdRefusal(clientSession.Ctx); refusal != nil {
		return stripePaymentSheetError(refusal.Code, refusal.Message), nil
	}
	if err := model.CheckOnboardingRateLimit(clientSession, model.OnboardingOfferRateLimit); err != nil {
		return nil, err
	}
	if refusal := purchaseStart.budgetRefusal(clientSession.Ctx, stripePurchaseStartSettingsFunc()); refusal != nil {
		return stripePaymentSheetError(refusal.Code, refusal.Message), nil
	}
	tier := ResolvePurchasePriceTier(clientSession, args.StorefrontCountry)

	stripeApi := stripeClient()

	priceId, err := StripePriceIdForTier(tier.Tier, plan)
	if err != nil {
		glog.Errorf("[stripe]payment sheet: no %s price for tier %s: %s\n", plan, tier.Tier.Name, err)
		return stripePaymentSheetError(PurchaseErrorCodePlanUnavailable, "That plan is not available."), nil
	}

	customerId, err := stripeCustomerIdForSession(clientSession)
	if err != nil {
		glog.Errorf("[stripe]payment sheet: customer: %s\n", err)
		return stripePaymentSheetError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage), nil
	}

	// never start a second card subscription while one is active: a sheet that
	// looked like it failed would otherwise charge the customer again
	if refusal := stripeNewSubscriptionRefusal(clientSession, customerId); refusal != "" {
		glog.Infof("[stripe]payment sheet: network %s already has a card subscription\n", networkId)
		return stripePaymentSheetError(PurchaseErrorCodeAlreadySubscribed, refusal), nil
	}

	// a keyed request's subscription carries a key derived from the request's,
	// so a run again under that key (its record lost) gets the same
	// subscription rather than a second one (provider_idempotency.go)
	subscriptionIdempotencyKey := providerIdempotencyKey(clientSession.Ctx, "subscription")

	// a sheet the customer abandoned leaves a pending subscription behind; replace
	// it rather than pile up another one. Not the one this request made in an
	// earlier run, which Stripe answers this run with.
	stripeCancelPendingPaymentSheetSubscriptions(customerId, networkId, subscriptionIdempotencyKey)

	couponId, offer := stripeOnboardingDiscount(clientSession, plan)
	// the win-back offer: the monthly plan's first month, through the
	// network's own promotion code (the welcome offer is yearly only)
	winbackPromotionCodeId, winbackOffer := stripeWinbackDiscount(clientSession, plan, tier.Tier.PriceUsd(plan), customerId)

	metadata := map[string]string{
		stripeMetadataNetworkId:    networkId.String(),
		stripeMetadataProPayer:     stripeProPayerMember(clientSession).String(),
		stripeMetadataPlan:         plan,
		stripeMetadataPriceTier:    tier.Tier.Name,
		stripeMetadataPaymentSheet: stripePaymentSheetPending,
	}
	if evidence := tier.Evidence.stripe().metadataValue(); evidence != "" {
		metadata[stripeMetadataPriceTierEvidence] = evidence
	}
	if offer != nil && couponId != "" {
		metadata[stripeMetadataOnboardingOffer] = "1"
	}
	if winbackOffer != nil {
		metadata[stripeMetadataWinbackOffer] = winbackOffer.OfferId.String()
	}
	if subscriptionIdempotencyKey != "" {
		metadata[stripeMetadataIdempotencyKey] = subscriptionIdempotencyKey
	}
	params := &stripe.SubscriptionParams{
		Customer:        stripe.String(customerId),
		Items:           []*stripe.SubscriptionItemsParams{{Price: stripe.String(priceId)}},
		PaymentBehavior: stripe.String("default_incomplete"),
		BillingMode:     stripeClassicBillingMode(),
		PaymentSettings: &stripe.SubscriptionPaymentSettingsParams{
			SaveDefaultPaymentMethod: stripe.String(string(stripe.SubscriptionPaymentSettingsSaveDefaultPaymentMethodOnSubscription)),
		},
		Metadata: metadata,
		Expand: []*string{
			stripe.String("pending_setup_intent"),
			stripe.String("latest_invoice.confirmation_secret"),
		},
	}
	if 0 < trialDays {
		// the trial collects its card through the subscription's
		// pending_setup_intent, usage off_session (checked below), with
		// request_three_d_secure left at Stripe's automatic: the bank's 3D
		// Secure challenge happens in the sheet, while the customer is there,
		// and covers the charge at the trial's end. The card's CVC check is
		// read before the trial is credited (subscription_stripe_card_check.go).
		params.TrialPeriodDays = stripe.Int64(int64(trialDays))
		params.TrialSettings = &stripe.SubscriptionTrialSettingsParams{
			EndBehavior: &stripe.SubscriptionTrialSettingsEndBehaviorParams{
				MissingPaymentMethod: stripe.String("cancel"),
			},
		}
	}
	if couponId != "" {
		params.Discounts = []*stripe.SubscriptionDiscountParams{{Coupon: stripe.String(couponId)}}
	} else if winbackOffer != nil {
		params.Discounts = []*stripe.SubscriptionDiscountParams{{PromotionCode: stripe.String(winbackPromotionCodeId)}}
	}
	if subscriptionIdempotencyKey != "" {
		params.SetIdempotencyKey(subscriptionIdempotencyKey)
	}

	sub, err := stripeApi.Subscriptions.New(params)
	if err != nil {
		glog.Errorf("[stripe]payment sheet: could not create subscription for network %s: %s\n", networkId, err)
		return stripePaymentSheetError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage), nil
	}
	// for a burst of the sheet's declined cards to find
	purchaseStart.recordOrigin(clientSession.Ctx, "")

	stripeVersion := strings.TrimSpace(args.StripeVersion)
	if stripeVersion == "" {
		stripeVersion = stripeEphemeralKeyDefaultVersion
	}
	ekParams := &stripe.EphemeralKeyParams{
		Customer:      stripe.String(customerId),
		StripeVersion: stripe.String(stripeVersion),
	}
	stripeSetIdempotencyKey(clientSession.Ctx, ekParams, "ephemeral-key")
	ek, err := stripeApi.EphemeralKeys.New(ekParams)
	if err != nil {
		glog.Errorf("[stripe]payment sheet: ephemeral key: %s\n", err)
		return stripePaymentSheetError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage), nil
	}

	regular := tier.Tier.PriceUsd(plan)
	first := regular
	if offer != nil && couponId != "" {
		first = model.Onboarding().OfferPriceUsd(regular)
	} else if winbackOffer != nil {
		first = math.Round(regular*float64(100-winbackOffer.PercentOff)) / 100
	}
	result := &StripePaymentSheetResult{
		CustomerId:           customerId,
		EphemeralKeySecret:   ek.Secret,
		SubscriptionId:       sub.ID,
		PublishableKey:       stripePublishableKey(),
		Tier:                 tier.Tier.Name,
		Currency:             model.PriceTierCurrency,
		Plan:                 plan,
		AmountFirstPeriodUsd: first,
		RegularPeriodUsd:     regular,
		TrialDays:            trialDays,
		OfferApplied:         offer != nil && couponId != "",
		WinbackOfferApplied:  winbackOffer != nil && couponId == "",
	}
	if 0 < sub.TrialEnd {
		trialEnd := time.Unix(sub.TrialEnd, 0).UTC()
		result.TrialEndAt = &trialEnd
	}
	switch {
	case sub.PendingSetupIntent != nil && sub.PendingSetupIntent.ClientSecret != "":
		result.IntentType = "setup"
		result.SetupIntentClientSecret = sub.PendingSetupIntent.ClientSecret
		if usage := sub.PendingSetupIntent.Usage; usage != "" && usage != stripe.SetupIntentUsageOffSession {
			// the trial's first charge comes after the customer has left: a card
			// authenticated for on-session use only may need the bank again then
			glog.Errorf("[stripe]payment sheet: subscription %s sets up its card for %s use, not off_session\n", sub.ID, usage)
		}
		if 0 < trialDays {
			stripeLeaveLinkOutOfTrialSheet(clientSession.Ctx, sub)
		}
	case sub.LatestInvoice != nil && sub.LatestInvoice.ConfirmationSecret != nil && sub.LatestInvoice.ConfirmationSecret.ClientSecret != "":
		result.IntentType = "payment"
		result.PaymentIntentClientSecret = sub.LatestInvoice.ConfirmationSecret.ClientSecret
	default:
		glog.Errorf("[stripe]payment sheet: subscription %s has no intent to confirm\n", sub.ID)
		return stripePaymentSheetError(PurchaseErrorCodeStartFailed, purchaseStartFailedMessage), nil
	}
	model.RecordAccountChange(clientSession.Ctx, networkId, model.AccountChangeTrail{
		Change:    model.AccountChangeStripePurchaseStarted,
		SubjectId: sub.ID,
		New:       plan,
	})
	glog.Infof(
		"[stripe]payment sheet: subscription %s for network %s plan %s tier %s (%s) offer=%t winback=%t\n",
		sub.ID, networkId, plan, tier.Tier.Name, tier.Source, result.OfferApplied, result.WinbackOfferApplied,
	)
	return result, nil
}

// stripeTrialWalletOptions keeps Link out of a free trial's Checkout: as its own kind it
// names no card (stripeTrialMethodIsCard), so it starts no trial. A card typed in, or in
// another wallet, starts the trial, and the other ways to pay stay, for a plan without
// the free days. Stripe can't leave Link out by excluded_payment_method_types, and
// refuses a session that asks for it (docs.stripe.com/payments/payment-method-configurations).
func stripeTrialWalletOptions() *stripe.CheckoutSessionWalletOptionsParams {
	return &stripe.CheckoutSessionWalletOptionsParams{
		Link: &stripe.CheckoutSessionWalletOptionsLinkParams{
			Display: stripe.String(string(stripe.CheckoutSessionWalletOptionsLinkDisplayNever)),
		},
	}
}

// stripeNewCheckoutSession makes the session. When Stripe refuses one that hides Link,
// it is made again with Link shown: hiding it only saves the customer a question
// (subscription_stripe_trial_question.go), and nobody is kept from paying for it.
func stripeNewCheckoutSession(ctx context.Context, params *stripe.CheckoutSessionParams) (*stripe.CheckoutSession, error) {
	// a run again under the request's key gets the same session
	// (provider_idempotency.go)
	stripeSetIdempotencyKey(ctx, params, "checkout-session")
	checkoutSession, err := stripeClient().CheckoutSessions.New(params)
	if err == nil || params.WalletOptions == nil || stripeErrorStatus(err) != http.StatusBadRequest {
		return checkoutSession, err
	}
	glog.Warningf("[stripe]checkout: a trial's session is made again with Link shown: %s\n", err)
	params.WalletOptions = nil
	stripeSetIdempotencyKey(ctx, params, "checkout-session-link")
	return stripeClient().CheckoutSessions.New(params)
}

// stripeLeaveLinkOutOfTrialSheet leaves Link as its own kind out of a trial's payment
// sheet, by naming the other methods the sheet has: Stripe takes no exclusion of Link.
// When Stripe does not take the list the sheet opens as before: a Link chosen there
// starts no trial, and the customer is asked (subscription_stripe_trial_question.go).
func stripeLeaveLinkOutOfTrialSheet(ctx context.Context, sub *stripe.Subscription) {
	offered := sub.PendingSetupIntent.PaymentMethodTypes
	others := []*string{}
	for _, kind := range offered {
		if kind != string(stripe.PaymentMethodTypeLink) {
			others = append(others, stripe.String(kind))
		}
	}
	if len(others) == 0 || len(others) == len(offered) {
		return
	}
	params := &stripe.SetupIntentParams{PaymentMethodTypes: others}
	params.Context = ctx
	if _, err := stripeClient().SetupIntents.Update(sub.PendingSetupIntent.ID, params); err != nil {
		glog.Warningf("[stripe]payment sheet: subscription %s still offers Link for its trial: %s\n", sub.ID, err)
	}
}

// stripeCustomerIdForSession returns the network's Stripe customer, creating it
// (metadata network_id) on first use.
func stripeCustomerIdForSession(clientSession *session.ClientSession) (string, error) {
	return stripeCustomerIdForSessionWithKey(clientSession.Ctx, clientSession, stripeApiToken())
}

// Gives concurrent purchases one customer even when a create response was lost.
func stripeCustomerIdForSessionWithKey(ctx context.Context, clientSession *session.ClientSession, key string) (string, error) {
	if existing, _ := model.GetStripeCustomer(clientSession); existing != nil && *existing != "" {
		return *existing, nil
	}
	params := &stripe.CustomerParams{
		Metadata: map[string]string{stripeMetadataNetworkId: clientSession.ByJwt.NetworkId.String()},
	}
	// one customer per network: a keyed request's run again (provider_idempotency.go),
	// a concurrent purchase and a create whose response was lost all get the same one
	// while Stripe keeps the key
	params.Context = ctx
	params.SetIdempotencyKey("network-customer/" + clientSession.ByJwt.NetworkId.String())
	created, err := stripeClientForToken(key).Customers.New(params)
	if err != nil {
		return "", err
	}
	if err := model.CreateStripeCustomer(created.ID, clientSession); err != nil {
		// lost a race with a concurrent create: use the stored one
		if existing, _ := model.GetStripeCustomer(clientSession); existing != nil && *existing != "" {
			return *existing, nil
		}
		return "", err
	}
	return created.ID, nil
}

// shown when a network that already has a card plan starts another
const stripeAlreadySubscribedMessage = "You already have an active Pro subscription, so no new payment was made. Manage your subscription from your account."

// stripeSubscriptionBlocksNewPurchase reports whether a Stripe subscription is
// a live one that a new purchase would duplicate. A payment sheet the customer
// abandoned (still pending, no payment method) does not count, and neither
// does one refused for its card (subscription_stripe_card_check.go), whatever
// card it holds now; each is canceled and replaced by
// stripeCancelPendingPaymentSheetSubscriptions. One whose first payment Stripe is
// still taking doesn't count either (the owner, 2026-12-22: a payment is never
// blocked): both are credited if both are paid, one after the other, and one of
// them is turned off (crypto_other_plan.go). Nor does one that is canceled for the
// end of its period, which charges nothing any more, or one whose last payment
// failed: the new payment, once credited, ends that plan and its open invoice.
func stripeSubscriptionBlocksNewPurchase(sub *stripe.Subscription) bool {
	if sub == nil {
		return false
	}
	switch sub.Status {
	case stripe.SubscriptionStatusActive, stripe.SubscriptionStatusTrialing:
		if stripeSubscriptionEndsWithPeriod(sub) {
			return false
		}
	default:
		return false
	}
	if sub.Metadata[stripeMetadataPaymentSheet] == stripePaymentSheetPending &&
		(sub.DefaultPaymentMethod == nil || stripeCardCheckRefused(sub)) {
		return false
	}
	first := sub.LatestInvoice
	return first == nil || first.BillingReason != stripe.InvoiceBillingReasonSubscriptionCreate || first.Status != stripe.InvoiceStatusOpen
}

// stripeCustomerSubscription's endsWithPeriod, of stripe-go's subscription.
func stripeSubscriptionEndsWithPeriod(sub *stripe.Subscription) bool {
	if sub.CancelAtPeriodEnd {
		return true
	}
	if sub.CancelAt == 0 || sub.Items == nil {
		return false
	}
	return slices.ContainsFunc(sub.Items.Data, func(item *stripe.SubscriptionItem) bool {
		return sub.CancelAt <= item.CurrentPeriodEnd
	})
}

// stripeNewSubscriptionRefusal is the message a new card subscription is
// refused with, or "" when the network may start one. Only a card plan of its
// own that goes on refuses, so that a second tap charges nothing twice: the
// subscription behind its last Stripe window, or a live one of its Stripe
// customer, which covers a payment made before its webhook landed. A web checkout
// paid before its webhook landed is credited first (stripeCreditPaidProCheckouts).
// While Stripe can't say, an open window, running or waiting, refuses; with none, a
// Stripe error does not block the purchase.
//
// Any other plan is no refusal (the owner, 2026-12-22): the card is charged, the
// days it pays for start after the ones already paid for, and the other plan's
// renewal is turned off (subscription_stripe_paid_ahead.go). A card plan that was
// canceled is one of those, at once or for the end of its period, with days left or
// in its grace: it stays canceled. So is one whose last payment failed: it goes on
// failing until the new payment is credited, which ends it and its open invoice, so
// a form that is only opened costs the customer nothing. Before, one canceled for
// the end of its period refused a new one until then, and one that failed for as
// long as Stripe retried it.
//
// The last window is for a network that bought through web checkout: it has no
// stripe_customer row, so no customer leads to its card plan, and the payment sheet
// makes a new empty customer for it.
func stripeNewSubscriptionRefusal(clientSession *session.ClientSession, customerId string) string {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	stripeCreditPaidProCheckouts(clientSession)
	goesOn, known := stripeLastWindowSubscriptionGoesOn(ctx, networkId)
	if !known {
		goesOn = model.NetworkHasOpenSubscriptionRenewal(ctx, networkId, model.SubscriptionMarketStripe, server.NowUtc())
	}
	if goesOn || stripeCustomerSubscriptionGoesOn(customerId) {
		return stripeAlreadySubscribedMessage
	}
	return ""
}

// Whether a subscription of the customer ("" for none) is live and goes on. A Stripe
// error counts as none.
func stripeCustomerSubscriptionGoesOn(customerId string) bool {
	if customerId == "" {
		return false
	}
	params := &stripe.SubscriptionListParams{
		Customer: stripe.String(customerId),
		Status:   stripe.String("all"),
	}
	params.AddExpand("data.latest_invoice")
	iter := stripeClient().Subscriptions.List(params)
	for iter.Next() {
		if stripeSubscriptionBlocksNewPurchase(iter.Subscription()) {
			return true
		}
	}
	if err := iter.Err(); err != nil {
		glog.Infof("[stripe]could not list subscriptions for customer %s: %s\n", customerId, err)
	}
	return false
}

// Whether the subscription behind the network's last Stripe window is live, and not
// only to the end of its period, within the store lookup budget. Not known when the
// network never had one, or when Stripe can't say.
func stripeLastWindowSubscriptionGoesOn(ctx context.Context, networkId server.Id) (goesOn bool, known bool) {
	renewal := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketStripe)
	if renewal == nil || renewal.TransactionId == "" {
		return false, false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
	defer cancel()
	sub, err := stripeSubscriptionFromInvoice(lookupCtx, renewal.TransactionId)
	if err != nil {
		glog.Infof("[stripe]could not read the last window's subscription for network %s: %s\n", networkId, err)
		return false, false
	}
	return stripeSubscriptionBilling(sub.Status) && sub.Status != stripeSubscriptionStatusPastDue && !sub.endsWithPeriod(), true
}

// Cancels the customer's subscriptions still waiting for a payment sheet to
// finish, but the one made with keepIdempotencyKey ("" for none). Best effort.
func stripeCancelPendingPaymentSheetSubscriptions(customerId string, networkId server.Id, keepIdempotencyKey string) {
	stripeApi := stripeClient()
	iter := stripeApi.Subscriptions.List(&stripe.SubscriptionListParams{
		Customer: stripe.String(customerId),
		Status:   stripe.String("all"),
	})
	for iter.Next() {
		sub := iter.Subscription()
		if sub.Metadata[stripeMetadataPaymentSheet] != stripePaymentSheetPending {
			continue
		}
		if keepIdempotencyKey != "" && sub.Metadata[stripeMetadataIdempotencyKey] == keepIdempotencyKey {
			// made by an earlier run of the request asking now
			continue
		}
		switch sub.Status {
		case stripe.SubscriptionStatusCanceled, stripe.SubscriptionStatusIncompleteExpired:
			continue
		}
		if _, err := stripeApi.Subscriptions.Cancel(sub.ID, nil); err != nil {
			glog.Infof("[stripe]could not cancel pending subscription %s for network %s: %s\n", sub.ID, networkId, err)
		} else {
			glog.Infof("[stripe]canceled abandoned payment sheet subscription %s for network %s\n", sub.ID, networkId)
		}
	}
	if err := iter.Err(); err != nil {
		glog.Infof("[stripe]could not list subscriptions for customer %s: %s\n", customerId, err)
	}
}

// ----- the Checkout path -----

// stripeCheckoutTierAndDiscount is what StripeCreateCheckoutSession needs from the
// onboarding and re-engagement programs: the tier's price id for the item, the
// coupon to apply when the caller's welcome offer is redeemable (yearly only),
// or the promotion code of the caller's win-back offer (monthly only) with the
// customer the code is restricted to, which the session must be created for.
// The metadata to stamp on the subscription is returned as well.
func stripeCheckoutTierAndDiscount(
	itemId string,
	storefrontCountry string,
	clientSession *session.ClientSession,
) (priceId string, discounts []*stripe.CheckoutSessionDiscountParams, metadata map[string]string, customerId string, err error) {
	plan := model.PlanMonthly
	if itemId == StripeItemProYearly {
		plan = model.PlanYearly
	}
	tier := ResolvePurchasePriceTier(clientSession, storefrontCountry)
	priceId, err = StripePriceIdForTier(tier.Tier, plan)
	if err != nil {
		return "", nil, nil, "", err
	}
	metadata = map[string]string{
		stripeMetadataPlan:      plan,
		stripeMetadataPriceTier: tier.Tier.Name,
	}
	if evidence := tier.Evidence.stripe().metadataValue(); evidence != "" {
		metadata[stripeMetadataPriceTierEvidence] = evidence
	}
	if couponId, offer := stripeOnboardingDiscount(clientSession, plan); offer != nil && couponId != "" {
		discounts = []*stripe.CheckoutSessionDiscountParams{{Coupon: stripe.String(couponId)}}
		metadata[stripeMetadataOnboardingOffer] = "1"
		return priceId, discounts, metadata, "", nil
	}
	if stripeWinbackOfferForPurchase(clientSession, plan, tier.Tier.PriceUsd(plan), server.NowUtc()) != nil {
		// only a network with an offer to apply gets a customer made here
		id, customerErr := stripeCustomerIdForSession(clientSession)
		if customerErr != nil {
			glog.Errorf("[stripe]checkout: no customer for the win-back offer of network %s: %s\n", clientSession.ByJwt.NetworkId, customerErr)
			return priceId, nil, metadata, "", nil
		}
		if promotionCodeId, winbackOffer := stripeWinbackDiscount(clientSession, plan, tier.Tier.PriceUsd(plan), id); winbackOffer != nil {
			discounts = []*stripe.CheckoutSessionDiscountParams{{PromotionCode: stripe.String(promotionCodeId)}}
			metadata[stripeMetadataWinbackOffer] = winbackOffer.OfferId.String()
			return priceId, discounts, metadata, id, nil
		}
	}
	return priceId, nil, metadata, "", nil
}

// ----- webhooks -----

// stripeHandleInvoicePaidWithOnboarding wraps stripeHandleInvoicePaid: it holds
// back the $0 trial invoice of a payment sheet whose card is not attached yet,
// credits no trial refused for its card (subscription_stripe_card_check.go),
// and after a credit it records the price tier on the subscription row and
// stamps the welcome offer redeemed.
func stripeHandleInvoicePaidWithOnboarding(
	invoice *StripeEventInvoiceObject,
	clientSession *session.ClientSession,
) (*StripeWebhookResult, error) {
	if _, err := stripeCreditInvoiceWithOnboarding(invoice, clientSession); err != nil {
		return nil, err
	}
	return &StripeWebhookResult{}, nil
}

// stripeCreditInvoiceWithOnboarding is stripeHandleInvoicePaidWithOnboarding,
// with the card check's refusal for the purchase report: refusal is set, and
// nothing stays credited, when the invoice's trial was refused for its card,
// by this call or another one. A $0 invoice of ours is credited only to be
// checked once more: the subscription is read again after the credit, and a
// refusal stamped meanwhile by a pass that raced this one ends the window the
// credit wrote (stripeRevokeRefusedTrialCredit; the refusing pass reads the
// ledger after its stamp, so one of the two always sees the other). A refusal
// with an error is still a refusal; the error is a step of it to try again
// (the webhook's redelivery does).
func stripeCreditInvoiceWithOnboarding(
	invoice *StripeEventInvoiceObject,
	clientSession *session.ClientSession,
) (refusal *OnboardingError, returnErr error) {
	ctx := clientSession.Ctx
	sub, err := stripeSubscriptionForInvoice(ctx, invoice.Id)
	if err != nil {
		if invoice.Total == 0 {
			// a trial invoice's hold and card check need its subscription
			return nil, err
		}
		// a paid invoice credits without it; only its onboarding records wait
		glog.Infof("[stripe]invoice %s: %s\n", invoice.Id, err)
	}
	decision, err := stripeInvoiceTrialCardGate(sub, invoice, server.NowUtc(), false, func() bool {
		_, credited := stripeInvoiceLedgerNetworkIdFunc(ctx, invoice.Id)
		return credited
	})
	switch decision {
	case stripeTrialCardHeld:
		glog.Infof("[stripe]invoice %s: trial invoice of pending payment sheet subscription %s; crediting waits for the card\n", invoice.Id, sub.ID)
		return nil, nil
	case stripeTrialCardRefused:
		glog.Infof("[stripe]invoice %s: the trial of subscription %s was refused for its card; not credited\n", invoice.Id, sub.ID)
		// the stamp names why: the gate leaves it on sub when it refuses
		return stripeCardCheckRefusalError(sub.Metadata[stripeMetadataCardCheck]), err
	case stripeTrialCardRevoked:
		glog.Infof("[stripe]invoice %s: the trial of subscription %s was refused for its card after its credit; the window ends\n", invoice.Id, sub.ID)
		if revokeErr := stripeRevokeRefusedTrialCredit(ctx, sub, invoice.Id); revokeErr != nil {
			err = errors.Join(err, revokeErr)
		}
		return stripeCardCheckRefusalError(sub.Metadata[stripeMetadataCardCheck]), err
	}
	if err != nil {
		return nil, err
	}
	if _, err := stripeHandleInvoicePaid(invoice, clientSession); err != nil {
		var unresolved *stripeInvoiceDestinationUnresolvedError
		if errors.As(err, &unresolved) {
			_, err := stripeAcknowledgeUnresolvedInvoice(ctx, invoice, unresolved)
			return nil, err
		}
		return nil, err
	}
	if sub != nil && invoice.Total == 0 && sub.Metadata[stripeMetadataNetworkId] != "" {
		// the credit is in: a refusal another pass stamped since ends it
		read, err := stripeClient().Subscriptions.Get(sub.ID, nil)
		if err != nil {
			// the credit stands until a later pass (a redelivery, the report)
			// reads the stamp
			return nil, fmt.Errorf("read subscription %s after the credit of invoice %s: %w", sub.ID, invoice.Id, err)
		}
		if stripeCardCheckRefused(read) {
			glog.Infof("[stripe]invoice %s: the card of subscription %s was refused while its trial was credited; the window ends\n", invoice.Id, sub.ID)
			return stripeCardCheckRefusalError(read.Metadata[stripeMetadataCardCheck]), stripeRevokeRefusedTrialCredit(ctx, read, invoice.Id)
		}
	}
	stripeSetBilledRegion(ctx, sub, invoice)
	// a Team subscription has no onboarding offer, trial or win-back
	if sub != nil && !stripeTeamMarked(sub.Metadata) {
		stripeRecordOnboardingForInvoice(clientSession, sub, invoice.Id)
		stripeRecordTrialOutcomeForInvoice(ctx, sub, invoice)
		stripeRecordWinbackForInvoice(ctx, sub)
	}
	return nil, nil
}

// stripePlanForSubscription is yearly or monthly from the subscription's first
// recurring price, "" when unknown.
func stripePlanForSubscription(sub *stripe.Subscription) string {
	if sub == nil || sub.Items == nil {
		return ""
	}
	for _, item := range sub.Items.Data {
		if item == nil || item.Price == nil || item.Price.Recurring == nil {
			continue
		}
		switch item.Price.Recurring.Interval {
		case stripe.PriceRecurringIntervalYear:
			return model.PlanYearly
		case stripe.PriceRecurringIntervalMonth:
			return model.PlanMonthly
		}
	}
	return ""
}

// stripeRecordTrialOutcomeForInvoice writes trial.converted when a
// subscription that had a trial is charged a non-zero invoice: the trial's
// first paid period (mmm/onboarding/PLAN.md "MEASUREMENT", S3).
func stripeRecordTrialOutcomeForInvoice(ctx context.Context, sub *stripe.Subscription, invoice *StripeEventInvoiceObject) {
	if sub == nil || invoice == nil || invoice.Total <= 0 || sub.TrialEnd <= 0 || stripePaidAheadInvoice(sub.Metadata, sub.TrialEnd) != "" {
		return
	}
	if invoice.BillingReason == stripeInvoiceBillingReasonSubscriptionUpdate {
		// a plan change, which can end days paid ahead
		return
	}
	networkId, err := server.ParseId(sub.Metadata[stripeMetadataNetworkId])
	if err != nil {
		return
	}
	if !server.NowUtc().After(time.Unix(sub.TrialEnd, 0).UTC().Add(-24 * time.Hour)) {
		// a paid invoice while the trial is running is a plan change, not
		// the conversion
		return
	}
	if RecordTrialConverted(ctx, networkId, model.OnboardingStoreStripe, stripePlanForSubscription(sub)) {
		glog.Infof("[onboarding]trial converted on stripe by network %s (invoice %s)\n", networkId, invoice.Id)
	}
}

// stripeEventSubscriptionObject is the customer.subscription.deleted payload's
// fields the trial outcome needs.
type stripeEventSubscriptionObject struct {
	Id         string            `json:"id"`
	Status     string            `json:"status"`
	TrialEnd   int64             `json:"trial_end"`
	EndedAt    int64             `json:"ended_at"`
	CanceledAt int64             `json:"canceled_at"`
	Metadata   map[string]string `json:"metadata"`
	Items      *struct {
		Data []struct {
			Price *struct {
				Recurring *struct {
					Interval string `json:"interval"`
				} `json:"recurring"`
			} `json:"price"`
		} `json:"data"`
	} `json:"items"`
}

func (self *stripeEventSubscriptionObject) plan() string {
	if self.Items == nil {
		return ""
	}
	for _, item := range self.Items.Data {
		if item.Price == nil || item.Price.Recurring == nil {
			continue
		}
		switch item.Price.Recurring.Interval {
		case "year":
			return model.PlanYearly
		case "month":
			return model.PlanMonthly
		}
	}
	return ""
}

// stripeHandleSubscriptionDeleted writes trial.cancelled when a subscription
// with a trial ends before (or at) the trial's end: the trial never became a
// paid period. Always 200. It does not end Pro: the same webhook ends a window
// no payment paid for at once (stripeEndDeletedSubscriptionUnpaidWindows), and
// the hourly reconciler ends a requested cancel's paid window once its paid
// period is over (reconcileStripe).
func stripeHandleSubscriptionDeleted(object json.RawMessage, clientSession *session.ClientSession) (*StripeWebhookResult, error) {
	var sub stripeEventSubscriptionObject
	if err := json.Unmarshal(object, &sub); err != nil {
		glog.Warningf("[onboarding]could not parse deleted subscription: %s\n", err)
		return &StripeWebhookResult{}, nil
	}
	if sub.TrialEnd <= 0 || stripePaidAheadInvoice(sub.Metadata, sub.TrialEnd) != "" {
		return &StripeWebhookResult{}, nil
	}
	if stripeTrialRefusalAsks(sub.Metadata[stripeMetadataCardCheck]) {
		// refused with a question: the trial never started
		return &StripeWebhookResult{}, nil
	}
	networkId, err := server.ParseId(sub.Metadata[stripeMetadataNetworkId])
	if err != nil {
		return &StripeWebhookResult{}, nil
	}
	endedAt := server.NowUtc()
	if 0 < sub.EndedAt {
		endedAt = time.Unix(sub.EndedAt, 0).UTC()
	}
	trialEnd := time.Unix(sub.TrialEnd, 0).UTC()
	if sub.Status != string(stripe.SubscriptionStatusTrialing) && trialEnd.Add(24*time.Hour).Before(endedAt) {
		// ended after a paid period began
		return &StripeWebhookResult{}, nil
	}
	if storeTrialCancelled(clientSession.Ctx, networkId, model.OnboardingStoreStripe, sub.plan(), endedAt) {
		glog.Infof("[onboarding]trial cancelled on stripe by network %s (subscription %s)\n", networkId, sub.Id)
	}
	return &StripeWebhookResult{}, nil
}

// stripeSubscriptionForInvoice fetches the subscription an invoice bills, with
// its default payment method expanded for the trial card check. nil when the
// invoice is not a subscription's or Stripe does not know it; an error when
// Stripe could not be read.
func stripeSubscriptionForInvoice(ctx context.Context, invoiceId string) (*stripe.Subscription, error) {
	if invoiceId == "" {
		return nil, nil
	}
	// the key the read starts with is the key its last call sends
	stripeApi := stripeClient()
	fullInvoice, err := server.HttpGetRequireStatusOk[*stripeInvoiceSubscriptionRef](
		ctx,
		fmt.Sprintf("%s/v1/invoices/%s", stripeApiBaseUrl, invoiceId),
		func(header http.Header) {
			header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
		},
		server.ResponseJsonObject[*stripeInvoiceSubscriptionRef],
	)
	if err != nil {
		var statusErr *server.HttpStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("could not read invoice %s: %w", invoiceId, err)
	}
	if fullInvoice == nil {
		return nil, nil
	}
	subscriptionId := fullInvoice.subscriptionId()
	if subscriptionId == "" {
		return nil, nil
	}
	params := &stripe.SubscriptionParams{}
	params.AddExpand("default_payment_method")
	sub, err := stripeApi.Subscriptions.Get(subscriptionId, params)
	if err != nil {
		if stripeErrorStatus(err) == http.StatusNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("could not read subscription %s: %w", subscriptionId, err)
	}
	return sub, nil
}

// stripeInvoiceSubscriptionRef reads the subscription id off an invoice in both
// API shapes: the top-level `subscription` (older versions) and
// `parent.subscription_details.subscription` (2025+), plus the line items.
type stripeInvoiceSubscriptionRef struct {
	Subscription json.RawMessage `json:"subscription"`
	Parent       *struct {
		SubscriptionDetails *struct {
			Subscription json.RawMessage `json:"subscription"`
		} `json:"subscription_details"`
	} `json:"parent"`
	Lines *struct {
		Data []struct {
			Subscription json.RawMessage `json:"subscription"`
		} `json:"data"`
	} `json:"lines"`
}

func stripeIdFromRaw(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var id string
	if err := json.Unmarshal(raw, &id); err == nil {
		return id
	}
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.ID
	}
	return ""
}

func (self *stripeInvoiceSubscriptionRef) subscriptionId() string {
	if id := stripeIdFromRaw(self.Subscription); id != "" {
		return id
	}
	if self.Parent != nil && self.Parent.SubscriptionDetails != nil {
		if id := stripeIdFromRaw(self.Parent.SubscriptionDetails.Subscription); id != "" {
			return id
		}
	}
	if self.Lines != nil {
		for _, line := range self.Lines.Data {
			if id := stripeIdFromRaw(line.Subscription); id != "" {
				return id
			}
		}
	}
	return ""
}

// stripeRecordOnboardingForInvoice stamps the price tier on the credited renewal
// row and redeems the welcome offer when the subscription carries it.
func stripeRecordOnboardingForInvoice(clientSession *session.ClientSession, sub *stripe.Subscription, invoiceId string) {
	networkId, err := server.ParseId(sub.Metadata[stripeMetadataNetworkId])
	if err != nil {
		return
	}
	if tierName := sub.Metadata[stripeMetadataPriceTier]; tierName != "" {
		model.SetSubscriptionRenewalPriceTierByTransaction(clientSession.Ctx, networkId, model.SubscriptionMarketStripe, invoiceId, tierName)
	}
	if sub.Metadata[stripeMetadataOnboardingOffer] == "1" {
		if model.RedeemOnboardingOffer(clientSession.Ctx, networkId, model.OnboardingStoreStripe, server.NowUtc()) {
			glog.Infof("[onboarding]offer redeemed on stripe by network %s (invoice %s)\n", networkId, invoiceId)
		}
	}
}

type stripeEventSetupIntentObject struct {
	Id            string          `json:"id"`
	Customer      json.RawMessage `json:"customer"`
	PaymentMethod json.RawMessage `json:"payment_method"`
	Status        string          `json:"status"`
}

type stripeEventPaymentMethodObject struct {
	Id       string          `json:"id"`
	Customer json.RawMessage `json:"customer"`
	Card     *struct {
		Country string `json:"country"`
		Checks  *struct {
			CvcCheck string `json:"cvc_check"`
		} `json:"checks"`
	} `json:"card"`
	BillingDetails *struct {
		Address *struct {
			Country string `json:"country"`
		} `json:"address"`
	} `json:"billing_details"`
}

type stripeEventCustomerObject struct {
	Id      string `json:"id"`
	Address *struct {
		Country string `json:"country"`
	} `json:"address"`
	InvoiceSettings *struct {
		DefaultPaymentMethod json.RawMessage `json:"default_payment_method"`
	} `json:"invoice_settings"`
}

// stripeHandleSetupIntentSucceeded: the payment sheet's card is attached. Resolve
// the tier from the card and finalize the subscription.
func stripeHandleSetupIntentSucceeded(object json.RawMessage, clientSession *session.ClientSession) (*StripeWebhookResult, error) {
	var setupIntent stripeEventSetupIntentObject
	if err := json.Unmarshal(object, &setupIntent); err != nil {
		return nil, fmt.Errorf("failed to parse setup intent: %v", err)
	}
	customerId := stripeIdFromRaw(setupIntent.Customer)
	paymentMethodId := stripeIdFromRaw(setupIntent.PaymentMethod)
	if customerId == "" {
		return &StripeWebhookResult{}, nil
	}
	country := ""
	if paymentMethodId != "" {
		country = stripePaymentMethodCountry(paymentMethodId)
	}
	if finalized := stripeFinalizeTierForCustomer(clientSession, customerId, country); finalized.Err != nil {
		// a trial's card could not be judged: Stripe delivers the event again
		return nil, finalized.Err
	}
	return &StripeWebhookResult{}, nil
}

// stripeHandlePaymentMethodAttached: a card was attached to a customer (Checkout
// or the sheet). Resolve the tier from the card's billing country.
func stripeHandlePaymentMethodAttached(object json.RawMessage, clientSession *session.ClientSession) (*StripeWebhookResult, error) {
	var paymentMethod stripeEventPaymentMethodObject
	if err := json.Unmarshal(object, &paymentMethod); err != nil {
		return nil, fmt.Errorf("failed to parse payment method: %v", err)
	}
	customerId := stripeIdFromRaw(paymentMethod.Customer)
	if customerId == "" {
		return &StripeWebhookResult{}, nil
	}
	country := ""
	if paymentMethod.BillingDetails != nil && paymentMethod.BillingDetails.Address != nil {
		country = paymentMethod.BillingDetails.Address.Country
	}
	if country == "" && paymentMethod.Card != nil {
		country = paymentMethod.Card.Country
	}
	if paymentMethod.Card != nil && paymentMethod.Card.Checks != nil &&
		paymentMethod.Card.Checks.CvcCheck == string(stripe.PaymentMethodCardChecksCVCCheckFail) {
		// a card refused for its CVC check (subscription_stripe_card_check.go)
		// says nothing about where the customer is billed
		country = ""
	}
	if finalized := stripeFinalizeTierForCustomer(clientSession, customerId, country); finalized.Err != nil {
		// a trial's card could not be judged: Stripe delivers the event again
		return nil, finalized.Err
	}
	return &StripeWebhookResult{}, nil
}

// stripeHandleCustomerUpdated: the customer's address or default payment method
// changed. Re-resolve the tier from the default card, else the address.
func stripeHandleCustomerUpdated(object json.RawMessage, clientSession *session.ClientSession) (*StripeWebhookResult, error) {
	var c stripeEventCustomerObject
	if err := json.Unmarshal(object, &c); err != nil {
		return nil, fmt.Errorf("failed to parse customer: %v", err)
	}
	if c.Id == "" {
		return &StripeWebhookResult{}, nil
	}
	country := ""
	if c.InvoiceSettings != nil {
		if paymentMethodId := stripeIdFromRaw(c.InvoiceSettings.DefaultPaymentMethod); paymentMethodId != "" {
			country = stripePaymentMethodCountry(paymentMethodId)
		}
	}
	if country == "" && c.Address != nil {
		country = c.Address.Country
	}
	if country == "" {
		return &StripeWebhookResult{}, nil
	}
	if finalized := stripeFinalizeTierForCustomer(clientSession, c.Id, country); finalized.Err != nil {
		// a trial's card could not be judged: Stripe delivers the event again
		return nil, finalized.Err
	}
	return &StripeWebhookResult{}, nil
}

// stripePaymentMethodCountry is the billing country of a payment method: the
// billing address country, else the card's issuing country. "" for a card
// whose CVC check failed: it is refused for a trial
// (subscription_stripe_card_check.go), and says nothing about where the
// customer is billed.
func stripePaymentMethodCountry(paymentMethodId string) string {
	pm, err := stripeClient().PaymentMethods.Get(paymentMethodId, nil)
	if err != nil || pm == nil {
		return ""
	}
	if stripeCardCvcFailed(pm) {
		return ""
	}
	if pm.BillingDetails != nil && pm.BillingDetails.Address != nil && pm.BillingDetails.Address.Country != "" {
		return pm.BillingDetails.Address.Country
	}
	if pm.Card != nil {
		return pm.Card.Country
	}
	return ""
}

// stripeFinalizeResult is what stripeFinalizeTierForCustomer did with the
// customer's payment sheet trials and their cards.
type stripeFinalizeResult struct {
	// the payment sheet subscriptions whose trial is refused for its card
	// (subscription_stripe_card_check.go), by this call or an earlier one
	Refused map[string]bool
	// why each refused subscription was refused, its card_check stamp
	// (stripeCardCheckCvcFailed, stripeCardCheckDeclined); "" when not known,
	// which the report answers as a failed CVC check
	RefusalReasons map[string]string
	// the payment sheet subscriptions this call marked attached
	Attached map[string]bool
	// a trial's card could not be read, or its refusal not written: that
	// subscription stays pending with nothing credited, and the caller tries
	// again (a webhook through Stripe's redelivery, the report through the
	// app's retry, the abandoned-sheet sweep's next run)
	Err error
}

// stripeFinalizeTierForCustomer records the customer's billing country and
// brings every subscription still in its trial (or waiting on the payment sheet)
// onto the tier its signals agree on once that country joins them
// (stripeFinalizedPriceTier): a regional card alone never makes a subscription
// priced at the standard tier regional. The item price is switched BEFORE the
// trial ends (nothing has been charged yet, no proration), the metadata is
// updated, a pending payment sheet is marked attached and its trial invoice is
// credited now.
//
// A pending sheet's trial is judged by the card on its own subscription,
// never the customer's default: the sheet puts its card there, and an older
// default judged before the new card lands would refuse a good card. It is
// attached once that card passed the card check, which also clears the
// refusal of an earlier card; a card whose CVC check failed, whose bank
// declined its authorization, or that no authorization could judge
// (subscription_stripe_card_authorization.go), is refused instead
// (stripeRefuseTrialCard), unless the trial was credited before the check,
// whose window runs out as it is. A check that decided nothing (no answer in
// time) leaves the sheet pending and sets Err. A credit that lands while the
// card is refused ends again (stripeRevokeRefusedTrialCredit). Idempotent, so
// any of the three webhooks, the purchase report and the abandoned-sheet
// sweep may run it: they share the authorizations of a card.
func stripeFinalizeTierForCustomer(clientSession *session.ClientSession, customerId string, countryCode string) *stripeFinalizeResult {
	result := &stripeFinalizeResult{Refused: map[string]bool{}, RefusalReasons: map[string]string{}, Attached: map[string]bool{}}
	networkId := model.GetStripeCustomerNetworkId(clientSession.Ctx, customerId)
	if networkId == nil {
		// not a customer of ours (a buy-data checkout customer, or a legacy one)
		return result
	}
	code := model.NormalizeCountryCode(countryCode)
	if code != "" {
		model.SetStripeCustomerBillingCountry(clientSession.Ctx, customerId, code)
	}
	now := server.NowUtc()

	listParams := &stripe.SubscriptionListParams{
		Customer: stripe.String(customerId),
		Status:   stripe.String("all"),
	}
	// each subscription's card, for the trial card check
	listParams.AddExpand("data.default_payment_method")
	stripeApi := stripeClient()
	iter := stripeApi.Subscriptions.List(listParams)
	for iter.Next() {
		sub := iter.Subscription()
		if sub.Metadata[stripeMetadataNetworkId] != networkId.String() {
			continue
		}
		switch sub.Status {
		case stripe.SubscriptionStatusCanceled, stripe.SubscriptionStatusIncompleteExpired, stripe.SubscriptionStatusUnpaid:
			continue
		}
		plan := sub.Metadata[stripeMetadataPlan]
		currentTier := sub.Metadata[stripeMetadataPriceTier]
		pending := sub.Metadata[stripeMetadataPaymentSheet] == stripePaymentSheetPending
		inTrial := stripeSubscriptionInTrial(sub, now)

		metadata := map[string]string{}
		// the sheet's card, once it passed the card check
		var sheetCard *stripe.PaymentMethod
		if pending && sub.Status == stripe.SubscriptionStatusTrialing {
			// a payment sheet's trial: the card on its own subscription is
			// checked before the sheet is attached and the trial credited
			// (subscription_stripe_card_check.go)
			refused := stripeCardCheckRefused(sub)
			if reason := sub.Metadata[stripeMetadataCardCheck]; stripeTrialRefusalAsks(reason) {
				// no new card starts it: only its cancel is left to do
				result.Refused[sub.ID] = true
				result.RefusalReasons[sub.ID] = reason
				if err := stripeCancelRefusedTrial(sub); err != nil {
					glog.Errorf("[stripe]card check: %s\n", err)
					result.Err = err
				}
				continue
			}
			card, err := stripeSubscriptionCard(sub, false)
			if err != nil {
				glog.Errorf("[stripe]card check: %s\n", err)
				result.Err = err
				continue
			}
			if card == nil {
				// no card on the subscription yet: still waiting on the sheet
				// (or on a new card after a refused one)
				if refused {
					result.Refused[sub.ID] = true
					result.RefusalReasons[sub.ID] = sub.Metadata[stripeMetadataCardCheck]
				}
				continue
			}
			refusal := ""
			if stripeCardCvcFailed(card) {
				refusal = stripeCardCheckCvcFailed
			}
			// a trial credited before the check (the reconcile once credited
			// pending sheets) runs out as it is: never refused, whatever it is
			// paid with, and its card never authorized
			credited := stripePaymentSheetTrialCredited(clientSession.Ctx, sub)
			if refusal != "" && credited {
				continue
			}
			if refusal == "" && !credited {
				// the card passed its CVC check: only its bank's approval
				// starts the trial
				decided, err := stripeTrialCardRefusal(sub, card, stripeCardCheckFlowPaymentSheet)
				if err != nil {
					// nothing decided: the sheet stays pending, uncredited
					glog.Errorf("[stripe]card check: %s\n", err)
					result.Err = err
					continue
				}
				refusal = decided
			}
			if refusal != "" {
				result.Refused[sub.ID] = true
				result.RefusalReasons[sub.ID] = refusal
				if err := stripeRefuseTrialCard(sub, card, refusal); err != nil {
					glog.Errorf("[stripe]card check: %s\n", err)
					result.Err = err
				}
				// a credit that raced the refusal: the ledger is read again now
				// the stamp is on, and a window credited meanwhile ends
				if sub.LatestInvoice != nil && sub.LatestInvoice.ID != "" {
					if _, credited := stripeInvoiceLedgerNetworkIdFunc(clientSession.Ctx, sub.LatestInvoice.ID); credited {
						if err := stripeRevokeRefusedTrialCredit(clientSession.Ctx, sub, sub.LatestInvoice.ID); err != nil {
							glog.Errorf("[stripe]card check: %s\n", err)
							result.Err = err
						}
					}
				}
				continue
			}
			if refused {
				// a card that passed replaces the refused one: the refusal clears
				// with the attach
				metadata[stripeMetadataCardCheck] = ""
			}
			sheetCard = card
		}

		var items []*stripe.SubscriptionItemsParams
		// the card a trial's tier was locked to by this call, when it moved the
		// tier after an earlier lock
		movedAfterLockCard := ""
		if sub.Status == stripe.SubscriptionStatusTrialing && plan != "" && (inTrial || pending) {
			// a trial's tier is decided by its card when it starts, and moves
			// only for a new card (subscription_stripe_trial_tier.go): never
			// for an address or a re-sent event
			card := sheetCard
			if card == nil && !pending {
				read, err := stripeSubscriptionCard(sub, true)
				if err != nil {
					glog.Errorf("[stripe]trial tier: %s\n", err)
				}
				card = read
			}
			decision := decideStripeTrialTier(sub.Metadata, card, pending)
			if update := stripeTrialTierUpdate(sub, decision); update != nil {
				for key, value := range update.Metadata {
					metadata[key] = value
				}
				items = update.Items
				if items != nil {
					glog.Infof(
						"[stripe]subscription %s for network %s moves from tier %s to %s (the trial's card, signals %v) before the trial ends\n",
						sub.ID, networkId, currentTier, decision.Tier.Name, decision.Evidence.Signals,
					)
					if decision.MovedAfterLock {
						movedAfterLockCard = decision.Lock
					}
				}
			}
		} else if code != "" && plan != "" && pending {
			// a payment sheet's first period outside a trial (the monthly
			// plan): priced by the billing country as before
			tier, evidence := stripeFinalizedPriceTier(sub.Metadata, code)
			if tier.Name != currentTier {
				priceId, err := StripePriceIdForTier(tier, plan)
				if err != nil {
					glog.Errorf("[stripe]could not resolve %s price for tier %s: %s\n", plan, tier.Name, err)
				} else if sub.Items != nil && len(sub.Items.Data) == 1 {
					items = []*stripe.SubscriptionItemsParams{{
						ID:    stripe.String(sub.Items.Data[0].ID),
						Price: stripe.String(priceId),
					}}
					metadata[stripeMetadataPriceTier] = tier.Name
					if value := evidence.metadataValue(); value != "" {
						metadata[stripeMetadataPriceTierEvidence] = value
					}
					glog.Infof(
						"[stripe]subscription %s for network %s moves from tier %s to %s (billing country %s, signals %v) before the trial ends\n",
						sub.ID, networkId, currentTier, tier.Name, code, evidence.Signals,
					)
				}
			}
		}
		if pending && (sub.DefaultPaymentMethod != nil || code != "") {
			metadata[stripeMetadataPaymentSheet] = stripePaymentSheetAttached
		}
		if len(metadata) == 0 {
			continue
		}
		params := &stripe.SubscriptionParams{Metadata: metadata}
		if items != nil {
			params.Items = items
			params.ProrationBehavior = stripe.String("none")
		}
		updated, err := stripeApi.Subscriptions.Update(sub.ID, params)
		if err != nil {
			glog.Errorf("[stripe]could not update subscription %s: %s\n", sub.ID, err)
			continue
		}
		if movedAfterLockCard != "" {
			// a new card moved a locked trial's price: told before any charge
			stripeNoticeTrialPriceChanged(clientSession.Ctx, *networkId, updated, movedAfterLockCard)
		}
		if pending && metadata[stripeMetadataPaymentSheet] == stripePaymentSheetAttached {
			result.Attached[sub.ID] = true
			if updated.LatestInvoice != nil {
				// the trial invoice held back while the sheet was pending credits now
				stripeCreditHeldInvoice(clientSession, updated.LatestInvoice.ID, customerId)
			}
		}
	}
	if err := iter.Err(); err != nil {
		glog.Errorf("[stripe]could not list subscriptions for customer %s: %s\n", customerId, err)
	}
	return result
}

// stripeCreditHeldInvoice runs the invoice.paid crediting for an invoice whose
// webhook was answered without a credit (the pending payment sheet).
func stripeCreditHeldInvoice(clientSession *session.ClientSession, invoiceId string, customerId string) {
	if invoiceId == "" {
		return
	}
	total := 0
	fullInvoice, err := server.HttpGetRequireStatusOk[*struct {
		Total  int    `json:"total"`
		Status string `json:"status"`
	}](
		clientSession.Ctx,
		fmt.Sprintf("%s/v1/invoices/%s", stripeApiBaseUrl, invoiceId),
		func(header http.Header) {
			header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
		},
		server.ResponseJsonObject[*struct {
			Total  int    `json:"total"`
			Status string `json:"status"`
		}],
	)
	if err == nil && fullInvoice != nil {
		if fullInvoice.Status != "paid" {
			// not paid yet: the regular invoice.paid webhook will credit it
			return
		}
		total = fullInvoice.Total
	}
	if _, err := stripeHandleInvoicePaidWithOnboarding(&StripeEventInvoiceObject{
		Id:       invoiceId,
		Total:    total,
		Customer: customerId,
	}, clientSession); err != nil {
		glog.Errorf("[stripe]could not credit held invoice %s: %s\n", invoiceId, err)
	}
}
