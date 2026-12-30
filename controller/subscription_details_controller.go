package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The "Manage subscription" screen.
//
// GET /subscription/balance lists the stores billing a network as bare
// {store, plan} pairs (its wire shape is frozen: shipped native apps parse it),
// and the web used to send every "Manage" tap to the Stripe billing portal,
// which answers "No stripe customer found" for a network billed by the App
// Store, Google Play or Solana. This file is the smart version: one entry per
// store with the window it bought, whether the store will renew it, and the
// control that stops it -- a server-side cancel for Stripe, the store's own
// subscriptions page for Apple/Google, nothing for a one-time USDC payment.
//
// Every store lookup is best-effort: a store API that is down or slow yields
// auto_renew null for that entry, never an error result. The enriched result
// is cached per network for a minute so reopening the screen does not hammer
// Stripe/Play/Apple; cancel and resume invalidate it.

const subscriptionDetailsCacheTtl = 60 * time.Second

// how long the per-network invalidation counter lives; only its identity
// across one build matters, so anything longer than a build is enough
const subscriptionDetailsGenerationTtl = 24 * time.Hour

// per-store lookup budget; the screen waits on the slowest store
const subscriptionStoreLookupTimeout = 5 * time.Second

const appleManageSubscriptionsUrl = "https://apps.apple.com/account/subscriptions"
const googleManageSubscriptionsUrl = "https://play.google.com/store/account/subscriptions"

const SubscriptionCadenceYearly = "yearly"
const SubscriptionCadenceMonthly = "monthly"

type SubscriptionDetail struct {
	// the market: stripe | apple | apple_family | google | solana | monero | zcash | bittensor | bitcoin | ethereum | manual | x402 | "" (unknown)
	Store string `json:"store"`
	// the wire plan value ("supporter"); the ui names it Pro
	Plan string `json:"plan"`
	// the plan's name: "Pro", or "Pro (Founder)" for a network that keeps the
	// limits of the Founder cutoff (model.PlanLabel). Empty from an older
	// server, which a client reads as "Pro".
	PlanLabel string `json:"plan_label,omitempty"`
	// the network holds Pro (Founder): a client that names the plan in its own
	// language reads this rather than the label
	Founder bool `json:"founder,omitempty"`
	// yearly | monthly | "" when the store did not say and the window is ambiguous
	Cadence string `json:"cadence"`
	// the active renewal window; EndTime is the expiry, or the next renewal
	// date when the store renews
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	// nil = unknown (the store lookup failed)
	AutoRenew *bool `json:"auto_renew"`
	// the store will let the current period run out and not bill again
	CancelAtPeriodEnd bool `json:"cancel_at_period_end"`
	// POST /subscription/cancel works for this entry (Stripe only)
	CanCancel bool `json:"can_cancel"`
	// where the customer manages it when we cannot (App Store / Google Play).
	// Google Play's names the subscription when its lookup named the product
	// (playSubscriptionManageUrl), else it is Play's subscriptions center
	ManageUrl string `json:"manage_url"`
	// the store handle, for support: invoice id (stripe), original transaction
	// id (apple), purchase token (google), payment reference (solana), invoice
	// id (monero, zcash, bittensor, bitcoin, ethereum, and solana paid in SOL)
	TransactionId string `json:"transaction_id,omitempty"`
	// a one-time crypto year's coin: usdc_solana | sol | xmr | zec | tao |
	// btc | eth. USDC and native SOL share the solana store; this tells them
	// apart for the whole term. Left out for the other stores
	CryptoAsset string `json:"crypto_asset,omitempty"`
	// the store is retrying a renewal whose payment did not go through (Stripe
	// past_due or unpaid): the customer should update the payment method
	// (POST /stripe/customer-portal with flow payment_method_update) or pay
	// PaymentUrl
	PastDue bool `json:"past_due"`
	// the failing renewal's Stripe-hosted invoice page, where another card pays
	// it at once; "" when none is on file
	PaymentUrl string `json:"payment_url,omitempty"`
	// the store's free trial, while this entry is in it: when it ends and what
	// the store charges then (subscription_trial_status.go); nil otherwise, and
	// when the store did not say
	Trial *SubscriptionTrial `json:"trial,omitempty"`
	// a card plan bought beside other paid Pro, until the end of the days it
	// bought: they start after that Pro (subscription_stripe_paid_ahead.go). A
	// change to yearly takes nothing off its price and starts after them
	PaidAhead bool `json:"paid_ahead,omitempty"`
}

type SubscriptionDetailsResult struct {
	Subscriptions []*SubscriptionDetail `json:"subscriptions"`
	// Whether the network has Pro now, read for each answer. The entries don't tell: a payment that came back takes Pro
	// away while its subscription goes on, and a compute plan brings Pro with no entry.
	Pro bool `json:"pro"`
	// gate for the Stripe billing portal link: the portal errors without one.
	// True when the server can name the network's Stripe customer
	// (stripeNetworkHasCustomer), including a checkout's customer that has no
	// stripe_customer row.
	HasStripeCustomer bool      `json:"has_stripe_customer"`
	UpdateTime        time.Time `json:"update_time"`
}

// subscriptionStoreState is what one store says about its subscription.
type subscriptionStoreState struct {
	AutoRenew         *bool
	CancelAtPeriodEnd bool
	// the store's expiry / next renewal, when it knows better than our row
	EndTime *time.Time
	Cadence string
	// the store's subscription object id (Stripe sub_...), for cancel/resume
	StoreSubscriptionId string
	// the store still bills this (Stripe status active/trialing/past_due)
	Active bool
	// the store is retrying a failed renewal (Stripe status past_due/unpaid)
	PastDue bool
	// the App Store tries a failed renewal again after the entitlement ended, so
	// a plan that is no longer active may still charge
	BillingRetry bool
	// the store's free trial, while the subscription is in it
	Trial *SubscriptionTrial
	// why the subscription ended or will end, as the market says (D-QUOTA-18; downgrade_grace_kind.go);
	// MarketEndReasonUnknown where it does not say
	EndReason MarketEndReason
	// SubscriptionDetail.PaidAhead
	PaidAhead bool
	// the store's product for the subscription, while it has not expired:
	// Google Play's management page for exactly it names the product
	// (playSubscriptionManageUrl)
	ProductId string
	// the store's page for exactly this subscription, when the lookup can name
	// one; "" keeps the store's subscriptions page
	ManageUrl string
}

// subscriptionStoreLookupSet are the per-store questions. Replaceable by tests;
// the defaults call the store APIs through the same base-url/token seams the
// webhooks and the payment reconciler use.
type subscriptionStoreLookupSet struct {
	// customerId may be empty (no stripe_customer row: an older checkout);
	// invoiceId is the renewal's transaction id and resolves the subscription
	// through the invoice instead
	stripe func(ctx context.Context, customerId string, invoiceId string) (*subscriptionStoreState, error)
	apple  func(ctx context.Context, originalTransactionId string) (*subscriptionStoreState, error)
	google func(ctx context.Context, purchaseToken string) (*subscriptionStoreState, error)
	solana func(ctx context.Context, reference string) (*subscriptionStoreState, error)
	// intentId is the renewal's transaction id (gamma_credit.go)
	gamma func(ctx context.Context, intentId string) (*subscriptionStoreState, error)
}

var subscriptionStoreLookups = subscriptionStoreLookupSet{
	stripe: stripeLookupSubscriptionState,
	apple:  appleLookupSubscriptionState,
	google: playLookupSubscriptionState,
	solana: solanaLookupSubscriptionState,
	gamma:  gammaLookupSubscriptionState,
}

func subscriptionDetailsCacheKey(networkId server.Id) string {
	return fmt.Sprintf("subscription_details:%s", networkId)
}

func getSubscriptionDetailsCached(ctx context.Context, networkId server.Id) *SubscriptionDetailsResult {
	var result *SubscriptionDetailsResult
	server.Redis(ctx, func(r server.RedisClient) {
		value, err := r.Get(ctx, subscriptionDetailsCacheKey(networkId)).Bytes()
		if err != nil {
			// a miss or a cache error: rebuild
			return
		}
		cached := &SubscriptionDetailsResult{}
		if err := json.Unmarshal(value, cached); err != nil {
			return
		}
		result = cached
	})
	return result
}

func subscriptionDetailsGenerationKey(networkId server.Id) string {
	return fmt.Sprintf("subscription_details_generation:%s", networkId)
}

// The invalidation counter as it stands right now; a network that was never
// invalidated reads "0", the same value the write script assumes for a
// missing key.
func getSubscriptionDetailsGeneration(ctx context.Context, networkId server.Id) string {
	generation := "0"
	server.Redis(ctx, func(r server.RedisClient) {
		value, err := r.Get(ctx, subscriptionDetailsGenerationKey(networkId)).Result()
		if err == nil && value != "" {
			generation = value
		}
	})
	return generation
}

// Writes the cache only if no invalidation landed since `generation` was
// read. A build spends up to a store lookup budget per store away from redis;
// a cancel or resume that commits in that window bumps the counter, and the
// stale result must not overwrite it (it would show "renews" for a whole ttl
// after the customer cancelled). The compare and the write are one script,
// so there is no gap for a bump to slip into.
func setSubscriptionDetailsCachedIfCurrent(ctx context.Context, networkId server.Id, generation string, result *SubscriptionDetailsResult) {
	value, err := json.Marshal(result)
	if err != nil {
		return
	}
	script := `local g = redis.call('GET', KEYS[2]) if not g then g = '0' end if g == ARGV[2] then redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[3]) return 1 else return 0 end`
	server.Redis(ctx, func(r server.RedisClient) {
		r.Eval(
			ctx,
			script,
			[]string{subscriptionDetailsCacheKey(networkId), subscriptionDetailsGenerationKey(networkId)},
			value,
			generation,
			int64(subscriptionDetailsCacheTtl/time.Second),
		)
	})
}

// Drops the cached details and bumps the invalidation counter, so a build
// that read the stores before this point cannot write its result afterwards.
func clearSubscriptionDetailsCached(ctx context.Context, networkId server.Id) {
	server.Redis(ctx, func(r server.RedisClient) {
		r.Incr(ctx, subscriptionDetailsGenerationKey(networkId))
		r.Expire(ctx, subscriptionDetailsGenerationKey(networkId), subscriptionDetailsGenerationTtl)
		r.Del(ctx, subscriptionDetailsCacheKey(networkId))
	})
}

// SubscriptionDetails answers GET /subscription/details for the caller's network.
func SubscriptionDetails(clientSession *session.ClientSession) (*SubscriptionDetailsResult, error) {
	networkId := clientSession.ByJwt.NetworkId
	if cached := getSubscriptionDetailsCached(clientSession.Ctx, networkId); cached != nil {
		cached.Pro = model.IsProNetwork(clientSession.Ctx, networkId)
		return cached, nil
	}
	// read before the store lookups: a cancel that lands during them bumps it
	generation := getSubscriptionDetailsGeneration(clientSession.Ctx, networkId)

	stripeCustomerId := ""
	if customerId, err := model.GetStripeCustomer(clientSession); err == nil && customerId != nil {
		stripeCustomerId = *customerId
	}
	renewals := model.GetActiveSubscriptionRenewals(
		clientSession.Ctx,
		networkId,
		model.SubscriptionTypeSupporter,
	)
	lastStripeRenewal := model.GetLastSubscriptionRenewal(
		clientSession.Ctx,
		networkId,
		model.SubscriptionTypeSupporter,
		model.SubscriptionMarketStripe,
	)
	result := buildSubscriptionDetails(clientSession.Ctx, renewals, lastStripeRenewal, stripeCustomerId, &subscriptionStoreLookups)
	result.Pro = model.IsProNetwork(clientSession.Ctx, networkId)
	applySubscriptionPlanLabel(result, model.IsNetworkFounder(clientSession.Ctx, networkId, result.Pro))
	settings := stripeDunningSettingsFunc()
	now := stripeDunningNow()
	applyStripePaymentFailure(
		result,
		model.GetOpenStripeInvoicePaymentFailure(clientSession.Ctx, networkId, now.Add(-settings.PastDueNoticeMaxAge)),
	)
	if !result.HasStripeCustomer {
		result.HasStripeCustomer = stripeNetworkHasCustomer(clientSession.Ctx, networkId, now, settings)
	}
	setSubscriptionDetailsCachedIfCurrent(clientSession.Ctx, networkId, generation, result)
	return result, nil
}

// Names the plan of every entry: each is a Pro subscription, "Pro (Founder)"
// while the network holds it (model.IsNetworkFounder).
func applySubscriptionPlanLabel(result *SubscriptionDetailsResult, founder bool) {
	for _, detail := range result.Subscriptions {
		detail.PlanLabel = model.PlanLabel(true, founder)
		detail.Founder = founder
	}
}

// Folds the network's open failed Stripe renewal (nil when none) into the
// Stripe entry: it is past due, with the invoice's payment page. The store
// lookup marks it past due as well, from Stripe's status; the ledger also covers
// a lookup that failed, and is the only record of the payment page.
func applyStripePaymentFailure(result *SubscriptionDetailsResult, failure *model.StripeInvoicePaymentFailure) {
	if failure == nil {
		return
	}
	result.HasStripeCustomer = result.HasStripeCustomer || failure.CustomerId != ""
	for _, detail := range result.Subscriptions {
		if detail.Store == model.SubscriptionMarketStripe {
			detail.PastDue = true
			detail.PaymentUrl = failure.HostedInvoiceUrl
		}
	}
}

// buildSubscriptionDetails collapses the active renewal rows to one entry per
// store (the window that ends LAST is the one the customer is paid through)
// and asks each store about it. Pure apart from the lookups, so it is what
// the hermetic tests exercise.
//
// Stripe can keep charging after its last window ends: a renewal whose payment
// fails is retried (past_due) for days or weeks, while no row covers now. So
// with no active Stripe row, lastStripeRenewal (the network's last Stripe
// window, nil if it never had one) is the handle to ask Stripe with, and the
// subscription is listed, with its cancel, only when Stripe says it still
// bills it. A failed lookup lists nothing: an ended subscription is the
// common case behind an old window, and unknown is not billing. A card plan
// that waits for the end of an active one is asked about the same way, and is
// listed for it: the one before it was turned off (crypto_other_plan.go).
func buildSubscriptionDetails(
	ctx context.Context,
	renewals []*model.ActiveSubscriptionRenewal,
	lastStripeRenewal *model.ActiveSubscriptionRenewal,
	stripeCustomerId string,
	lookups *subscriptionStoreLookupSet,
) *SubscriptionDetailsResult {
	byStore := map[string]*model.ActiveSubscriptionRenewal{}
	for _, renewal := range renewals {
		market := strings.ToLower(strings.TrimSpace(renewal.Market))
		if current, ok := byStore[market]; !ok || current.EndTime.Before(renewal.EndTime) {
			byStore[market] = renewal
		}
	}
	// the store answers already in hand, by store
	storeStates := map[string]*subscriptionStoreState{}
	if active, ok := byStore[model.SubscriptionMarketStripe]; lastStripeRenewal != nil && (!ok || active.EndTime.Before(lastStripeRenewal.EndTime)) {
		state, err := lookupSubscriptionStoreState(ctx, model.SubscriptionMarketStripe, lastStripeRenewal, stripeCustomerId, lookups)
		if err != nil {
			glog.Infof("[sub]details: stripe lookup for window %s failed: %v\n", lastStripeRenewal.TransactionId, err)
		} else if state != nil && state.Active {
			byStore[model.SubscriptionMarketStripe] = lastStripeRenewal
			storeStates[model.SubscriptionMarketStripe] = state
		}
	}
	stores := make([]string, 0, len(byStore))
	for store := range byStore {
		stores = append(stores, store)
	}
	sort.Strings(stores)

	details := []*SubscriptionDetail{}
	for _, store := range stores {
		renewal := byStore[store]
		detail := &SubscriptionDetail{
			Store:     store,
			Plan:      model.SubscriptionTypeSupporter,
			StartTime: renewal.StartTime,
			EndTime:   renewal.EndTime,
		}
		switch store {
		case model.SubscriptionMarketStripe:
			detail.CanCancel = true
			detail.TransactionId = renewal.TransactionId
		case model.SubscriptionMarketApple:
			detail.ManageUrl = appleManageSubscriptionsUrl
			detail.TransactionId = renewal.TransactionId
		case model.SubscriptionMarketAppleFamily:
			// a family member's Pro from the organizer's App Store
			// subscription: the member is billed nothing (its lookup answers
			// no renewal), and sees the shared subscription in the App Store
			detail.ManageUrl = appleManageSubscriptionsUrl
			detail.TransactionId = renewal.TransactionId
		case model.SubscriptionMarketGoogle:
			detail.ManageUrl = googleManageSubscriptionsUrl
			detail.TransactionId = renewal.PurchaseToken
		case model.SubscriptionMarketSolana, model.SubscriptionMarketMonero, model.SubscriptionMarketZcash,
			model.SubscriptionMarketBittensor, model.SubscriptionMarketBitcoin, model.SubscriptionMarketEthereum:
			detail.TransactionId = renewal.TransactionId
			detail.CryptoAsset = model.CryptoRenewalAsset(ctx, store, renewal.TransactionId)
		case model.SubscriptionMarketGamma:
			// renewal is switched with POST /pay/gamma/settings
			detail.ManageUrl = gammaManageUrl
			detail.TransactionId = renewal.TransactionId
		}

		state, ok := storeStates[store]
		if !ok {
			var err error
			state, err = lookupSubscriptionStoreState(ctx, store, renewal, stripeCustomerId, lookups)
			if err != nil {
				glog.Infof("[sub]details: %s lookup for %s failed: %v\n", store, renewal.TransactionId, err)
			}
		}
		applySubscriptionStoreState(detail, state)
		details = append(details, detail)
	}

	return &SubscriptionDetailsResult{
		Subscriptions:     details,
		HasStripeCustomer: stripeCustomerId != "",
		UpdateTime:        server.NowUtc(),
	}
}

// lookupSubscriptionStoreState asks the store, within the lookup budget. A
// store we cannot ask (manual grants, x402, unknown) renews nothing: that is a
// known false, not an unknown.
func lookupSubscriptionStoreState(
	ctx context.Context,
	store string,
	renewal *model.ActiveSubscriptionRenewal,
	stripeCustomerId string,
	lookups *subscriptionStoreLookupSet,
) (*subscriptionStoreState, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
	defer cancel()

	switch store {
	case model.SubscriptionMarketStripe:
		if lookups.stripe == nil {
			return nil, errors.New("no stripe lookup")
		}
		return lookups.stripe(lookupCtx, stripeCustomerId, renewal.TransactionId)
	case model.SubscriptionMarketApple:
		if lookups.apple == nil || renewal.TransactionId == "" {
			return nil, errors.New("no apple transaction to look up")
		}
		return lookups.apple(lookupCtx, renewal.TransactionId)
	case model.SubscriptionMarketGoogle:
		if lookups.google == nil || renewal.PurchaseToken == "" {
			return nil, errors.New("no play purchase token to look up")
		}
		return lookups.google(lookupCtx, renewal.PurchaseToken)
	case model.SubscriptionMarketSolana:
		if lookups.solana == nil {
			return &subscriptionStoreState{AutoRenew: boolPtr(false)}, nil
		}
		state, err := lookups.solana(lookupCtx, renewal.TransactionId)
		if err != nil || state == nil {
			// a one-time payment never renews, whatever the intent table says
			return &subscriptionStoreState{AutoRenew: boolPtr(false)}, err
		}
		state.AutoRenew = boolPtr(false)
		return state, nil
	case model.SubscriptionMarketGamma:
		// renews from the deposit unless the account turned it off
		if lookups.gamma == nil {
			return nil, errors.New("no gamma lookup")
		}
		return lookups.gamma(lookupCtx, renewal.TransactionId)
	default:
		return &subscriptionStoreState{AutoRenew: boolPtr(false)}, nil
	}
}

// applySubscriptionStoreState folds the store's answer into the entry. A nil
// state (lookup failed) leaves auto_renew unknown and the row's own window.
func applySubscriptionStoreState(detail *SubscriptionDetail, state *subscriptionStoreState) {
	if state != nil {
		detail.AutoRenew = state.AutoRenew
		detail.CancelAtPeriodEnd = state.CancelAtPeriodEnd
		detail.PastDue = state.PastDue
		detail.Trial = state.Trial
		detail.PaidAhead = state.PaidAhead
		if state.EndTime != nil && !state.EndTime.IsZero() {
			detail.EndTime = *state.EndTime
		}
		detail.Cadence = state.Cadence
		if state.ManageUrl != "" {
			detail.ManageUrl = state.ManageUrl
		}
	}
	if detail.Cadence == "" {
		detail.Cadence = subscriptionCadenceFromWindow(detail.StartTime, detail.EndTime)
	}
}

// subscriptionCadenceFromWindow infers yearly/monthly from the window length
// when the store did not say. Stripe adds a grace period to its windows and a
// trial can stretch the first one, so the bands are wide; a window that fits
// neither stays "".
func subscriptionCadenceFromWindow(startTime time.Time, endTime time.Time) string {
	days := endTime.Sub(startTime).Hours() / 24
	switch {
	case 180 <= days:
		return SubscriptionCadenceYearly
	case 0 < days && days <= 62:
		return SubscriptionCadenceMonthly
	}
	return ""
}

// subscriptionCadenceFromProductId reads the cadence off a store product or
// price id ("supporter_monthly_26", "pro_yearly"), or "" when it is not named.
func subscriptionCadenceFromProductId(productId string) string {
	id := strings.ToLower(productId)
	switch {
	case strings.Contains(id, "year") || strings.Contains(id, "annual"):
		return SubscriptionCadenceYearly
	case strings.Contains(id, "month"):
		return SubscriptionCadenceMonthly
	}
	return ""
}

func boolPtr(b bool) *bool {
	return &b
}

// ----- stripe -----

// Carries the raw fields used by billing views and deletion discovery.
type stripeCustomerSubscription struct {
	Id                string `json:"id"`
	Status            string `json:"status"`
	CancelAtPeriodEnd bool   `json:"cancel_at_period_end"`
	// when it is canceled for a date, unix seconds; 0 for none
	CancelAt int64             `json:"cancel_at"`
	Metadata map[string]string `json:"metadata"`
	// the customer Stripe bills it to: an id, or the object when expanded
	Customer json.RawMessage `json:"customer,omitempty"`
	// the card it charges: an id, or the object when expanded; null for none
	DefaultPaymentMethod json.RawMessage `json:"default_payment_method,omitempty"`
	// why it was canceled: cancellation_requested, payment_failed or payment_disputed (downgrade_grace_kind.go)
	CancellationDetails struct {
		Reason string `json:"reason"`
	} `json:"cancellation_details"`
	// on the subscription before API version 2025-03-31, on the items since
	CurrentPeriodEnd int64 `json:"current_period_end"`
	Created          int64 `json:"created"`
	// when the free trial ends, unix seconds; 0 for none
	TrialEnd int64 `json:"trial_end"`
	Items    struct {
		Data []stripeCustomerSubscriptionItem `json:"data"`
	} `json:"items"`
}

// An item of a subscription: its price, and its period on newer API versions.
type stripeCustomerSubscriptionItem struct {
	Id               string `json:"id"`
	CurrentPeriodEnd int64  `json:"current_period_end"`
	Price            struct {
		Id string `json:"id"`
		// an id, or the object when expanded
		Product   json.RawMessage `json:"product,omitempty"`
		Recurring *struct {
			Interval string `json:"interval"`
		} `json:"recurring"`
		// in the currency's smallest unit
		UnitAmount int64  `json:"unit_amount"`
		Currency   string `json:"currency"`
	} `json:"price"`
}

type stripeCustomerSubscriptionList struct {
	Data     []*stripeCustomerSubscription `json:"data"`
	HasMore  bool                          `json:"has_more"`
	NextPage string                        `json:"next_page"`
}

type stripeInvoiceWithSubscription struct {
	// the customer the invoice billed: an id, or the object when expanded
	Customer     json.RawMessage             `json:"customer"`
	Subscription *stripeCustomerSubscription `json:"subscription"`
}

func (self *stripeCustomerSubscription) periodEnd() *time.Time {
	end := self.CurrentPeriodEnd
	for _, item := range self.Items.Data {
		if end < item.CurrentPeriodEnd {
			end = item.CurrentPeriodEnd
		}
	}
	if end <= 0 {
		return nil
	}
	t := time.Unix(end, 0).UTC()
	return &t
}

func (self *stripeCustomerSubscription) cadence() string {
	for _, item := range self.Items.Data {
		if item.Price.Recurring != nil {
			switch item.Price.Recurring.Interval {
			case "year":
				return SubscriptionCadenceYearly
			case "month":
				return SubscriptionCadenceMonthly
			}
		}
		if cadence := subscriptionCadenceFromProductId(item.Price.Id); cadence != "" {
			return cadence
		}
	}
	return ""
}

// Stripe's status for a subscription whose renewal failed and is being retried.
const stripeSubscriptionStatusPastDue = "past_due"

// Stripe's status for a subscription that is over.
const stripeSubscriptionStatusCanceled = "canceled"

// stripeSubscriptionBilling reports whether Stripe still bills this
// subscription: the statuses with a live period. past_due is still a
// subscription being collected (the reconciler's cancelled ≠ expired rule).
func stripeSubscriptionBilling(status string) bool {
	switch status {
	case "active", "trialing", "past_due":
		return true
	}
	return false
}

// stripeSubscriptionState maps a raw subscription to the store state.
func stripeSubscriptionState(sub *stripeCustomerSubscription) *subscriptionStoreState {
	active := stripeSubscriptionBilling(sub.Status)
	autoRenew := active && !sub.CancelAtPeriodEnd
	return &subscriptionStoreState{
		AutoRenew:           &autoRenew,
		CancelAtPeriodEnd:   active && sub.CancelAtPeriodEnd,
		EndTime:             sub.periodEnd(),
		Cadence:             sub.cadence(),
		StoreSubscriptionId: sub.Id,
		Active:              active,
		PastDue:             stripeSubscriptionRetrying(sub.Status),
		EndReason:           stripeMarketEndReason(sub.CancelAtPeriodEnd, sub.CancellationDetails.Reason),
		Trial:               stripeSubscriptionTrial(sub, server.NowUtc()),
		PaidAhead:           sub.Status == "trialing" && stripePaidAheadInvoice(sub.Metadata, sub.TrialEnd) != "",
	}
}

func stripeAuthHeader(header http.Header) {
	header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
}

// stripeSubscriptionRank orders the card plans of a network by which one goes on: one
// that renews, then one that ends with its period or whose payment fails, which gives
// way to a plan bought since (stripeNewSubscriptionRefusal), then one that Stripe no
// longer bills.
func stripeSubscriptionRank(sub *stripeCustomerSubscription) int {
	switch {
	case !stripeSubscriptionBilling(sub.Status):
		return 2
	case sub.Status == stripeSubscriptionStatusPastDue, !stripeSubscriptionRenews(sub):
		return 1
	}
	return 0
}

// Returns every customer subscription across validated Stripe list pages, by
// stripeSubscriptionRank, those of one rank by the latest period end, then
// newest first.
func stripeListCustomerSubscriptions(ctx context.Context, customerId string) ([]*stripeCustomerSubscription, error) {
	const maxPages = 1000
	subs := []*stripeCustomerSubscription{}
	seenSubscriptionIds := map[string]bool{}
	seenStartingAfter := map[string]bool{}
	startingAfter := ""
	for pageIndex := 0; ; pageIndex += 1 {
		if maxPages <= pageIndex {
			return nil, errors.New("list subscriptions exceeded the page limit")
		}
		query := url.Values{
			"customer": []string{customerId},
			"status":   []string{"all"},
			"limit":    []string{"100"},
		}
		if startingAfter != "" {
			query.Set("starting_after", startingAfter)
		}
		list, err := server.HttpGetRequireStatusOk[*stripeCustomerSubscriptionList](
			ctx,
			fmt.Sprintf("%s/v1/subscriptions?%s", stripeApiBaseUrl, query.Encode()),
			stripeAuthHeader,
			server.ResponseJsonObject[*stripeCustomerSubscriptionList],
		)
		if err != nil {
			return nil, fmt.Errorf("list subscriptions: %w", err)
		}
		if list == nil {
			return nil, errors.New("list subscriptions returned no list")
		}
		for _, sub := range list.Data {
			if sub == nil || sub.Id == "" || sub.Status == "" {
				return nil, errors.New("list subscriptions returned a malformed subscription")
			}
			if !seenSubscriptionIds[sub.Id] {
				seenSubscriptionIds[sub.Id] = true
				subs = append(subs, sub)
			}
		}
		if !list.HasMore {
			break
		}
		if len(list.Data) == 0 {
			return nil, errors.New("list subscriptions returned an empty continuing page")
		}
		startingAfter = list.Data[len(list.Data)-1].Id
		if seenStartingAfter[startingAfter] {
			return nil, errors.New("list subscriptions returned a pagination cycle")
		}
		seenStartingAfter[startingAfter] = true
	}
	sort.SliceStable(subs, func(i int, j int) bool {
		a, b := subs[i], subs[j]
		if aRank, bRank := stripeSubscriptionRank(a), stripeSubscriptionRank(b); aRank != bRank {
			return aRank < bRank
		}
		aEnd, bEnd := a.CurrentPeriodEnd, b.CurrentPeriodEnd
		if end := a.periodEnd(); end != nil {
			aEnd = end.Unix()
		}
		if end := b.periodEnd(); end != nil {
			bEnd = end.Unix()
		}
		if aEnd != bEnd {
			return bEnd < aEnd
		}
		return b.Created < a.Created
	})
	return subs, nil
}

// stripeSubscriptionFromInvoice's error for an invoice Stripe has that billed
// no subscription.
var errStripeInvoiceNoSubscription = errors.New("the invoice has no subscription")

// stripeSubscriptionFromInvoice resolves the subscription an invoice billed
// (the renewal's transaction id is the invoice id). Its customer is the
// invoice's: an invoice whose subscription names another customer is an
// error, never a customer to act for.
func stripeSubscriptionFromInvoice(ctx context.Context, invoiceId string) (*stripeCustomerSubscription, error) {
	invoiceUrl := fmt.Sprintf(
		"%s/v1/invoices/%s?expand[]=subscription",
		stripeApiBaseUrl,
		url.PathEscape(invoiceId),
	)
	invoice, err := server.HttpGetRequireStatusOk[*stripeInvoiceWithSubscription](
		ctx,
		invoiceUrl,
		stripeAuthHeader,
		server.ResponseJsonObject[*stripeInvoiceWithSubscription],
	)
	if err != nil {
		return nil, fmt.Errorf("invoice %s: %w", invoiceId, err)
	}
	if invoice.Subscription == nil || invoice.Subscription.Id == "" {
		return nil, fmt.Errorf("invoice %s: %w", invoiceId, errStripeInvoiceNoSubscription)
	}
	invoiceCustomerId := stripeIdFromRaw(invoice.Customer)
	switch subCustomerId := stripeIdFromRaw(invoice.Subscription.Customer); {
	case subCustomerId == "":
		invoice.Subscription.Customer = invoice.Customer
	case invoiceCustomerId != "" && invoiceCustomerId != subCustomerId:
		return nil, fmt.Errorf("invoice %s and its subscription %s name different customers", invoiceId, invoice.Subscription.Id)
	}
	return invoice.Subscription, nil
}

// stripeFindSubscription's error when nothing leads to a subscription.
var errStripeNoSubscription = errors.New("no stripe subscription to look up")

// stripeFindSubscription finds the subscription that bills the network, from
// the two handles the server recorded for it: customerId, the customer it made
// for the network (stripe_customer, "" for none), and invoiceId, the invoice
// of the network's Stripe renewal ("" for none). The customer's billing
// subscription comes first; then the subscription behind the renewal's
// invoice, billing or not, since that is the one the network was credited
// for; then the customer's newest ended one.
//
// The two can name different customers. A Stripe Checkout makes a customer of
// its own, so a network whose payment sheet was abandoned before it checked
// out has a stripe_customer holding only the abandoned, canceled subscription,
// and its trial bills another customer. Taking the recorded customer's first
// subscription whatever its status showed that network "Auto-renew off" and
// refused its cancel, though its trial renewed. For the same reason a billing one
// of the recorded customer that ends with its period, or whose payment fails, gives
// way to the renewal's: a card plan bought since. Until the charge of that one has
// moved behind the days already paid for, the old one can end later at Stripe.
func stripeFindSubscription(ctx context.Context, customerId string, invoiceId string) (*stripeCustomerSubscription, error) {
	var customerSubs []*stripeCustomerSubscription
	if customerId != "" {
		subs, err := stripeListCustomerSubscriptions(ctx, customerId)
		if err != nil {
			return nil, err
		}
		// the billing ones are listed first
		if 0 < len(subs) && stripeSubscriptionBilling(subs[0].Status) {
			if rank := stripeSubscriptionRank(subs[0]); 0 < rank && invoiceId != "" {
				sub, err := stripeSubscriptionFromInvoice(ctx, invoiceId)
				if err == nil && stripeSubscriptionRank(sub) <= rank {
					return sub, nil
				}
			}
			return subs[0], nil
		}
		customerSubs = subs
	}
	if invoiceId != "" {
		return stripeSubscriptionFromInvoice(ctx, invoiceId)
	}
	if 0 < len(customerSubs) {
		return customerSubs[0], nil
	}
	return nil, errStripeNoSubscription
}

func stripeLookupSubscriptionState(ctx context.Context, customerId string, invoiceId string) (*subscriptionStoreState, error) {
	sub, err := stripeFindSubscription(ctx, customerId, invoiceId)
	if err != nil {
		return nil, err
	}
	return stripeSubscriptionState(sub), nil
}

// stripeSetCancelAtPeriodEnd flips cancel_at_period_end on the subscription
// and returns Stripe's view of it afterwards.
func stripeSetCancelAtPeriodEnd(ctx context.Context, subscriptionId string, cancelAtPeriodEnd bool) (*stripeCustomerSubscription, error) {
	updateUrl := fmt.Sprintf("%s/v1/subscriptions/%s", stripeApiBaseUrl, url.PathEscape(subscriptionId))
	value := "false"
	if cancelAtPeriodEnd {
		value = "true"
	}
	sub, err := server.HttpPostForm[*stripeCustomerSubscription](
		ctx,
		updateUrl,
		url.Values{"cancel_at_period_end": []string{value}},
		stripeAuthHeader,
		server.HttpResponseRequireStatusOk[*stripeCustomerSubscription](
			server.ResponseJsonObject[*stripeCustomerSubscription],
		),
	)
	if err != nil {
		return nil, fmt.Errorf("update subscription %s: %w", subscriptionId, err)
	}
	return sub, nil
}

// Ends the subscription at once and returns Stripe's view of it afterwards. Stripe stops collecting its open invoices.
func stripeCancelSubscriptionNow(ctx context.Context, subscriptionId string) (*stripeCustomerSubscription, error) {
	sub, err := server.HttpDelete[*stripeCustomerSubscription](
		ctx,
		fmt.Sprintf("%s/v1/subscriptions/%s", stripeApiBaseUrl, url.PathEscape(subscriptionId)),
		stripeAuthHeader,
		server.HttpResponseRequireStatusOk[*stripeCustomerSubscription](
			server.ResponseJsonObject[*stripeCustomerSubscription],
		),
	)
	if err != nil {
		return nil, fmt.Errorf("cancel subscription %s: %w", subscriptionId, err)
	}
	if sub == nil || sub.Id != subscriptionId || sub.Status != "canceled" {
		return nil, fmt.Errorf("cancel subscription %s: Stripe did not confirm it", subscriptionId)
	}
	return sub, nil
}

// ----- apple -----

// appleLookupSubscriptionState asks production first. Where apple.yml accepts
// Sandbox notifications, a TestFlight or App Review subscription is credited
// like any other, and production answers 4040010 for it; the sandbox then
// answers for its state, the way reconcileApple establishes the environment.
func appleLookupSubscriptionState(ctx context.Context, originalTransactionId string) (*subscriptionStoreState, error) {
	creds := appleReconcileCredentialsFunc()
	if creds == nil {
		return nil, errors.New("no App Store Server API credentials")
	}
	statuses, err := appleGetSubscriptionStatuses(ctx, appleAppStoreServerApiBaseUrl, originalTransactionId)
	if appleTransactionIdNotFound(err) && creds.allowsEnvironment(appleEnvironmentSandbox) {
		statuses, err = appleGetSubscriptionStatuses(ctx, appleAppStoreServerApiSandboxBaseUrl, originalTransactionId)
		if err != nil {
			err = fmt.Errorf("App Store sandbox: %w", err)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("subscription statuses: %w", err)
	}
	state := appleSubscriptionState(statuses)
	if state == nil {
		return nil, errors.New("no transactions in the subscription statuses")
	}
	return state, nil
}

// appleSubscriptionState reads the store's latest transaction: an entitled
// one (active / in grace) if any, else the last one reported. The renewal
// info's autoRenewStatus is the customer's auto-renew switch; a status of 1
// with the switch off is "cancel at period end".
func appleSubscriptionState(statuses *appleSubscriptionStatusesResponse) *subscriptionStoreState {
	if validateAppleSubscriptionStatuses(statuses) != nil {
		return nil
	}
	var transaction *appleLastTransaction
	for _, group := range statuses.Data {
		for _, lastTransaction := range group.LastTransactions {
			if transaction == nil || lastTransaction.entitled() {
				transaction = lastTransaction
			}
			if lastTransaction.entitled() {
				break
			}
		}
		if transaction != nil && transaction.entitled() {
			break
		}
	}
	if transaction == nil {
		return nil
	}

	state := &subscriptionStoreState{
		Active: transaction.entitled(),
	}
	autoRenewSwitch := -1
	// in billing grace the customer is entitled to the grace period's end, past
	// the lapsed expiry
	var graceExpires *time.Time
	// the decoded payloads, for the free trial (appleSubscriptionTrial)
	var renewalClaims, transactionClaims map[string]any
	if transaction.SignedRenewalInfo != "" {
		if claims, err := appleDecodeJwsPayload(transaction.SignedRenewalInfo); err == nil {
			renewalClaims = claims
			if transaction.Status == appleStatusBillingGrace {
				if t, ok := appleGracePeriodExpires(claims); ok {
					graceExpires = &t
				}
			}
			if v, ok := claims["autoRenewStatus"].(float64); ok {
				autoRenewSwitch = int(v)
			}
			if v, ok := claims["expirationIntent"].(float64); ok {
				state.EndReason = appleMarketEndReason(int(v))
			}
			if productId, _ := appleControllerStringClaim(claims, "autoRenewProductId"); productId != "" {
				state.Cadence = subscriptionCadenceFromProductId(productId)
			}
		}
	}
	if transaction.SignedTransactionInfo != "" {
		if claims, err := appleDecodeJwsPayload(transaction.SignedTransactionInfo); err == nil {
			transactionClaims = claims
			if v, ok := claims["expiresDate"].(float64); ok && 0 < v {
				t := time.UnixMilli(int64(v)).UTC()
				state.EndTime = &t
			}
			if state.Cadence == "" {
				if productId, _ := appleControllerStringClaim(claims, "productId"); productId != "" {
					state.Cadence = subscriptionCadenceFromProductId(productId)
				}
			}
		}
	}
	if graceExpires != nil && (state.EndTime == nil || state.EndTime.Before(*graceExpires)) {
		state.EndTime = graceExpires
	}
	state.BillingRetry = transaction.Status == appleStatusBillingRetry && autoRenewSwitch == 1
	switch {
	case !transaction.entitled():
		state.AutoRenew = boolPtr(false)
	case autoRenewSwitch == 1:
		state.AutoRenew = boolPtr(true)
	case autoRenewSwitch == 0:
		state.AutoRenew = boolPtr(false)
		state.CancelAtPeriodEnd = true
	default:
		// entitled, renewal info missing: unknown
		state.AutoRenew = nil
	}
	if transaction.entitled() {
		state.Trial = appleSubscriptionTrial(transactionClaims, renewalClaims, server.NowUtc())
	}
	return state
}

// ----- google -----

func playLookupSubscriptionState(ctx context.Context, purchaseToken string) (*subscriptionStoreState, error) {
	if !playReconcileHasCredentials() {
		return nil, errors.New("no Play credentials")
	}
	sub, err := playGetSubscription(ctx, playPackageNameFunc(), purchaseToken)
	if err != nil {
		return nil, fmt.Errorf("subscriptionsv2: %w", err)
	}
	state := playSubscriptionState(sub)
	state.ManageUrl = playSubscriptionManageUrl(playPackageNameFunc(), state.ProductId)
	return state, nil
}

// Google Play's management page for exactly one subscription, where the
// customer cancels it: Play's deep link that names the purchase's product and
// the app's package
// (https://developer.android.com/google/play/billing/subscriptions, "Link to
// a specific subscription management page"). "" without both, which keeps
// Play's subscriptions center (googleManageSubscriptionsUrl).
func playSubscriptionManageUrl(packageName string, productId string) string {
	if packageName == "" || productId == "" {
		return ""
	}
	return fmt.Sprintf(
		"%s?sku=%s&package=%s",
		googleManageSubscriptionsUrl,
		url.QueryEscape(productId),
		url.QueryEscape(packageName),
	)
}

// playSubscriptionState maps a subscriptionsv2 purchase to the store state.
// The line items' autoRenewingPlan.autoRenewEnabled is the customer's switch;
// SUBSCRIPTION_STATE_CANCELED with time remaining is "cancel at period end".
// The product is named while the subscription has not expired, the only time
// Play's page for it applies: the renewing line item's, else the first line
// item's.
func playSubscriptionState(sub *PlaySubscription) *subscriptionStoreState {
	state := &subscriptionStoreState{}
	var expiry *time.Time
	autoRenewEnabled := false
	sawAutoRenewPlan := false
	productId := ""
	renewingProductId := ""
	for _, item := range sub.LineItems {
		if t, err := item.ParseExpiryTime(); err == nil {
			if expiry == nil || expiry.Before(t) {
				tt := t.UTC()
				expiry = &tt
			}
		}
		if item.AutoRenewingPlan != nil {
			sawAutoRenewPlan = true
			if item.AutoRenewingPlan.AutoRenewEnabled {
				autoRenewEnabled = true
				if renewingProductId == "" {
					renewingProductId = item.ProductId
				}
			}
		}
		if productId == "" {
			productId = item.ProductId
		}
		if state.Cadence == "" {
			state.Cadence = subscriptionCadenceFromProductId(item.ProductId)
		}
	}
	if renewingProductId != "" {
		productId = renewingProductId
	}
	state.EndTime = expiry
	now := server.NowUtc()
	switch sub.SubscriptionState {
	case "SUBSCRIPTION_STATE_ACTIVE", "SUBSCRIPTION_STATE_IN_GRACE_PERIOD":
		state.Active = true
		state.ProductId = productId
		if sawAutoRenewPlan {
			state.AutoRenew = boolPtr(autoRenewEnabled)
			state.CancelAtPeriodEnd = !autoRenewEnabled
		} else {
			// a prepaid plan, or a response with no plan block: the store did
			// not say
			state.AutoRenew = nil
		}
	case "SUBSCRIPTION_STATE_CANCELED":
		state.Active = expiry != nil && expiry.After(now)
		state.AutoRenew = boolPtr(false)
		state.CancelAtPeriodEnd = state.Active
		if state.Active {
			state.ProductId = productId
		}
	case "SUBSCRIPTION_STATE_ON_HOLD", "SUBSCRIPTION_STATE_PAUSED", "SUBSCRIPTION_STATE_PENDING":
		state.AutoRenew = boolPtr(autoRenewEnabled && sawAutoRenewPlan)
		state.ProductId = productId
	default:
		// expired, cancelled purchase, unspecified
		state.AutoRenew = boolPtr(false)
	}
	if state.Active {
		state.Trial = playSubscriptionTrial(sub, now)
	}
	state.EndReason = playMarketEndReason(sub.CanceledStateContext)
	return state
}

// ----- solana -----

// A USDC payment buys one window and never renews. The intent names the plan
// the customer paid for, which is the cadence.
func solanaLookupSubscriptionState(ctx context.Context, reference string) (*subscriptionStoreState, error) {
	state := &subscriptionStoreState{AutoRenew: boolPtr(false)}
	if reference == "" {
		return state, nil
	}
	intent := model.GetSolanaPaymentIntent(ctx, reference)
	if intent == nil {
		return state, nil
	}
	switch intent.SubscriptionPlan {
	case model.SolanaPlanYearly:
		state.Cadence = SubscriptionCadenceYearly
	case model.SolanaPlanMonthly:
		state.Cadence = SubscriptionCadenceMonthly
	}
	return state, nil
}

// ----- cancel / resume -----

type SubscriptionCancelArgs struct {
	// the store to cancel on: "stripe" (the only one the server can cancel)
	Store string `json:"store"`
}

// Stable machine codes for a refused subscription change (/subscription/cancel,
// /subscription/resume) or billing portal (/stripe/customer-portal). Clients
// pick a localized message from the code and fall back to `Message`, which
// every refusal still carries.
const (
	// the subscription is billed by the App Store: cancel it there (manage_url)
	SubscriptionErrorCodeManagedByAppStore = "managed_by_app_store"
	// the subscription is billed by Google Play: cancel it there (manage_url)
	SubscriptionErrorCodeManagedByGooglePlay = "managed_by_google_play"
	// a USDC payment covers one period and never renews: nothing to cancel
	SubscriptionErrorCodeDoesNotRenew = "does_not_renew"
	// a store the server cannot act on
	SubscriptionErrorCodeNotCancelable = "not_cancelable"
	// no Stripe subscription is billing this network
	SubscriptionErrorCodeNoSubscription = "no_subscription"
	// this network has no Stripe customer, so there is no billing portal
	SubscriptionErrorCodeNoCustomer = "no_customer"
	// Stripe did not answer or refused the change; a retry may work
	SubscriptionErrorCodeStoreUnavailable = "store_unavailable"
)

type SubscriptionCancelError struct {
	// one of the `SubscriptionErrorCode*` values. Added after `Message`; older
	// clients ignore it.
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

type SubscriptionCancelResult struct {
	Store string `json:"store,omitempty"`
	// the date the current period ends: the customer keeps Pro until then
	EndTime   *time.Time `json:"end_time,omitempty"`
	AutoRenew *bool      `json:"auto_renew,omitempty"`
	// for a store the server cannot act on: where the customer does it
	ManageUrl string                   `json:"manage_url,omitempty"`
	Error     *SubscriptionCancelError `json:"error,omitempty"`
}

// subscriptionCancelError is a refused change: a `SubscriptionErrorCode*`, its
// message, and where the customer acts instead, if anywhere.
func subscriptionCancelError(code string, message string, manageUrl string) *SubscriptionCancelResult {
	return &SubscriptionCancelResult{
		ManageUrl: manageUrl,
		Error:     &SubscriptionCancelError{Code: code, Message: message},
	}
}

// SubscriptionCancel answers POST /subscription/cancel: the Stripe
// subscription runs out at the end of the paid period and is not billed again.
// One whose renewal is failing has no paid period left, and ends now, so its
// retries stop.
func SubscriptionCancel(args *SubscriptionCancelArgs, clientSession *session.ClientSession) (*SubscriptionCancelResult, error) {
	return stripeSetSubscriptionCancelAtPeriodEnd(args, clientSession, true)
}

// SubscriptionResume answers POST /subscription/resume: undoes a cancel while
// the paid period is still running.
func SubscriptionResume(args *SubscriptionCancelArgs, clientSession *session.ClientSession) (*SubscriptionCancelResult, error) {
	return stripeSetSubscriptionCancelAtPeriodEnd(args, clientSession, false)
}

// subscriptionCancelRefusal is the answer for a store the server cannot act
// on, or nil when the store is one it can.
func subscriptionCancelRefusal(store string) *SubscriptionCancelResult {
	switch store {
	case model.SubscriptionMarketStripe:
		return nil
	case model.SubscriptionMarketApple:
		return subscriptionCancelError(
			SubscriptionErrorCodeManagedByAppStore,
			"Cancel this subscription in the App Store.",
			appleManageSubscriptionsUrl,
		)
	case model.SubscriptionMarketGoogle:
		return subscriptionCancelError(
			SubscriptionErrorCodeManagedByGooglePlay,
			"Cancel this subscription in Google Play.",
			googleManageSubscriptionsUrl,
		)
	case model.SubscriptionMarketSolana:
		return subscriptionCancelError(
			SubscriptionErrorCodeDoesNotRenew,
			"A USDC or SOL payment covers one period and does not renew. There is nothing to cancel.",
			"",
		)
	case model.SubscriptionMarketMonero, model.SubscriptionMarketZcash,
		model.SubscriptionMarketBittensor, model.SubscriptionMarketBitcoin, model.SubscriptionMarketEthereum:
		return subscriptionCancelError(
			SubscriptionErrorCodeDoesNotRenew,
			"A crypto payment covers one period and does not renew. There is nothing to cancel.",
			"",
		)
	case model.SubscriptionMarketGamma:
		return subscriptionCancelError(
			SubscriptionErrorCodeNotCancelable,
			"A plan paid with Gamma renews from your deposit. Turn renewal off with POST /pay/gamma/settings and auto_renew false.",
			gammaManageUrl,
		)
	default:
		return subscriptionCancelError(SubscriptionErrorCodeNotCancelable, "This subscription cannot be cancelled here.", "")
	}
}

// stripeSubscriptionHandles is what leads to the network's card plan at Stripe,
// for stripeFindSubscription: the customer the server made for it and the invoice
// of its Stripe window, "" each for none.
func stripeSubscriptionHandles(clientSession *session.ClientSession) (customerId string, invoiceId string) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	if id, err := model.GetStripeCustomer(clientSession); err == nil && id != nil {
		customerId = *id
	}
	// the window that ends last, whether it runs now, waits for its start (of two
	// card plans it is the one that goes on) or is over: a failing renewal is
	// retried after that (see buildSubscriptionDetails)
	if renewal := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketStripe); renewal != nil {
		invoiceId = renewal.TransactionId
	}
	return customerId, invoiceId
}

func stripeSetSubscriptionCancelAtPeriodEnd(
	args *SubscriptionCancelArgs,
	clientSession *session.ClientSession,
	cancelAtPeriodEnd bool,
) (*SubscriptionCancelResult, error) {
	store := strings.ToLower(strings.TrimSpace(args.Store))
	if store == "" {
		store = model.SubscriptionMarketStripe
	}
	if refusal := subscriptionCancelRefusal(store); refusal != nil {
		return refusal, nil
	}

	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId

	customerId, invoiceId := stripeSubscriptionHandles(clientSession)
	if customerId == "" && invoiceId == "" {
		return subscriptionCancelError(SubscriptionErrorCodeNoSubscription, "No Stripe subscription is billing this network.", ""), nil
	}

	lookupCtx, cancel := context.WithTimeout(ctx, subscriptionStoreLookupTimeout)
	defer cancel()
	sub, err := stripeFindSubscription(lookupCtx, customerId, invoiceId)
	if err != nil {
		glog.Infof("[sub]cancel: find stripe subscription for %s: %v\n", networkId, err)
		return subscriptionCancelError(SubscriptionErrorCodeStoreUnavailable, "Could not reach Stripe. Please try again.", ""), nil
	}
	if !stripeSubscriptionBilling(sub.Status) {
		return subscriptionCancelError(SubscriptionErrorCodeNoSubscription, "No Stripe subscription is billing this network.", ""), nil
	}
	if cancelAtPeriodEnd && sub.Status == stripeSubscriptionStatusPastDue {
		// Cancelling at the period's end leaves the open renewal invoice on Stripe's
		// retry schedule, so a card could be charged after the customer cancelled.
		// The period being billed was never paid, so cancelling now loses nothing,
		// and it stops collection of the subscription's open invoices. Pro from the
		// last window's grace ends at the next hourly reconcile.
		canceled, err := stripeCancelSubscriptionNow(lookupCtx, sub.Id)
		if err != nil {
			glog.Infof("[sub]cancel: cancel past due stripe subscription %s: %v\n", sub.Id, err)
			return subscriptionCancelError(
				SubscriptionErrorCodeStoreUnavailable,
				"Could not update the subscription with Stripe. Please try again.",
				"",
			), nil
		}
		model.RecordAccountChange(ctx, networkId, model.AccountChangeTrail{
			Change:    model.AccountChangeSubscriptionCanceled,
			SubjectId: canceled.Id,
		})
		clearSubscriptionDetailsCached(ctx, networkId)
		otherPlanRenewalChanged(ctx, networkId, model.SubscriptionMarketStripe, canceled.Id, false)
		now := server.NowUtc()
		glog.Infof("[sub]stripe subscription %s for %s: past due, cancelled now (%s)\n", canceled.Id, networkId, canceled.Status)
		return &SubscriptionCancelResult{
			Store:     model.SubscriptionMarketStripe,
			EndTime:   &now,
			AutoRenew: boolPtr(false),
		}, nil
	}
	if sub.CancelAtPeriodEnd != cancelAtPeriodEnd {
		updated, err := stripeSetCancelAtPeriodEnd(lookupCtx, sub.Id, cancelAtPeriodEnd)
		if err != nil {
			glog.Infof("[sub]cancel: update stripe subscription %s: %v\n", sub.Id, err)
			return subscriptionCancelError(
				SubscriptionErrorCodeStoreUnavailable,
				"Could not update the subscription with Stripe. Please try again.",
				"",
			), nil
		}
		sub = updated
		change := model.AccountChangeSubscriptionResumed
		if cancelAtPeriodEnd {
			change = model.AccountChangeSubscriptionCanceled
		}
		model.RecordAccountChange(ctx, networkId, model.AccountChangeTrail{
			Change:    change,
			SubjectId: sub.Id,
		})
	}
	clearSubscriptionDetailsCached(ctx, networkId)
	otherPlanRenewalChanged(ctx, networkId, model.SubscriptionMarketStripe, sub.Id, !sub.CancelAtPeriodEnd)

	state := stripeSubscriptionState(sub)
	glog.Infof("[sub]stripe subscription %s for %s: cancel_at_period_end=%t\n", sub.Id, networkId, sub.CancelAtPeriodEnd)
	return &SubscriptionCancelResult{
		Store:     model.SubscriptionMarketStripe,
		EndTime:   state.EndTime,
		AutoRenew: state.AutoRenew,
	}, nil
}
