package controller

// Card cycling at Checkout (owner, 2026-12-05): a Checkout session ends after
// a Radar block or 3 declined cards.
//
// A Checkout session takes card after card until it expires, 24 hours after
// it was made. Since 2026-11-14 about 70 Stripe customers (Checkout makes one
// for each subscription session) tried 3 to 10 cards within minutes, almost
// all on the monthly plan, and 10 of those sessions ended in a paid charge on
// a card that was likely stolen; two of those charges drew early fraud
// warnings. The burst hold (subscription_stripe_card_hold.go) acts only after
// more than 5 failures in 10 minutes, and stops new purchases, not the cards
// tried in a session that is already open.
//
// So each failed card check the card-failure watch reads (charge.failed,
// setup_intent.setup_failed: subscription_stripe_card_failures.go) is matched
// to the open Checkout session it was tried in: by its payment intent (a
// payment-mode session's), else by its Stripe customer (a subscription-mode
// session's). The session's declined cards are counted by card (its
// fingerprint, else its payment method), so the same card tried again counts
// once. Nothing of a card is kept on our servers (owner, 2026-12-22): Redis
// holds the id of one Stripe event for each card, and the cards are read from
// those events at Stripe and compared in memory (declinedCards). The session
// is expired through Stripe's api (POST
// /v1/checkout/sessions/{id}/expire), so it takes no more cards, when
//
//   - Radar blocked the card (the failure's reason class is blocked);
//   - the DeclineLimit-th card (3) is declined. One or two declined cards
//     leave the session open: a customer who mistypes tries again;
//   - its customer or email is cooling down after an earlier session closed
//     this way: at its first declined card.
//
// A session expired so starts a cool-down of CoolDown (24 hours): holds, in
// the store of the burst holds, on the session itself, its Stripe customer,
// its email (a keyed hash, never the address) and the signed-in network that
// started it (its recorded origin; a checkout made without signing in names
// none, and no buyer gets another network held). The address is not held: a
// payment through a shared VPN exit would hold every customer behind it.
// While the cool-down lasts:
//
//   - the network starts no card purchase: every entry answers
//     too_many_attempts with the wait (stripePurchaseStart.holdRefusal);
//   - a declined card in another session of the customer or the email
//     expires that session at once;
//   - the purchase report of the expired session answers invalid with
//     too_many_attempts and the wait (verifyStripeCheckoutSession), so the
//     app shows a clear "try again later" instead of a failed checkout.
//
// Radar's own counts of cards per customer, email and address (the rules the
// owner adds in the dashboard) stop the cards tried across sessions before
// they reach the bank; this ends the session that is open. The watch never
// fails the webhook: what cannot be read, counted, expired or held is logged
// and the event is answered as before. Safe for concurrent use.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Why a Checkout session was closed (the reason label).
const (
	// Radar blocked a card tried in it
	stripeCheckoutClosedRadarBlock = "radar_block"
	// DeclineLimit cards were declined in it
	stripeCheckoutClosedDeclines = "declines"
	// a card was declined in it while its customer or email cooled down
	stripeCheckoutClosedCoolDown = "cool_down"
)

var stripeCheckoutClosedReasons = []string{
	stripeCheckoutClosedRadarBlock,
	stripeCheckoutClosedDeclines,
	stripeCheckoutClosedCoolDown,
}

// Checkout sessions expired for card cycling, by reason.
var stripeCheckoutSessionsClosedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "subscription",
	Name:      "stripe_checkout_sessions_closed_total",
	Help:      "Stripe Checkout sessions expired because cards were cycled through them, by reason (radar_block: Radar blocked a card; declines: the third declined card; cool_down: a declined card while the session's customer or email cooled down after an earlier session closed): the session takes no more cards, and its customer, email and network wait 24 hours",
}, []string{"reason"})

// Registers the metric, every series from the start so the first close is
// an increase.
func init() {
	prometheus.MustRegister(stripeCheckoutSessionsClosedTotal)
	for _, reason := range stripeCheckoutClosedReasons {
		stripeCheckoutSessionsClosedTotal.WithLabelValues(reason)
	}
}

// The watch's tunables.
type stripeCheckoutCyclingSettings struct {
	// The declined cards that close a session. 3 (owner, 2026-12-05): a
	// customer who mistypes once or twice keeps the session. Non-positive
	// turns the count off; a Radar block still closes a session.
	DeclineLimit int
	// How long a session's declined cards are counted. 24 hours, the most a
	// Checkout session lives.
	SessionRetention time.Duration
	// How often one event is asked of Stripe before its card stays unknown.
	CardReadAttempts int
	// Bounds the reads of a failure's earlier cards together, so the rest of
	// WatchTimeout is left to close the session.
	CardReadTimeout time.Duration
	// How long a closed session's customer, email and network wait, and the
	// report answers the wait. 24 hours, as a burst's hold (owner,
	// 2026-11-28): card testers came back day after day. Non-positive holds
	// nothing.
	CoolDown time.Duration
	// The most open sessions of one customer read for a failure. 10: Checkout
	// makes a customer for the one session it was made in.
	CustomerSessionLimit int
	// Bounds the watch of one failure: the Stripe reads, Redis, the expiry
	// and the holds together, so the webhook is never held long.
	WatchTimeout time.Duration
}

// A new instance on every call.
func defaultStripeCheckoutCyclingSettings() *stripeCheckoutCyclingSettings {
	return &stripeCheckoutCyclingSettings{
		DeclineLimit:         3,
		SessionRetention:     24 * time.Hour,
		CardReadAttempts:     2,
		CardReadTimeout:      4 * time.Second,
		CoolDown:             24 * time.Hour,
		CustomerSessionLimit: 10,
		WatchTimeout:         10 * time.Second,
	}
}

// The settings the watch reads. Replaceable only by tests.
var stripeCheckoutCyclingSettingsFunc = defaultStripeCheckoutCyclingSettings

// A Checkout session as the list endpoint answers it.
type stripeCheckoutCyclingSession struct {
	Id              string          `json:"id"`
	Status          string          `json:"status"`
	Customer        json.RawMessage `json:"customer"`
	CustomerEmail   string          `json:"customer_email"`
	CustomerDetails *struct {
		Email string `json:"email"`
	} `json:"customer_details"`
}

// The email the session's buyer gave, normalized as a sign-in email is, ""
// for none.
func (self *stripeCheckoutCyclingSession) email() string {
	email := self.CustomerEmail
	if self.CustomerDetails != nil && self.CustomerDetails.Email != "" {
		email = self.CustomerDetails.Email
	}
	normalEmail, userAuthType := model.NormalUserAuth(email)
	if userAuthType != model.UserAuthTypeEmail {
		return ""
	}
	return normalEmail
}

type stripeCheckoutCyclingSessionList struct {
	Data []*stripeCheckoutCyclingSession `json:"data"`
}

// The subject of a closed session's hold, which the report reads.
func stripeCardHoldSessionSubject(checkoutSessionId string) string {
	return stripeCardHoldSubjectSession + ":" + checkoutSessionId
}

// The subject of a Stripe customer's hold.
func stripeCardHoldCustomerSubject(customerId string) string {
	return stripeCardHoldSubjectCustomer + ":" + customerId
}

// The keyed hash of a normalized email, as hex. Replaceable only by tests.
var stripeCardHoldEmailHashFunc = func(normalEmail string) string {
	pepper := server.ScopedVault.RequireSimpleResource("client.yml").RequireString("client_ip_hash_pepper")
	h := sha256.New()
	h.Write([]byte("stripe-card-hold-email\x00"))
	h.Write([]byte(pepper))
	h.Write([]byte("\x00"))
	h.Write([]byte(normalEmail))
	return hex.EncodeToString(h.Sum(nil))
}

// The subject of an email's hold, by its keyed hash: never the address.
func stripeCardHoldEmailSubject(normalEmail string) string {
	return stripeCardHoldSubjectEmail + ":" + stripeCardHoldEmailHashFunc(normalEmail)
}

// The words of a closed session's purchase report, with remaining left of
// its cool-down.
func stripeCheckoutClosedMessage(remaining time.Duration) string {
	return fmt.Sprintf(
		"This checkout was closed after its cards were declined, and new card purchases are paused. Please try again in %s.",
		model.AccountActionRetryText(remaining),
	)
}

// The purchase report's refusal of a session closed for card cycling while
// its cool-down lasts: too_many_attempts with the wait. nil when the session
// was not closed so, its cool-down is over, or the holds cannot be read
// (logged).
func stripeCheckoutClosedRefusal(ctx context.Context, checkoutSessionId string) *OnboardingError {
	holds := stripeCardHolds
	readCtx, cancel := context.WithTimeout(ctx, holds.settings.RedisTimeout)
	defer cancel()
	subject, remaining, err := holds.store.longestHold(readCtx, []string{stripeCardHoldSessionSubject(checkoutSessionId)})
	if err != nil {
		glog.Warningf("[stripe]checkout cycling: the hold of session %s could not be read: %s\n", checkoutSessionId, err)
		return nil
	}
	if subject == "" {
		return nil
	}
	return &OnboardingError{
		Code:    PurchaseErrorCodeTooManyAttempts,
		Message: stripeCheckoutClosedMessage(remaining),
	}
}

// Watches the Checkout sessions cards are tried in. Safe for concurrent use.
type stripeCheckoutCyclingWatch struct {
	settings func() *stripeCheckoutCyclingSettings
	// the open sessions a failure's payment intent or customer was tried in
	openSessions func(ctx context.Context, failure *stripeCardFailure, customerSessionLimit int) ([]*stripeCheckoutCyclingSession, error)
	// adds a failure's event to the session's declined cards and returns the
	// events kept there, the earliest first
	addDecline func(ctx context.Context, checkoutSessionId string, eventId string, now time.Time, retention time.Duration) ([]string, error)
	// takes an event out again: an earlier one names its card
	dropDecline func(ctx context.Context, checkoutSessionId string, eventId string) error
	// the card a failure's event names, read from Stripe, "" for none
	declinedCard func(ctx context.Context, eventId string) (string, error)
	// expires the session at Stripe
	expire func(ctx context.Context, checkoutSessionId string) error
	// where the holds are kept, and the sessions' origins read
	holds func() *stripeCardHolder
	now   func() time.Time
}

// The process's watch. Replaceable only by tests.
var stripeCheckoutCycling = &stripeCheckoutCyclingWatch{
	settings:     func() *stripeCheckoutCyclingSettings { return stripeCheckoutCyclingSettingsFunc() },
	openSessions: stripeCheckoutCyclingOpenSessions,
	addDecline:   stripeCheckoutCyclingRedisAddDecline,
	dropDecline:  stripeCheckoutCyclingRedisDropDecline,
	declinedCard: stripeDeclinedCardOfEvent,
	expire:       stripeCheckoutCyclingExpire,
	holds:        func() *stripeCardHolder { return stripeCardHolds },
	now:          server.NowUtc,
}

// Watches one failed card check (see the file comment). Never fails: what
// cannot be read, counted, expired or held is logged.
func (self *stripeCheckoutCyclingWatch) watch(ctx context.Context, failure *stripeCardFailure) {
	if failure == nil || (failure.PaymentIntentId == "" && failure.CustomerId == "") {
		return
	}
	settings := self.settings()
	server.HandleError(func() {
		watchCtx, cancel := context.WithTimeout(ctx, settings.WatchTimeout)
		defer cancel()
		checkoutSessions, err := self.openSessions(watchCtx, failure, settings.CustomerSessionLimit)
		if err != nil {
			glog.Warningf("[stripe]checkout cycling: the sessions of failure %s could not be read: %s\n", failure.EventId, err)
			return
		}
		for _, checkoutSession := range checkoutSessions {
			self.watchSession(watchCtx, failure, checkoutSession, settings)
		}
	}, func(err error) {
		glog.Warningf("[stripe]checkout cycling: failure %s could not be watched: %s\n", failure.EventId, err)
	})
}

// Counts the failure's card in one open session, and closes the session when
// it is due.
func (self *stripeCheckoutCyclingWatch) watchSession(
	ctx context.Context,
	failure *stripeCardFailure,
	checkoutSession *stripeCheckoutCyclingSession,
	settings *stripeCheckoutCyclingSettings,
) {
	holds := self.holds()
	customerId := stripeIdFromRaw(checkoutSession.Customer)
	if customerId == "" {
		customerId = failure.CustomerId
	}
	identitySubjects := []string{}
	if customerId != "" {
		identitySubjects = append(identitySubjects, stripeCardHoldCustomerSubject(customerId))
	}
	if email := checkoutSession.email(); email != "" {
		server.HandleError(func() {
			identitySubjects = append(identitySubjects, stripeCardHoldEmailSubject(email))
		}, func(err error) {
			// the session's other subjects still count
			glog.Warningf("[stripe]checkout cycling: the email of session %s could not be keyed: %s\n", checkoutSession.Id, err)
		})
	}

	eventIds, err := self.addDecline(ctx, checkoutSession.Id, failure.EventId, self.now(), settings.SessionRetention)
	if err != nil {
		glog.Warningf("[stripe]checkout cycling: the declined card of failure %s in session %s could not be counted: %s\n", failure.EventId, checkoutSession.Id, err)
	}
	// each event kept is a card, until this one is compared to the others
	count := len(eventIds)
	blocked := failure.ReasonClass == stripeCardFailureReasonBlocked
	if !blocked && 0 < settings.DeclineLimit {
		// a block closes the session whatever the count, so it waits for no read
		count = self.declinedCards(ctx, failure, checkoutSession.Id, eventIds, settings)
	}

	reason := ""
	switch {
	case blocked:
		reason = stripeCheckoutClosedRadarBlock
	case 0 < settings.DeclineLimit && settings.DeclineLimit <= count:
		reason = stripeCheckoutClosedDeclines
	case 0 < len(identitySubjects):
		if subject, _, err := holds.store.longestHold(ctx, identitySubjects); err != nil {
			glog.Warningf("[stripe]checkout cycling: the holds of session %s could not be read: %s\n", checkoutSession.Id, err)
		} else if subject != "" {
			reason = stripeCheckoutClosedCoolDown
		}
	}
	if reason == "" {
		return
	}

	if err := self.expire(ctx, checkoutSession.Id); err != nil {
		glog.Warningf("[stripe]checkout cycling: session %s could not be expired (%s): %s\n", checkoutSession.Id, reason, err)
		return
	}
	stripeCheckoutSessionsClosedTotal.WithLabelValues(reason).Inc()

	subjects := []string{stripeCardHoldSessionSubject(checkoutSession.Id)}
	subjects = append(subjects, identitySubjects...)
	if members, err := holds.store.origin(ctx, stripeCardOriginSessionKey(checkoutSession.Id)); err != nil {
		glog.Warningf("[stripe]checkout cycling: the origin of session %s could not be read: %s\n", checkoutSession.Id, err)
	} else {
		for _, member := range members {
			// the signed-in network that started it; never its address
			if stripeCardHoldSubjectKind(member) == stripeCardHoldSubjectNetwork {
				subjects = append(subjects, member)
			}
		}
	}
	if 0 < settings.CoolDown {
		if err := holds.store.hold(ctx, subjects, failure.OwnerKind, settings.CoolDown); err != nil {
			glog.Warningf("[stripe]checkout cycling: the cool-down of session %s could not be placed: %s\n", checkoutSession.Id, err)
		} else {
			for _, subject := range subjects {
				stripeCardHoldsTotal.WithLabelValues(stripeCardHoldSubjectKind(subject)).Inc()
			}
		}
	}
	// an email is its hash
	glog.Warningf(
		"[stripe]checkout cycling: session %s expired (%s, %d declined cards); %s held for %s\n",
		checkoutSession.Id, reason, count, strings.Join(subjects, ", "), model.AccountActionRetryText(settings.CoolDown),
	)
}

// declinedCards is how many cards the session has had declined, the failure's
// own included, up to DeclineLimit. eventIds are the events kept for the
// session, the earliest first; the card of each is read from Stripe and lives
// only here.
//
// A failure whose card an earlier event names is taken out again, so the events
// kept stay one for each card, and a failure needs at most DeclineLimit - 1
// reads. Of two failures of one card at the same moment both see both, and the
// later one is taken out. An event Stripe does not answer counts as no card
// this time and stays: a customer's checkout is not closed on a guess, and the
// next failure counts it.
func (self *stripeCheckoutCyclingWatch) declinedCards(
	ctx context.Context,
	failure *stripeCardFailure,
	checkoutSessionId string,
	eventIds []string,
	settings *stripeCheckoutCyclingSettings,
) int {
	// a failure that names no card is a card of its own
	cardOf := func(eventId string, cardKey string) string {
		if cardKey == "" {
			return "event:" + eventId
		}
		return cardKey
	}
	readCtx, cancel := context.WithTimeout(ctx, settings.CardReadTimeout)
	defer cancel()
	readCard := func(eventId string) (cardKey string, err error) {
		for range max(1, settings.CardReadAttempts) {
			if cardKey, err = self.declinedCard(readCtx, eventId); err == nil || readCtx.Err() != nil {
				return
			}
		}
		return
	}

	card := cardOf(failure.EventId, failure.CardKey)
	cards := map[string]bool{card: true}
	earlier, repeated := true, false
	for _, eventId := range eventIds {
		if eventId == failure.EventId {
			earlier = false
			continue
		}
		if settings.DeclineLimit <= len(cards) {
			break
		}
		cardKey, err := readCard(eventId)
		if err != nil {
			glog.Warningf("[stripe]checkout cycling: the declined card of event %s in session %s could not be read, so it is not counted now: %s\n", eventId, checkoutSessionId, err)
			continue
		}
		eventCard := cardOf(eventId, cardKey)
		repeated = repeated || earlier && eventCard == card
		cards[eventCard] = true
	}
	if repeated {
		if err := self.dropDecline(ctx, checkoutSessionId, failure.EventId); err != nil {
			glog.Warningf("[stripe]checkout cycling: the repeated card of failure %s in session %s stays listed: %s\n", failure.EventId, checkoutSessionId, err)
		}
	}
	return len(cards)
}

// stripeDeclinedCardOfEvent is the card a charge.failed or
// setup_intent.setup_failed event names (see stripeCardFailure.CardKey), read
// from Stripe, which keeps its events 30 days. "" for an event that names none.
func stripeDeclinedCardOfEvent(ctx context.Context, eventId string) (string, error) {
	event, err := server.HttpGetRequireStatusOk[*StripeWebhookArgs](
		ctx,
		fmt.Sprintf("%s/v1/events/%s", stripeApiBaseUrl, url.PathEscape(eventId)),
		func(header http.Header) {
			header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
		},
		server.ResponseJsonObject[*StripeWebhookArgs],
	)
	if err != nil {
		return "", err
	}
	if event == nil || event.Data == nil {
		return "", fmt.Errorf("event %s has no object", eventId)
	}
	switch event.Type {
	case "charge.failed":
		var charge stripeCardFailureChargeObject
		if err := json.Unmarshal(event.Data.Object, &charge); err != nil {
			return "", err
		}
		return charge.cardKey(), nil
	case "setup_intent.setup_failed":
		var setupIntent stripeCardFailureSetupIntentObject
		if err := json.Unmarshal(event.Data.Object, &setupIntent); err != nil {
			return "", err
		}
		return setupIntent.cardKey(), nil
	}
	return "", nil
}

// The open Checkout sessions the failure was tried in: the session of its
// payment intent, else the open sessions of its customer, at most limit.
func stripeCheckoutCyclingOpenSessions(ctx context.Context, failure *stripeCardFailure, limit int) ([]*stripeCheckoutCyclingSession, error) {
	list := func(query url.Values) ([]*stripeCheckoutCyclingSession, error) {
		sessions, err := server.HttpGetRequireStatusOk[*stripeCheckoutCyclingSessionList](
			ctx,
			fmt.Sprintf("%s/v1/checkout/sessions?%s", stripeApiBaseUrl, query.Encode()),
			func(header http.Header) {
				header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
			},
			server.ResponseJsonObject[*stripeCheckoutCyclingSessionList],
		)
		if err != nil {
			return nil, err
		}
		open := []*stripeCheckoutCyclingSession{}
		for _, checkoutSession := range sessions.Data {
			if checkoutSession != nil && checkoutSession.Id != "" && checkoutSession.Status == "open" {
				open = append(open, checkoutSession)
			}
		}
		return open, nil
	}
	if failure.PaymentIntentId != "" {
		open, err := list(url.Values{
			"payment_intent": []string{failure.PaymentIntentId},
			"limit":          []string{"1"},
		})
		if err != nil {
			return nil, fmt.Errorf("the checkout session of payment intent %s: %w", failure.PaymentIntentId, err)
		}
		if 0 < len(open) {
			return open, nil
		}
	}
	if failure.CustomerId == "" || limit <= 0 {
		return nil, nil
	}
	open, err := list(url.Values{
		"customer": []string{failure.CustomerId},
		"status":   []string{"open"},
		"limit":    []string{strconv.Itoa(limit)},
	})
	if err != nil {
		return nil, fmt.Errorf("the open checkout sessions of customer %s: %w", failure.CustomerId, err)
	}
	return open, nil
}

// Expires the session at Stripe. A session that is no longer open is not an
// error once Stripe says it expired.
func stripeCheckoutCyclingExpire(ctx context.Context, checkoutSessionId string) error {
	params := &stripe.CheckoutSessionExpireParams{}
	params.Context = ctx
	params.IdempotencyKey = stripe.String("checkout-cycling-expire-" + checkoutSessionId)
	expired, err := stripeClient().CheckoutSessions.Expire(checkoutSessionId, params)
	if err != nil {
		return err
	}
	if expired != nil && expired.Status != stripe.CheckoutSessionStatusExpired {
		return fmt.Errorf("session %s is %s after its expiry", checkoutSessionId, expired.Status)
	}
	return nil
}

// The Redis key of a session's declined cards, each by the id of a Stripe event.
func stripeCheckoutDeclinesRedisKey(checkoutSessionId string) string {
	return fmt.Sprintf("stripe-checkout-decline-events:{%s}", checkoutSessionId)
}

// Adds the event to the session's declined cards in Redis, a set of Stripe
// event ids by when each came, kept for retention after the last, and returns
// them, the earliest first. One key, so one slot; the commands are idempotent,
// so the client's retry of a lost reply cannot add twice.
func stripeCheckoutCyclingRedisAddDecline(
	ctx context.Context,
	checkoutSessionId string,
	eventId string,
	now time.Time,
	retention time.Duration,
) (eventIds []string, returnErr error) {
	key := stripeCheckoutDeclinesRedisKey(checkoutSessionId)
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			var eventIdsCmd *redis.StringSliceCmd
			_, err := r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.ZAddNX(ctx, key, redis.Z{Score: float64(now.UnixMilli()), Member: eventId})
				eventIdsCmd = pipe.ZRange(ctx, key, 0, -1)
				pipe.PExpire(ctx, key, retention)
				return nil
			})
			server.Raise(err)
			eventIds = eventIdsCmd.Val()
		})
	}, func(err error) {
		eventIds, returnErr = nil, err
	})
	return
}

// Takes the event out of the session's declined cards in Redis. Idempotent.
func stripeCheckoutCyclingRedisDropDecline(ctx context.Context, checkoutSessionId string, eventId string) (returnErr error) {
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.ZRem(ctx, stripeCheckoutDeclinesRedisKey(checkoutSessionId), eventId).Err())
		})
	}, func(err error) {
		returnErr = err
	})
	return
}
