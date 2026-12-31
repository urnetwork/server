package controller

// How often card purchases may start (owner, 2026-11-13 and 2026-11-28).
//
// Card testers run stolen cards through checkouts. In 2026-11 one account made
// two Checkout sessions 2.5 minutes after it was created and ran 20 cards
// through them in 92 seconds, and three sessions ran 6 cards over 22
// attempts. StripeCreateCheckoutSession had no limit at all, so an account
// could make sessions as fast as it liked, and the payment sheet had only its
// address's budget. From 2026-11-22 the failed card checks rose from about 15
// a day to between 116 and 294 a day, most of them the yearly plan's free
// trial check (a $0 SetupIntent, the check card testers prefer), through new
// accounts.
//
// So every endpoint that makes a Stripe object a card can be tried against
// (a Checkout session for a plan, a data pack or a gift, the payment sheet,
// and the payment intents of /stripe/payment-intent) starts the purchase
// through a stripePurchaseStart:
//
//  1. its holds: a network or an address that a burst of declined cards held
//     is refused for the rest of the hold (subscription_stripe_card_hold.go);
//  2. its budgets (a gift's has none), each spent only when every one has
//     room (model.CheckAndRecordAccountActionBudgets):
//     - the network's purchase starts, 10 an hour, which its Checkout
//       sessions, payment sheets and payment intents share;
//     - a free trial's (the yearly plan's): 3 a day for the network and 10 a
//       day for the address;
//     - the address's card purchase starts of every kind, 20 a day: data pack
//       checkouts signed in or not, the monthly plan, payment intents and the
//       free trials together. Looser than the trial's, since data packs are
//       bought again;
//  3. its origin, once Stripe has made its object, for a later burst to find.
//
// Signed in, the Checkout session and the payment sheet also spend the
// address's budget they have always spent, shared with POST
// /onboarding/offer/issue (model.CheckOnboardingRateLimit with
// model.OnboardingOfferRateLimit).
//
// The address is a keyed hash of the caller's /29 or /56, as every caller
// limit keeps it, and infrastructure excluded from caller limits has none. A
// refusal says how long until there is room, and is counted in
// urnetwork_subscription_stripe_purchase_refusals_total{entry,reason}: a hold
// or a daily cap answers too_many_attempts, the hourly budget rate_limited as
// before. A Checkout session and the payment sheet also answer, as values, which
// limit refused (PurchaseLimit*) and when to try again (retry_at), so that a client
// words them itself. A purchase starts once, or twice when the embedded checkout falls
// back to the hosted one. Renewals, the customer portal and the purchase
// reports start nothing and are never refused here. Stripe's own card testing
// defenses still run inside each session, and the Radar rules the owner adds
// beside them.

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The endpoints that start card purchases (the entry label).
const (
	// POST /stripe/create-checkout-session
	stripePurchaseEntryCheckout = "checkout"
	// POST /subscription/stripe/payment-sheet
	stripePurchaseEntryPaymentSheet = "payment_sheet"
	// POST /stripe/payment-intent
	stripePurchaseEntryPaymentIntent = "payment_intent"
	// POST /pay/data/checkout, made without signing in
	stripePurchaseEntryPayData = "pay_data"
	// POST /pay/gift/checkout
	stripePurchaseEntryGift = "gift"
	// POST /subscription/stripe/trial-answer, a yes
	stripePurchaseEntryTrialAnswer = "trial_answer"
)

// Why a card purchase start was refused (the reason label).
const (
	// a burst of declined cards held the network
	stripePurchaseRefusalHoldNetwork = "hold_network"
	// a burst of declined cards held the address
	stripePurchaseRefusalHoldAddress = "hold_address"
	// the network's purchase starts of the hour are spent
	stripePurchaseRefusalNetworkHourly = "network_hourly"
	// the network's free trials of the day are spent
	stripePurchaseRefusalTrialNetwork = "trial_network"
	// the address's free trials of the day are spent
	stripePurchaseRefusalTrialAddress = "trial_address"
	// the address's card purchase starts of the day are spent
	stripePurchaseRefusalAddress = "address"
	// another start held the budgets
	stripePurchaseRefusalBusy = "busy"
)

// Which limit refused a card purchase start (error.limit).
const (
	// the free trial's. A plan without the trial spends none of it
	// (StripePaymentSheetArgs.SkipTrial), and the account keeps its trial
	PurchaseLimitTrial = "trial"
	// one that every card purchase start meets, with a trial or without
	PurchaseLimitGeneral = "general"
)

// The entries and reasons, in label order, for the series made up front.
var (
	stripePurchaseEntries = []string{
		stripePurchaseEntryCheckout,
		stripePurchaseEntryPaymentSheet,
		stripePurchaseEntryPaymentIntent,
		stripePurchaseEntryPayData,
		stripePurchaseEntryGift,
		stripePurchaseEntryTrialAnswer,
	}
	stripePurchaseRefusalReasons = []string{
		stripePurchaseRefusalHoldNetwork,
		stripePurchaseRefusalHoldAddress,
		stripePurchaseRefusalNetworkHourly,
		stripePurchaseRefusalTrialNetwork,
		stripePurchaseRefusalTrialAddress,
		stripePurchaseRefusalAddress,
		stripePurchaseRefusalBusy,
	}
)

// Card purchase starts refused, by entry and reason.
var stripePurchaseRefusalsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "subscription",
	Name:      "stripe_purchase_refusals_total",
	Help:      "Card purchase starts refused before Stripe made anything, by entry (checkout, payment_sheet, payment_intent, pay_data, gift, trial_answer) and reason (hold_network, hold_address: a burst of declined cards held the network or the address for 24 hours; network_hourly: 10 purchase starts of the network an hour; trial_network, trial_address: 3 free trials of the network and 10 of the address a day; address: 20 card purchase starts of the address a day; busy: another start held the budgets)",
}, []string{"entry", "reason"})

// Registers the metric, every series from the start so the first refusal is
// an increase.
func init() {
	prometheus.MustRegister(stripePurchaseRefusalsTotal)
	for _, entry := range stripePurchaseEntries {
		for _, reason := range stripePurchaseRefusalReasons {
			stripePurchaseRefusalsTotal.WithLabelValues(entry, reason)
		}
	}
}

// The purchase start budgets' tunables.
type stripePurchaseStartSettings struct {
	// The most card purchases, Checkout sessions, payment sheets and payment
	// intents together, one network may start within NetworkWindow. 10: a
	// purchase starts one or two, and the 2026-11 card testing ran through two
	// or three sessions, so this does not stop that shape alone, but it stops
	// one account from making sessions without end. Non-positive disables the
	// network's budget.
	NetworkLimit int
	// The trailing window of NetworkLimit. At most the 24 hours the attempts
	// are kept for (model.AccountActionAttemptRetention is twice that).
	NetworkWindow time.Duration
	// The most free trials, the yearly plan's Checkout sessions and payment
	// sheets together, one network may start within TrialWindow. 3 (owner,
	// 2026-11-28): a network takes one trial, which starts once, or twice when
	// the embedded checkout falls back to the hosted one. Non-positive
	// disables it.
	TrialNetworkLimit int
	// The most free trials started from one address within TrialWindow,
	// whatever their networks. 10 (owner, 2026-11-28): card testers made new
	// accounts for more trials. Non-positive disables it.
	TrialAddressLimit int
	// The trailing window of the trial limits. 24 hours, at most the 24 hours
	// the attempts are kept for.
	TrialWindow time.Duration
	// The most card purchases of every kind started from one address within
	// AddressWindow, free trials among them. 20 (owner, 2026-11-28: looser
	// than the trial's), the only limit by address of a data pack checkout
	// made without signing in besides its per-minute one. Non-positive
	// disables it.
	AddressLimit int
	// The trailing window of AddressLimit. 24 hours, at most the 24 hours the
	// attempts are kept for.
	AddressWindow time.Duration
}

// A new instance on every call.
func defaultStripePurchaseStartSettings() *stripePurchaseStartSettings {
	return &stripePurchaseStartSettings{
		NetworkLimit:      10,
		NetworkWindow:     time.Hour,
		TrialNetworkLimit: 3,
		TrialAddressLimit: 10,
		TrialWindow:       24 * time.Hour,
		AddressLimit:      20,
		AddressWindow:     24 * time.Hour,
	}
}

// The settings purchase starts are budgeted with. Replaceable only by tests;
// production never mutates it.
var stripePurchaseStartSettingsFunc = defaultStripePurchaseStartSettings

// The answer when another purchase start of the network holds its budget.
const stripePurchaseStartBusyMessage = "Another purchase is starting for your account. Please try again in a moment."

// Spends a start's budgets: model.CheckAndRecordAccountActionBudgets.
// Replaceable only by hermetic tests.
var stripePurchaseSpendBudgets = model.CheckAndRecordAccountActionBudgets

// A caller's address as the purchase limits keep it.
type stripePurchaseAddress struct {
	// the keyed hash of the address's /29 or /56 as hex, as its holds and
	// origins name it
	HashHex string
	// the hash cut to an id, as its budgets are kept
	BudgetId server.Id
}

// The address of a card purchase start's caller, nil when it has none that
// counts: no address that parses, or one of the infrastructure excluded from
// caller limits (server.RateLimitClient). Replaceable only by hermetic tests,
// which have no key for the hash.
var stripePurchaseAddressFunc = func(clientSession *session.ClientSession) (address *stripePurchaseAddress) {
	server.HandleError(func() {
		rateLimitClient, err := server.NewRateLimitClient(clientSession.ClientAddress)
		if err != nil {
			// a session made from storage keeps only the hash
			clientAddressHash, _, err := clientSession.ClientAddressHashPort()
			if err != nil {
				return
			}
			rateLimitClient = server.NewStoredRateLimitClient(clientAddressHash)
		}
		if rateLimitClient.Excluded() {
			return
		}
		addressHash := rateLimitClient.IpHash()
		address = &stripePurchaseAddress{
			HashHex:  rateLimitClient.IpHashHex(),
			BudgetId: server.Id([16]byte(addressHash[:16])),
		}
	}, func(err error) {
		glog.Warningf("[stripe]purchase start: the caller's address could not be keyed, so no address limit applies: %s\n", err)
	})
	return
}

// One card purchase start: where it comes in, the network it buys for and its
// caller's address.
type stripePurchaseStart struct {
	entry string
	// the signed-in buyer's network; nil for a checkout made without signing
	// in, whose named network only receives the purchase
	networkId *server.Id
	// whether it starts the yearly plan's free trial
	trial   bool
	address *stripePurchaseAddress
}

// The start of a card purchase at entry by the caller of clientSession.
func newStripePurchaseStart(
	clientSession *session.ClientSession,
	entry string,
	networkId *server.Id,
	trial bool,
) *stripePurchaseStart {
	return &stripePurchaseStart{
		entry:     entry,
		networkId: networkId,
		trial:     trial,
		address:   stripePurchaseAddressFunc(clientSession),
	}
}

// A refused card purchase start: its `PurchaseErrorCode*`, the words the
// client shows, the limit that refused it, and when to try again, nil when that is
// not known.
type stripePurchaseRefusal struct {
	Code    string
	Message string
	Limit   string
	RetryAt *time.Time
}

func (self *stripePurchaseRefusal) checkoutResult() *StripeCreateCheckoutSessionResult {
	result := stripeCheckoutError(self.Code, self.Message)
	result.Error.Limit = self.Limit
	result.Error.RetryAt = self.RetryAt
	return result
}

func (self *stripePurchaseRefusal) paymentSheetResult() *StripePaymentSheetResult {
	result := stripePaymentSheetError(self.Code, self.Message)
	result.Error.Limit = self.Limit
	result.Error.RetryAt = self.RetryAt
	return result
}

// The time retryAfter from now, on the next full minute: clients show minutes, and
// the time they show is never too early.
func stripePurchaseRetryAt(now time.Time, retryAfter time.Duration) time.Time {
	return now.UTC().Add(retryAfter + time.Minute - time.Nanosecond).Truncate(time.Minute)
}

// Counts and logs a refusal of the start, and returns it. A retryAfter that isn't
// positive is a wait that is not known.
func (self *stripePurchaseStart) refuse(reason string, code string, message string, retryAfter time.Duration) *stripePurchaseRefusal {
	stripePurchaseRefusalsTotal.WithLabelValues(self.entry, reason).Inc()
	networkText := "none"
	if self.networkId != nil {
		networkText = self.networkId.String()
	}
	glog.Infof("[stripe]%s purchase start for network %s refused (%s): %s\n", self.entry, networkText, reason, message)
	refusal := &stripePurchaseRefusal{
		Code:    code,
		Message: message,
		Limit:   PurchaseLimitGeneral,
	}
	if reason == stripePurchaseRefusalTrialNetwork || reason == stripePurchaseRefusalTrialAddress {
		refusal.Limit = PurchaseLimitTrial
	}
	if 0 < retryAfter {
		retryAt := stripePurchaseRetryAt(server.NowUtc(), retryAfter)
		refusal.RetryAt = &retryAt
	}
	return refusal
}

// The subjects the start is held by and records as its origin: its network
// and its address.
func (self *stripePurchaseStart) holdSubjects() []string {
	subjects := []string{}
	if self.networkId != nil {
		subjects = append(subjects, stripeCardHoldNetworkSubject(*self.networkId))
	}
	if self.address != nil {
		subjects = append(subjects, stripeCardHoldAddressSubject(self.address.HashHex))
	}
	return subjects
}

// The refusal of the start by a hold of its network or its address, with the
// longer wait when both are held; nil when neither is, or when the holds
// cannot be read, which is logged.
func (self *stripePurchaseStart) holdRefusal(ctx context.Context) *stripePurchaseRefusal {
	subjects := self.holdSubjects()
	if len(subjects) == 0 {
		return nil
	}
	holds := stripeCardHolds
	subject, remaining, err := func() (string, time.Duration, error) {
		readCtx, cancel := context.WithTimeout(ctx, holds.settings.RedisTimeout)
		defer cancel()
		return holds.store.longestHold(readCtx, subjects)
	}()
	if err != nil {
		glog.Warningf("[stripe]%s purchase start: the holds could not be read, so none refuses it: %s\n", self.entry, err)
		return nil
	}
	if subject == "" {
		return nil
	}
	reason := stripePurchaseRefusalHoldNetwork
	if stripeCardHoldSubjectKind(subject) == stripeCardHoldSubjectAddress {
		reason = stripePurchaseRefusalHoldAddress
	}
	return self.refuse(reason, PurchaseErrorCodeTooManyAttempts, stripeCardHoldRefusalMessage(remaining), remaining)
}

// The budgets the start spends: the network's hourly purchase starts, a free
// trial's daily ones by network and by address, and the address's daily card
// purchase starts.
func (self *stripePurchaseStart) budgets(settings *stripePurchaseStartSettings) []model.AccountActionBudget {
	budgets := []model.AccountActionBudget{}
	add := func(id server.Id, action string, limit int, window time.Duration) {
		if limit <= 0 || window <= 0 {
			return
		}
		budgets = append(budgets, model.AccountActionBudget{
			Id:     id,
			Action: action,
			Limit:  limit,
			Window: window,
		})
	}
	if self.networkId != nil {
		add(*self.networkId, model.AccountActionStripePurchaseStart, settings.NetworkLimit, settings.NetworkWindow)
		if self.trial {
			add(*self.networkId, model.AccountActionStripeTrialStart, settings.TrialNetworkLimit, settings.TrialWindow)
		}
	}
	if self.address != nil {
		if self.trial {
			add(self.address.BudgetId, model.AccountActionStripeTrialStartAddress, settings.TrialAddressLimit, settings.TrialWindow)
		}
		add(self.address.BudgetId, model.AccountActionStripePurchaseStartAddress, settings.AddressLimit, settings.AddressWindow)
	}
	return budgets
}

// Spends one start from each of the start's budgets and answers why the start
// is refused, nil when it may go ahead. A refusal spends nothing and names
// the budget with the longest wait, and the wait. A failure to read the
// budgets raises, as every budget read does.
func (self *stripePurchaseStart) budgetRefusal(ctx context.Context, settings *stripePurchaseStartSettings) *stripePurchaseRefusal {
	budgets := self.budgets(settings)
	if len(budgets) == 0 {
		return nil
	}
	err := stripePurchaseSpendBudgets(ctx, budgets...)
	if err == nil {
		return nil
	}
	if errors.Is(err, model.ErrAccountActionBudgetsBusy) {
		return self.refuse(stripePurchaseRefusalBusy, PurchaseErrorCodeRateLimited, stripePurchaseStartBusyMessage, 0)
	}
	retryAfter := time.Duration(0)
	var budgetRefusal *model.AccountActionBudgetRefusal
	if errors.As(err, &budgetRefusal) {
		retryAfter = budgetRefusal.RetryAfter
		switch budgetRefusal.Action {
		case model.AccountActionStripeTrialStart:
			return self.refuse(stripePurchaseRefusalTrialNetwork, PurchaseErrorCodeTooManyAttempts, err.Error(), retryAfter)
		case model.AccountActionStripeTrialStartAddress:
			return self.refuse(stripePurchaseRefusalTrialAddress, PurchaseErrorCodeTooManyAttempts, err.Error(), retryAfter)
		case model.AccountActionStripePurchaseStartAddress:
			return self.refuse(stripePurchaseRefusalAddress, PurchaseErrorCodeTooManyAttempts, err.Error(), retryAfter)
		}
	}
	// the network's hourly budget, whose refusal names the wait
	return self.refuse(stripePurchaseRefusalNetworkHourly, PurchaseErrorCodeRateLimited, err.Error(), retryAfter)
}

// Records the start's origin once Stripe has made its object, for a burst to
// find (subscription_stripe_card_hold.go): the address among the network's,
// and for a Checkout session, its network and address. Best effort: what
// cannot be recorded is logged.
func (self *stripePurchaseStart) recordOrigin(ctx context.Context, checkoutSessionId string) {
	holds := stripeCardHolds
	retention := holds.settings.OriginRetention
	members := self.holdSubjects()
	if retention <= 0 || len(members) == 0 {
		return
	}
	server.HandleError(func() {
		recordCtx, cancel := context.WithTimeout(ctx, holds.settings.RedisTimeout)
		defer cancel()
		if self.networkId != nil && self.address != nil {
			addressSubject := stripeCardHoldAddressSubject(self.address.HashHex)
			if err := holds.store.addOrigin(recordCtx, stripeCardOriginNetworkKey(*self.networkId), []string{addressSubject}, retention); err != nil {
				glog.Warningf("[stripe]%s purchase start: the address of network %s could not be recorded: %s\n", self.entry, *self.networkId, err)
			}
		}
		if checkoutSessionId != "" {
			if err := holds.store.addOrigin(recordCtx, stripeCardOriginSessionKey(checkoutSessionId), members, retention); err != nil {
				glog.Warningf("[stripe]%s purchase start: the origin of checkout session %s could not be recorded: %s\n", self.entry, checkoutSessionId, err)
			}
		}
	}, func(err error) {
		glog.Warningf("[stripe]%s purchase start: the origin could not be recorded: %s\n", self.entry, err)
	})
}
