package controller

// One free trial per card (owner, 2026-12-22: "We should block trials for 1 per
// card. We should allow unlimited subs per card. If the trial is blocked we should
// ask the user if they want to start a sub now"), and one per account, whatever card
// is used. A trial needs a card: another payment method names none, so it starts no
// trial and stays a way to pay.
//
// Nothing of a card is kept on our servers. Stripe keeps the memory: before a
// trial starts, its card is authorized for a small amount that is released at once
// (subscription_stripe_card_authorization.go), and that charge names the card and,
// in its metadata, the subscription and the network the trial is of. So a card had a
// trial when Stripe has such a charge of the same card for another subscription
// whose trial started, and an account when Stripe has one of the same network. The
// card's fingerprint is read from Stripe, lives in memory for the one
// check, and is written nowhere.
//
//   - Before the bank is asked, Stripe's search looks for those charges
//     (usedBefore). A card that starts no trial is not authorized for one.
//   - After the bank approved, one trial at a time is decided, fleet-wide
//     (stripeTrialTurn): the charges of the last hour are listed, which the search
//     may not find yet, and the subscription is stamped trial_card=first when none
//     of them started a trial (claim). So of two trials that start with one card at
//     the same moment, one starts.
//
// When Stripe cannot say, the trial starts, and
// urnetwork_subscription_stripe_trial_rule_total counts it: a customer is not
// refused on a guess. An account that had its trial is offered none in the first
// place (stripePurchaseTrial), which also knows the trials of the other stores; the
// rule here is for two purchases begun before either trial. A card plan that waits for days already paid for is no trial
// and never gets here (stripeSubscriptionInTrial).
//
// A trial refused here is stamped card_check=trial_used (its card),
// account_trial_used (its account) or no_card and canceled, nothing is charged or
// credited, and the customer is asked whether to subscribe now
// (subscription_stripe_trial_question.go).

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// Subscription metadata: the trial's card, or its account, already had a free trial,
// or its payment method is not a card (beside stripeCardCheckCvcFailed).
const (
	stripeCardCheckTrialUsed        = "trial_used"
	stripeCardCheckAccountTrialUsed = "account_trial_used"
	stripeCardCheckNoCard           = "no_card"
)

// Subscription metadata: the subscription's trial was let start by the rule.
const (
	stripeMetadataTrialCard = "trial_card"
	stripeTrialCardFirst    = "first"
)

// What the rule found (the result label).
const (
	// the first trial of the card and of the account: it starts
	stripeTrialRuleFirst = "first"
	// the card had one: refused, and the customer is asked
	stripeTrialRuleUsed = "used"
	// the account had one: the same
	stripeTrialRuleAccountUsed = "account_used"
	// not a card: the same
	stripeTrialRuleNoCard = "no_card"
	// a card that Stripe names no fingerprint of: only the account is compared
	stripeTrialRuleUnnamed = "unnamed"
	// Stripe did not answer a lookup: the trial starts
	stripeTrialRuleLookupFailed = "lookup_failed"
	// another trial was being decided for too long, or Redis did not answer:
	// decided without waiting
	stripeTrialRuleTurnFailed = "turn_failed"
)

var stripeTrialRuleResults = []string{
	stripeTrialRuleFirst,
	stripeTrialRuleUsed,
	stripeTrialRuleAccountUsed,
	stripeTrialRuleNoCard,
	stripeTrialRuleUnnamed,
	stripeTrialRuleLookupFailed,
	stripeTrialRuleTurnFailed,
}

// Trials judged by the rule, by flow and result.
var stripeTrialRuleTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "subscription",
	Name:      "stripe_trial_rule_total",
	Help:      "Stripe trials judged by the rule of one free trial per card and per account, by flow (payment_sheet, checkout) and result (first: the first of the card and the account, the trial starts; used: the card had one, no trial and the customer is asked to subscribe; account_used: the account had one, the same; no_card: not a card, the same; unnamed: a card with no fingerprint, the trial starts; lookup_failed: Stripe did not answer a lookup, the trial starts; turn_failed: decided without waiting for another trial's decision). A pass that judges the same trial again counts again, and one trial can count a failed lookup beside its result",
}, []string{"flow", "result"})

// Registers the metric, every series from the start so the first of each is an
// increase.
func init() {
	prometheus.MustRegister(stripeTrialRuleTotal)
	for _, flow := range []string{stripeCardCheckFlowPaymentSheet, stripeCardCheckFlowCheckout} {
		for _, result := range stripeTrialRuleResults {
			stripeTrialRuleTotal.WithLabelValues(flow, result)
		}
	}
}

// The rule's tunables.
type stripeTrialRuleSettings struct {
	// Bounds the search and the reads of what it found. 5 seconds: Stripe answers
	// each in well under one, and the bank's answer still has to come within a
	// webhook's wait.
	SearchTimeout time.Duration
	// Bounds the decision after the bank's approval: the wait for the turn, the
	// list, the reads and the stamp.
	ClaimTimeout time.Duration
	// How long a turn lasts when it is not given back (the process ended). Longer
	// than ClaimTimeout, so it never ends under a decision.
	TurnTtl time.Duration
	// How often a waiting decision asks for its turn.
	TurnPoll time.Duration
	// How far back the list goes. An hour, the longest Stripe says its search can
	// be behind.
	ListWindow time.Duration
	// The most charges one decision lists, 100 a request.
	ListMaxCharges int
	// How long an approved Checkout trial may go without the rule's stamp before
	// it counts as started: one approved before the rule was deployed has none.
	UnstampedTime time.Duration
}

// A new instance on every call.
func defaultStripeTrialRuleSettings() *stripeTrialRuleSettings {
	return &stripeTrialRuleSettings{
		SearchTimeout:  5 * time.Second,
		ClaimTimeout:   10 * time.Second,
		TurnTtl:        15 * time.Second,
		TurnPoll:       100 * time.Millisecond,
		ListWindow:     time.Hour,
		ListMaxCharges: 1000,
		UnstampedTime:  2 * time.Minute,
	}
}

// The settings the rule reads. Replaceable only by tests.
var stripeTrialRuleSettingsFunc = defaultStripeTrialRuleSettings

// What Stripe names a card with. Anything else never goes into a search.
var stripeCardFingerprintPattern = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)

// The page size of Stripe's search and lists, their most.
const stripeTrialRulePageSize = 100

// stripeTrialRule judges the trial of one subscription by its card and its account.
// It lives for one check, and so does the fingerprint.
type stripeTrialRule struct {
	sub  *stripe.Subscription
	flow string
	// "" for a subscription that names none
	networkId string
	// "" for a payment method that is not a card, or that names none
	fingerprint string
	settings    *stripeTrialRuleSettings
	now         time.Time
}

func newStripeTrialRule(sub *stripe.Subscription, card *stripe.PaymentMethod, flow string) *stripeTrialRule {
	self := &stripeTrialRule{sub: sub, flow: flow, settings: stripeTrialRuleSettingsFunc(), now: server.NowUtc()}
	if stripeTrialMethodIsCard(card) && card.Card != nil && stripeCardFingerprintPattern.MatchString(card.Card.Fingerprint) {
		self.fingerprint = card.Card.Fingerprint
	}
	if networkId, err := server.ParseId(sub.Metadata[stripeMetadataNetworkId]); err == nil {
		self.networkId = networkId.String()
	}
	return self
}

func (self *stripeTrialRule) count(result string) {
	stripeTrialRuleTotal.WithLabelValues(self.flow, result).Inc()
}

// A lookup that failed. err names no card (subscription_stripe_error_text.go).
func (self *stripeTrialRule) lookupFailed(err error) {
	self.count(stripeTrialRuleLookupFailed)
	glog.Warningf("[stripe]trial rule: could not look up what trials there were before the %s trial of subscription %s: %s\n", self.flow, self.sub.ID, err)
}

// An approved authorization for another subscription's trial, of the same account or
// the same card.
type stripeEarlierTrialCheck struct {
	// the card_check stamp of a trial refused for it
	stamp          string
	subscriptionId string
	checkTime      time.Time
}

// A trial refused for an earlier one: counts it, and returns stamp.
func (self *stripeTrialRule) refused(stamp string) string {
	if stamp == stripeCardCheckAccountTrialUsed {
		self.count(stripeTrialRuleAccountUsed)
	} else {
		self.count(stripeTrialRuleUsed)
	}
	return stamp
}

// usedBefore asks Stripe's search, before the card's bank is asked, whether the
// account or the card had a free trial, and returns the card_check stamp of the
// refusal. "" when neither had, or when Stripe cannot say.
func (self *stripeTrialRule) usedBefore() string {
	ctx, cancel := context.WithTimeout(context.Background(), self.settings.SearchTimeout)
	defer cancel()
	queries := []string{}
	if self.networkId != "" {
		queries = append(queries, fmt.Sprintf(`metadata["%s"]:"%s"`, stripeMetadataNetworkId, self.networkId))
	}
	if self.fingerprint != "" {
		queries = append(queries, fmt.Sprintf(`payment_method_details.card.fingerprint:"%s"`, self.fingerprint))
	}
	var errs error
	for _, query := range queries {
		checks, err := self.search(ctx, query)
		stamp := ""
		if err == nil {
			stamp, err = self.firstStarted(ctx, checks)
		}
		if stamp != "" {
			return self.refused(stamp)
		}
		errs = errors.Join(errs, err)
	}
	if errs != nil {
		self.lookupFailed(errs)
	}
	return ""
}

// needsCard returns the card_check stamp of the refusal of a trial whose payment
// method is not a card, "" for a card.
func (self *stripeTrialRule) needsCard(paymentMethod *stripe.PaymentMethod) string {
	if stripeTrialMethodIsCard(paymentMethod) {
		return ""
	}
	self.count(stripeTrialRuleNoCard)
	return stripeCardCheckNoCard
}

// claim decides the trial after its card's bank approved: the card_check stamp of
// the refusal when another trial of the account or the card started, else "" and the
// subscription is stamped as the first. One trial is decided at a time, so of two
// that start together the second sees the first one's stamp.
func (self *stripeTrialRule) claim() string {
	if self.fingerprint == "" && self.networkId == "" {
		self.count(stripeTrialRuleUnnamed)
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), self.settings.ClaimTimeout)
	defer cancel()
	giveBack, err := stripeTakeTrialTurnFunc(ctx, self.settings)
	if err == nil {
		defer giveBack()
	} else {
		self.count(stripeTrialRuleTurnFailed)
		glog.Warningf("[stripe]trial rule: subscription %s is decided without its turn: %s\n", self.sub.ID, err)
		// what the wait took is not the lookup's
		var lookupCancel context.CancelFunc
		ctx, lookupCancel = context.WithTimeout(context.Background(), self.settings.ClaimTimeout)
		defer lookupCancel()
	}

	stamp := ""
	checks, err := self.list(ctx)
	if err == nil {
		stamp, err = self.firstStarted(ctx, checks)
	}
	if stamp != "" {
		return self.refused(stamp)
	}
	switch {
	case err != nil:
		self.lookupFailed(err)
	case self.fingerprint == "":
		self.count(stripeTrialRuleUnnamed)
	default:
		self.count(stripeTrialRuleFirst)
	}
	params := &stripe.SubscriptionParams{Metadata: map[string]string{stripeMetadataTrialCard: stripeTrialCardFirst}}
	params.Context = ctx
	if _, err := stripeClient().Subscriptions.Update(self.sub.ID, params); err != nil {
		// the trial starts all the same; the attach or its age says so too
		glog.Warningf("[stripe]trial rule: could not stamp subscription %s: %s\n", self.sub.ID, err)
	} else if self.sub.Metadata != nil {
		self.sub.Metadata[stripeMetadataTrialCard] = stripeTrialCardFirst
	}
	return ""
}

// The approved trial checks that Stripe's search finds for the account or the card
// in query, one page of them.
func (self *stripeTrialRule) search(ctx context.Context, query string) ([]*stripeEarlierTrialCheck, error) {
	iter := stripeClient().Charges.Search(&stripe.ChargeSearchParams{
		SearchParams: stripe.SearchParams{
			Context: ctx,
			Query: fmt.Sprintf(
				`%s AND metadata["%s"]:"%s" AND status:"%s"`,
				query, stripeMetadataPurpose, stripePurposeTrialCardCheck, stripe.ChargeStatusSucceeded,
			),
			Limit:  stripe.Int64(stripeTrialRulePageSize),
			Single: true,
		},
	})
	checks := []*stripeEarlierTrialCheck{}
	for iter.Next() {
		checks = self.add(checks, iter.Charge())
	}
	return checks, iter.Err()
}

// The approved trial checks of the account or the card within ListWindow, as
// Stripe's list has them at once.
func (self *stripeTrialRule) list(ctx context.Context) ([]*stripeEarlierTrialCheck, error) {
	params := &stripe.ChargeListParams{
		CreatedRange: &stripe.RangeQueryParams{GreaterThanOrEqual: self.now.Add(-self.settings.ListWindow).Unix()},
	}
	params.Context = ctx
	params.Limit = stripe.Int64(stripeTrialRulePageSize)
	iter := stripeClient().Charges.List(params)
	checks := []*stripeEarlierTrialCheck{}
	for count := 0; count < self.settings.ListMaxCharges && iter.Next(); count += 1 {
		checks = self.add(checks, iter.Charge())
	}
	return checks, iter.Err()
}

// add appends the charge when it is an approved trial check of the account or the
// card for another subscription.
func (self *stripeTrialRule) add(checks []*stripeEarlierTrialCheck, charge *stripe.Charge) []*stripeEarlierTrialCheck {
	if charge == nil || charge.Status != stripe.ChargeStatusSucceeded || charge.Metadata[stripeMetadataPurpose] != stripePurposeTrialCardCheck {
		return checks
	}
	stamp := ""
	switch {
	case self.networkId != "" && charge.Metadata[stripeMetadataNetworkId] == self.networkId:
		stamp = stripeCardCheckAccountTrialUsed
	case self.fingerprint != "" && charge.PaymentMethodDetails != nil && charge.PaymentMethodDetails.Card != nil && charge.PaymentMethodDetails.Card.Fingerprint == self.fingerprint:
		stamp = stripeCardCheckTrialUsed
	default:
		return checks
	}
	subscriptionId := charge.Metadata[stripeMetadataSubscriptionId]
	if !stripeVerifySubscriptionIdPattern.MatchString(subscriptionId) || subscriptionId == self.sub.ID {
		return checks
	}
	return append(checks, &stripeEarlierTrialCheck{stamp: stamp, subscriptionId: subscriptionId, checkTime: time.Unix(charge.Created, 0)})
}

// firstStarted is the stamp of the earliest of the checks whose trial started, "" for
// none. With an error Stripe did not answer one of the reads, and none of the others
// had started.
func (self *stripeTrialRule) firstStarted(ctx context.Context, checks []*stripeEarlierTrialCheck) (string, error) {
	slices.SortStableFunc(checks, func(a *stripeEarlierTrialCheck, b *stripeEarlierTrialCheck) int {
		return cmp.Compare(a.checkTime.Unix(), b.checkTime.Unix())
	})
	read := map[string]bool{}
	var errs error
	for _, check := range checks {
		if read[check.subscriptionId] {
			continue
		}
		read[check.subscriptionId] = true
		params := &stripe.SubscriptionParams{}
		params.Context = ctx
		sub, err := stripeClient().Subscriptions.Get(check.subscriptionId, params)
		if err != nil {
			if stripeErrorStatus(err) != http.StatusNotFound {
				errs = errors.Join(errs, fmt.Errorf("read subscription %s: %w", check.subscriptionId, err))
			}
			continue
		}
		if self.started(sub, check.checkTime) {
			return check.stamp, nil
		}
	}
	return "", errs
}

// started reports whether a trial whose card was approved at checkTime started. One
// refused, for this rule or any other reason, did not. A payment sheet's started
// when it was attached, and one the rule let start is about to be, unless it was
// canceled first: its customer opened a new sheet, and that one is judged. A
// Checkout trial starts with the rule's stamp; one approved before the rule was
// deployed has none, and its age tells it from one that waits for its turn now.
func (self *stripeTrialRule) started(sub *stripe.Subscription, checkTime time.Time) bool {
	if sub == nil || stripeCardCheckRefused(sub) {
		return false
	}
	first := sub.Metadata[stripeMetadataTrialCard] == stripeTrialCardFirst
	switch sub.Metadata[stripeMetadataPaymentSheet] {
	case stripePaymentSheetAttached:
		return true
	case stripePaymentSheetPending:
		return first && sub.Status == stripe.SubscriptionStatusTrialing
	}
	return first || self.settings.UnstampedTime <= self.now.Sub(checkTime)
}

// ----- one decision at a time -----

// The Redis key of the turn: a random token of whoever has it.
const stripeTrialTurnRedisKey = "stripe-trial-turn"

// Gives the turn back only to the one who has it.
const stripeTrialTurnGiveBackScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('DEL', KEYS[1])
end
return 0
`

// Bounds giving a turn back. A turn not given back ends by itself (TurnTtl).
const stripeTrialTurnGiveBackTimeout = 2 * time.Second

// Takes the turn to decide a trial. Replaceable only by tests.
var stripeTakeTrialTurnFunc = stripeTakeTrialTurn

// stripeTakeTrialTurn waits until no other trial is being decided, on any host, and
// returns what gives the turn back. An error when ctx ends first or Redis does not
// answer.
func stripeTakeTrialTurn(ctx context.Context, settings *stripeTrialRuleSettings) (giveBack func(), returnErr error) {
	token := server.NewId().String()
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			for {
				taken, err := r.SetNX(ctx, stripeTrialTurnRedisKey, token, settings.TurnTtl).Result()
				server.Raise(err)
				if !taken {
					// the client sends a lost reply's command again: it may be
					// this one's already
					holder, err := r.Get(ctx, stripeTrialTurnRedisKey).Result()
					if err != nil && !errors.Is(err, server.RedisNil) {
						server.Raise(err)
					}
					taken = err == nil && holder == token
				}
				if taken {
					return
				}
				select {
				case <-ctx.Done():
					server.Raise(ctx.Err())
				case <-time.After(settings.TurnPoll):
				}
			}
		})
	}, func(err error) {
		returnErr = err
	})
	if returnErr != nil {
		return nil, returnErr
	}
	return func() {
		server.HandleError(func() {
			giveBackCtx, cancel := context.WithTimeout(context.Background(), stripeTrialTurnGiveBackTimeout)
			defer cancel()
			server.Redis(giveBackCtx, func(r server.RedisClient) {
				server.Raise(r.Eval(giveBackCtx, stripeTrialTurnGiveBackScript, []string{stripeTrialTurnRedisKey}, token).Err())
			})
		}, func(err error) {
			glog.Warningf("[stripe]trial rule: a turn could not be given back, it ends by itself: %s\n", err)
		})
	}, nil
}
