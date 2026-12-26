package controller

// Holds after card testing (owner, 2026-11-28: caps and Radar rules).
//
// A burst of failed card checks (subscription_stripe_card_failures.go) was
// only logged, so the card testers behind it went on starting Checkout
// sessions and payment sheets: 1,370 failed card checks in the week to
// 2026-11-28, in 69 bursts. Now a burst holds whoever made it. For
// HoldDuration (24 hours) no card purchase starts for a held network or from
// a held address: no Checkout session (a plan, a data pack, a gift), payment
// sheet or payment intent is made, and the client is answered
// too_many_attempts with the wait (stripePurchaseStart.holdRefusal,
// subscription_stripe_purchase_limit.go). A burst that goes on renews the
// hold.
//
// What a burst holds follows its owner:
//
//   - a network: the network.
//   - a Stripe customer the server did not make (Checkout makes one for each
//     plan session): the Checkout sessions Stripe lists for the customer, and
//     for each the network and the address that started it.
//   - an intent: for a payment intent, the Checkout session Stripe lists for
//     it, the same way. A SetupIntent without a customer has no session to
//     look up.
//
// And each network held holds the addresses that started its card purchases
// within OriginRetention too. Stripe lists sessions, not who made them, so
// each card purchase start records its origin once Stripe has made its object
// (stripePurchaseStart.recordOrigin): the network a signed-in buyer buys for,
// and the address as a keyed hash of its /29 or /56
// (server.ClientIpHashForAddr), never the address itself. A checkout made
// without signing in records only its address: the network it names receives
// the data, and no buyer may get another network held.
//
// Never held: a subscription's renewals (Stripe charges them; the server makes
// nothing), the customer portal, and the reports of finished purchases.
//
// Holds and origins are Redis keys with a TTL, one key per command, so each
// command stays in one slot. Placing holds never fails the webhook, and holds
// that cannot be read refuse nothing: both are logged. Safe for concurrent
// use.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The kinds of subject a hold names (the subject label of the holds metric).
const (
	stripeCardHoldSubjectNetwork = "network"
	stripeCardHoldSubjectAddress = "address"
	// a Stripe customer, an email (its keyed hash) and a Checkout session,
	// held by a session closed for card cycling
	// (subscription_stripe_checkout_cycling.go)
	stripeCardHoldSubjectCustomer = "customer"
	stripeCardHoldSubjectEmail    = "email"
	stripeCardHoldSubjectSession  = "session"
)

var stripeCardHoldSubjects = []string{
	stripeCardHoldSubjectNetwork,
	stripeCardHoldSubjectAddress,
	stripeCardHoldSubjectCustomer,
	stripeCardHoldSubjectEmail,
	stripeCardHoldSubjectSession,
}

// Holds placed or renewed, by subject kind.
var stripeCardHoldsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "subscription",
	Name:      "stripe_card_holds_total",
	Help:      "Holds placed or renewed by bursts of failed Stripe card checks, and by Checkout sessions closed for card cycling, by subject (network: a network that starts no card purchase for 24 hours; address: an address, its /29 or /56, from which none starts; customer, email: a closed session's Stripe customer and email, whose next declined card closes its session at once; session: the closed session, whose purchase report answers the wait)",
}, []string{"subject"})

// Registers the metric, every series from the start so the first hold is an
// increase.
func init() {
	prometheus.MustRegister(stripeCardHoldsTotal)
	for _, subject := range stripeCardHoldSubjects {
		stripeCardHoldsTotal.WithLabelValues(subject)
	}
}

// The subject of a network's hold.
func stripeCardHoldNetworkSubject(networkId server.Id) string {
	return stripeCardHoldSubjectNetwork + ":" + networkId.String()
}

// The subject of an address's hold, by the hex of its keyed hash.
func stripeCardHoldAddressSubject(addressHashHex string) string {
	return stripeCardHoldSubjectAddress + ":" + addressHashHex
}

// The kind of a subject, "" for a string that names none.
func stripeCardHoldSubjectKind(subject string) string {
	kind, id, ok := strings.Cut(subject, ":")
	if !ok || id == "" {
		return ""
	}
	switch kind {
	case stripeCardHoldSubjectNetwork, stripeCardHoldSubjectAddress,
		stripeCardHoldSubjectCustomer, stripeCardHoldSubjectEmail, stripeCardHoldSubjectSession:
		return kind
	}
	return ""
}

// The origin key of a Checkout session: its network and address.
func stripeCardOriginSessionKey(checkoutSessionId string) string {
	return "session:" + checkoutSessionId
}

// The origin key of a network: the addresses that started its purchases.
func stripeCardOriginNetworkKey(networkId server.Id) string {
	return "network:" + networkId.String()
}

// The holds' tunables.
type stripeCardHoldSettings struct {
	// How long a burst holds what made it. 24 hours (owner, 2026-11-28): the
	// 2026-11 card testing came back day after day, and a customer whose cards
	// were declined can come back the next day. A further burst renews it.
	// Non-positive holds nothing.
	HoldDuration time.Duration
	// How long a card purchase start's origin is kept for a burst to find. 48
	// hours: a Checkout session can be paid for up to 24 hours after it is
	// made, and the failures of its cards burst within that. Non-positive
	// records none.
	OriginRetention time.Duration
	// The most Checkout sessions of one customer read at a burst. 10: Checkout
	// makes a customer for the one session it was made in.
	CustomerSessionLimit int
	// The most subjects one burst holds, which bounds its writes; the
	// addresses of a network past it are not held.
	MaxSubjects int
	// Bounds placing one burst's holds, the Stripe lookups and Redis
	// together, so the webhook is never held long.
	PlaceTimeout time.Duration
	// Bounds a purchase start's read of its holds, and the record of its
	// origin, so a slow Redis never holds a purchase long.
	RedisTimeout time.Duration
}

// A new instance on every call.
func defaultStripeCardHoldSettings() *stripeCardHoldSettings {
	return &stripeCardHoldSettings{
		HoldDuration:         24 * time.Hour,
		OriginRetention:      48 * time.Hour,
		CustomerSessionLimit: 10,
		MaxSubjects:          64,
		PlaceTimeout:         5 * time.Second,
		RedisTimeout:         2 * time.Second,
	}
}

// Where the holds and the origins are kept. Safe for concurrent use.
type stripeCardHoldStore interface {
	// holds each subject for duration from now, renewing a hold it has;
	// ownerKind, the kind of the burst's owner, is kept with the hold
	hold(ctx context.Context, subjects []string, ownerKind string, duration time.Duration) error
	// the subject whose hold has the longest left, and how long that is; ""
	// when none is held
	longestHold(ctx context.Context, subjects []string) (subject string, remaining time.Duration, err error)
	// adds members to the origin under key, each of which is then kept for
	// retention from this add
	addOrigin(ctx context.Context, key string, members []string, retention time.Duration) error
	// the members of the origin under key not yet expired
	origin(ctx context.Context, key string) ([]string, error)
}

// Places the holds of bursts, and keeps them and the origins they are found
// from. Safe for concurrent use.
type stripeCardHolder struct {
	settings *stripeCardHoldSettings
	store    stripeCardHoldStore
	// the Checkout sessions Stripe lists for a customer, at most limit
	customerCheckoutSessionIds func(ctx context.Context, customerId string, limit int) ([]string, error)
	// the Checkout session Stripe lists for a payment intent, "" for none
	paymentIntentCheckoutSessionId func(ctx context.Context, paymentIntentId string) (string, error)
	// writes a hold's line
	reportHold func(line string)
}

// The process's holder. Replaceable only by tests.
var stripeCardHolds = &stripeCardHolder{
	settings:                       defaultStripeCardHoldSettings(),
	store:                          stripeCardHoldRedisStore{},
	customerCheckoutSessionIds:     stripeCheckoutSessionIdsForCustomer,
	paymentIntentCheckoutSessionId: stripeCheckoutSessionIdForPaymentIntent,
	reportHold: func(line string) {
		glog.Warningf("%s\n", line)
	},
}

// Holds what made the burst of the failure's owner, for HoldDuration. Never
// fails: what cannot be looked up or held is logged.
func (self *stripeCardHolder) holdBurst(ctx context.Context, failure *stripeCardFailure) {
	if self.settings.HoldDuration <= 0 {
		return
	}
	server.HandleError(func() {
		holdCtx, cancel := context.WithTimeout(ctx, self.settings.PlaceTimeout)
		defer cancel()
		subjects := self.burstSubjects(holdCtx, failure)
		if len(subjects) == 0 {
			self.reportHold(fmt.Sprintf(
				"[stripe]card hold: none for the burst of %s %s: no network or address is known for it",
				failure.OwnerKind,
				failure.OwnerId,
			))
			return
		}
		if err := self.store.hold(holdCtx, subjects, failure.OwnerKind, self.settings.HoldDuration); err != nil {
			glog.Warningf("[stripe]card hold for the burst of %s %s could not be placed: %s\n", failure.OwnerKind, failure.OwnerId, err)
			return
		}
		for _, subject := range subjects {
			stripeCardHoldsTotal.WithLabelValues(stripeCardHoldSubjectKind(subject)).Inc()
		}
		self.reportHold(stripeCardHoldLine(failure, subjects, self.settings.HoldDuration))
	}, func(err error) {
		glog.Warningf("[stripe]card hold for the burst of %s %s failed: %s\n", failure.OwnerKind, failure.OwnerId, err)
	})
}

// The subjects a burst holds (see the file comment), at most MaxSubjects. A
// lookup that fails is logged, and what the others found is still held.
func (self *stripeCardHolder) burstSubjects(ctx context.Context, failure *stripeCardFailure) []string {
	subjects := []string{}
	add := func(subject string) {
		if stripeCardHoldSubjectKind(subject) == "" || slices.Contains(subjects, subject) || self.settings.MaxSubjects <= len(subjects) {
			return
		}
		subjects = append(subjects, subject)
	}
	addOrigin := func(key string) {
		members, err := self.store.origin(ctx, key)
		if err != nil {
			glog.Warningf("[stripe]card hold for the burst of %s %s: the origin %s could not be read: %s\n", failure.OwnerKind, failure.OwnerId, key, err)
			return
		}
		for _, member := range members {
			add(member)
		}
	}

	switch failure.OwnerKind {
	case stripeCardFailureOwnerNetwork:
		if networkId, err := server.ParseId(failure.OwnerId); err == nil {
			add(stripeCardHoldNetworkSubject(networkId))
		}
	case stripeCardFailureOwnerCustomer:
		// a customer the server did not make: Checkout made it for a session
		checkoutSessionIds, err := self.customerCheckoutSessionIds(ctx, failure.OwnerId, self.settings.CustomerSessionLimit)
		if err != nil {
			glog.Warningf("[stripe]card hold for the burst of customer %s: %s\n", failure.OwnerId, err)
		}
		for _, checkoutSessionId := range checkoutSessionIds {
			addOrigin(stripeCardOriginSessionKey(checkoutSessionId))
		}
	case stripeCardFailureOwnerIntent:
		// Stripe lists sessions by payment intent only, not by setup intent
		if strings.HasPrefix(failure.OwnerId, "pi_") {
			checkoutSessionId, err := self.paymentIntentCheckoutSessionId(ctx, failure.OwnerId)
			if err != nil {
				glog.Warningf("[stripe]card hold for the burst of intent %s: %s\n", failure.OwnerId, err)
			} else if checkoutSessionId != "" {
				addOrigin(stripeCardOriginSessionKey(checkoutSessionId))
			}
		}
	}

	// a network held holds the addresses that started its purchases too
	for _, subject := range slices.Clone(subjects) {
		kind, id, _ := strings.Cut(subject, ":")
		if kind != stripeCardHoldSubjectNetwork {
			continue
		}
		if networkId, err := server.ParseId(id); err == nil {
			addOrigin(stripeCardOriginNetworkKey(networkId))
		}
	}
	return subjects
}

// The fixed line of a burst's holds: what was held, for how long, and the
// burst's owner. An address is its keyed hash, never the address.
func stripeCardHoldLine(failure *stripeCardFailure, subjects []string, duration time.Duration) string {
	return fmt.Sprintf(
		"[stripe]card hold: %s held for %s after the card failure burst of %s %s",
		strings.Join(subjects, ", "),
		model.AccountActionRetryText(duration),
		failure.OwnerKind,
		failure.OwnerId,
	)
}

// The words of a refusal by a hold with remaining left.
func stripeCardHoldRefusalMessage(remaining time.Duration) string {
	return fmt.Sprintf(
		"Too many card attempts were declined for your account or network address, so new card purchases are paused. Please try again in %s.",
		model.AccountActionRetryText(remaining),
	)
}

// The holds and the origins in Redis: a hold is a key that expires with the
// hold, an origin a hash whose fields, its members, each expire a retention
// after they were last added (HPEXPIRE, Redis 7.4 and later), and the hash
// with its last field. A network's origin used to be a set kept a retention
// past its last add, so an address that started one purchase stayed while the
// network started another at least every 48 hours (owner, 2026-12-10: an
// address hash is kept no longer than its window needs). It then was a sorted
// set whose members were scored with their expiry, which reads filtered, but
// a member past its expiry stayed in Redis until the next add or the set's own
// expiry, a retention after its newest member: up to about 96 hours after the
// member's last add, where the threat model says 48 (owner decision 43,
// 2026-12-12: "Tighten to 48 h"). A field's own expiry removes it at its 48
// hours.
type stripeCardHoldRedisStore struct{}

// The Redis key of a subject's hold.
func stripeCardHoldRedisKey(subject string) string {
	return fmt.Sprintf("stripe-card-hold:{%s}", subject)
}

// The Redis key of an origin: a hash of its members, each a field that
// expires a retention after it was last added.
func stripeCardOriginFieldsRedisKey(key string) string {
	return fmt.Sprintf("stripe-card-origin-fields:{%s}", key)
}

// The Redis key of an origin as the release before 2026-12-12 kept it, a
// sorted set of its members scored with the unix millisecond each expires.
// It is read, never added to, so the origins that release recorded are found
// until they expire; each add to the origin removes its members past their
// expiry, and the set itself expires within 48 hours of its last add, so
// within 48 hours of this release. A later release drops the read.
func stripeCardOriginMembersRedisKey(key string) string {
	return fmt.Sprintf("stripe-card-origin-members:{%s}", key)
}

// The Redis key of an origin as the release before 2026-12-10 kept it, a set
// kept a retention past its last add. It is read, never written, so the
// origins a release before this one recorded are found until they expire, 48
// hours after the last of them. A later release drops the read.
func stripeCardOriginRedisKey(key string) string {
	return fmt.Sprintf("stripe-card-origin:{%s}", key)
}

func (self stripeCardHoldRedisStore) hold(
	ctx context.Context,
	subjects []string,
	ownerKind string,
	duration time.Duration,
) (returnErr error) {
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			// a pipeline, not a transaction: each subject's key is in a slot
			// of its own
			_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for _, subject := range subjects {
					pipe.Set(ctx, stripeCardHoldRedisKey(subject), ownerKind, duration)
				}
				return nil
			})
			server.Raise(err)
		})
	}, func(err error) {
		returnErr = err
	})
	return
}

func (self stripeCardHoldRedisStore) longestHold(
	ctx context.Context,
	subjects []string,
) (subject string, remaining time.Duration, returnErr error) {
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			for _, candidate := range subjects {
				// -2 for no key, -1 for a key with no expiry, which no hold is
				ttl, err := r.PTTL(ctx, stripeCardHoldRedisKey(candidate)).Result()
				server.Raise(err)
				if remaining < ttl {
					subject, remaining = candidate, ttl
				}
			}
		})
	}, func(err error) {
		subject, remaining, returnErr = "", 0, err
	})
	return
}

func (self stripeCardHoldRedisStore) addOrigin(
	ctx context.Context,
	key string,
	members []string,
	retention time.Duration,
) (returnErr error) {
	if len(members) == 0 {
		return nil
	}
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			originKey := stripeCardOriginFieldsRedisKey(key)
			values := make([]any, 0, 2*len(members))
			for _, member := range members {
				values = append(values, member, "1")
			}
			// the origin's keys share its hash tag, so one slot. A member
			// added again expires a retention after its last add, and the
			// hash expires with its newest member. The members the release
			// before kept in a sorted set that are past their expiry go too
			_, err := r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.HSet(ctx, originKey, values...)
				pipe.HPExpire(ctx, originKey, retention, members...)
				pipe.PExpire(ctx, originKey, retention)
				pipe.ZRemRangeByScore(ctx, stripeCardOriginMembersRedisKey(key), "-inf", strconv.FormatInt(server.NowUtc().UnixMilli(), 10))
				return nil
			})
			server.Raise(err)
		})
	}, func(err error) {
		returnErr = err
	})
	return
}

func (self stripeCardHoldRedisStore) origin(ctx context.Context, key string) (members []string, returnErr error) {
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			var fieldsCmd *redis.StringSliceCmd
			var scoredCmd *redis.StringSliceCmd
			var legacyCmd *redis.StringSliceCmd
			// the keys share the origin's hash tag, so one slot
			_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				fieldsCmd = pipe.HKeys(ctx, stripeCardOriginFieldsRedisKey(key))
				scoredCmd = pipe.ZRangeByScore(ctx, stripeCardOriginMembersRedisKey(key), &redis.ZRangeBy{
					Min: "(" + strconv.FormatInt(server.NowUtc().UnixMilli(), 10),
					Max: "+inf",
				})
				legacyCmd = pipe.SMembers(ctx, stripeCardOriginRedisKey(key))
				return nil
			})
			server.Raise(err)
			members = fieldsCmd.Val()
			for _, member := range slices.Concat(scoredCmd.Val(), legacyCmd.Val()) {
				if !slices.Contains(members, member) {
					members = append(members, member)
				}
			}
		})
	}, func(err error) {
		members, returnErr = nil, err
	})
	return
}

// The Checkout sessions Stripe lists for a customer, at most limit: Checkout
// makes a customer for the session it was made in, so this finds that
// session.
func stripeCheckoutSessionIdsForCustomer(ctx context.Context, customerId string, limit int) ([]string, error) {
	query := url.Values{}
	query.Set("customer", customerId)
	query.Set("limit", strconv.Itoa(limit))
	sessions, err := server.HttpGetRequireStatusOk[*stripeCheckoutSessionList](
		ctx,
		fmt.Sprintf("%s/v1/checkout/sessions?%s", stripeApiBaseUrl, query.Encode()),
		func(header http.Header) {
			header.Add("Authorization", fmt.Sprintf("Bearer %s", stripeApiTokenFunc()))
		},
		server.ResponseJsonObject[*stripeCheckoutSessionList],
	)
	if err != nil {
		return nil, fmt.Errorf("the checkout sessions of customer %s could not be listed: %v", customerId, err)
	}
	checkoutSessionIds := []string{}
	for _, checkoutSession := range sessions.Data {
		if checkoutSession != nil && checkoutSession.Id != "" {
			checkoutSessionIds = append(checkoutSessionIds, checkoutSession.Id)
		}
	}
	return checkoutSessionIds, nil
}
