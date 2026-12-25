// The sign-up budgets of a known extender (owner, 2026-12-22: "Yes, 20 times
// too").
//
// An extender carries many people's sign-ups from one address, so the budgets of
// a source (network_create_source_limit.go) refused the sixth person of a day
// behind it. A known extender's address (KnownExtenderAddressLoaded) has its own,
// in NetworkCreateSourceLimitSettings:
//   - the address budget is ExtenderAddressLimit a day, in the history every
//     address bucket has. So an extender that is withdrawn is at the ordinary
//     budget with all it made in the day counted, and the bucket's other
//     addresses, as before, have what is left of an ordinary one;
//   - the source network budget is ExtenderShortLimit and ExtenderLongLimit, in
//     counters of the network's known extenders. The network's ordinary counters
//     count an extender's sign-ups as before, up to what an ordinary address
//     could make, so its other addresses lose nothing to a busy extender;
//   - what an owner's extenders make past the ordinary address budget counts in
//     one budget of theirs, ExtenderOwnerLimit, wherever they are. Anyone may run
//     an extender, and many of them, so without it the limits of the addresses
//     would add up. Past it, or when it can't be read, each of them is an
//     ordinary address.
package model

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// How a sign-up through a known extender ended, as metric label values.
const (
	extenderSignupCreated = "created"
	// refused by the auth attempt budgets (userAuthCreateAttempt)
	extenderSignupRefusedAttempts = "refused_attempts"
	// refused by the address budget, the source network's or the owner's
	extenderSignupRefusedAddress = "refused_address"
	extenderSignupRefusedRange   = "refused_range"
	extenderSignupRefusedOwner   = "refused_owner"
)

// The budgets of known extenders that a sign-up can use up, as metric label
// values.
const (
	extenderSignupLimitAddress = "address"
	extenderSignupLimitRange   = "range"
	extenderSignupLimitOwner   = "owner"
)

var extenderSignupsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "extender",
		Name:      "signups_total",
		Help:      "Sign-ups from known extenders' addresses by result: created, a new account of any kind; or the budget that refused one, refused_attempts (sign-up attempts in five minutes), refused_address, refused_range (the known extenders of one source network) and refused_owner (the known extenders of one owner, past the ordinary address budget)",
	},
	[]string{"result"},
)

var extenderSignupLimitsReachedCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "extender",
		Name:      "signup_limits_reached_total",
		Help:      "Times an admitted sign-up through a known extender used up a daily sign-up budget: address (a rolling day, so again each time it is used up again), range (the known extenders of one source network, once a UTC day) and owner (those of one owner, once a UTC day)",
	},
	[]string{"limit"},
)

func init() {
	prometheus.MustRegister(extenderSignupsCounter, extenderSignupLimitsReachedCounter)
	for _, result := range []string{
		extenderSignupCreated,
		extenderSignupRefusedAttempts,
		extenderSignupRefusedAddress,
		extenderSignupRefusedRange,
		extenderSignupRefusedOwner,
	} {
		extenderSignupsCounter.WithLabelValues(result)
	}
	for _, limit := range []string{
		extenderSignupLimitAddress,
		extenderSignupLimitRange,
		extenderSignupLimitOwner,
	} {
		extenderSignupLimitsReachedCounter.WithLabelValues(limit)
	}
}

func noteExtenderSignup(result string) {
	extenderSignupsCounter.WithLabelValues(result).Inc()
}

// The log line says whose extender it is, which the counter can't.
func noteExtenderSignupLimitReached(limit string, ownerNetworkId server.Id, count int) {
	extenderSignupLimitsReachedCounter.WithLabelValues(limit).Inc()
	glog.Warningf("[signup]a known extender of network %s used up the %s budget of %d sign-ups a day\n", ownerNetworkId, limit, count)
}

// NoteExtenderSignupCreated counts a new account that NetworkCreate did not
// make (CreateX402AgentNetwork), when it came through a known extender.
func NoteExtenderSignupCreated(clientSession *session.ClientSession) {
	noteExtenderSignupOf(clientSession, extenderSignupCreated)
}

// Counts the result when the sign-up came through a known extender.
func noteExtenderSignupOf(clientSession *session.ClientSession, result string) {
	rateLimitClient, err := server.NewRateLimitClient(clientSession.ClientAddress)
	if err == nil && !rateLimitClient.Excluded() && KnownExtenderAddressLoaded(rateLimitClient.Addr()) {
		noteExtenderSignup(result)
	}
}

// The owner of the known extender whose budgets a caller's sign-ups have, and
// whether it has them. A caller known only by a stored hash, and an excluded
// one, never does.
func (self *NetworkCreateSourceLimitSettings) extenderOwner(rateLimitClient *server.RateLimitClient) (ownerNetworkId server.Id, extender bool) {
	if self == nil || self.ExtenderAddressLimit <= NetworkCreateDailyLimit || rateLimitClient.Excluded() {
		return
	}
	return knownExtenderOwnerLoaded(rateLimitClient.Addr())
}

// The hash tag of the counters of the known extenders in the source network
// that holds addr.
func networkCreateExtenderNetworkTag(addr netip.Addr, settings *NetworkCreateSourceLimitSettings) string {
	return "extender_" + networkCreateSourceNetworkTag(addr, settings)
}

// The hash tag of the counters of an owner's known extenders.
func networkCreateExtenderOwnerTag(ownerNetworkId server.Id) string {
	return fmt.Sprintf("extender_owner_ncsrc_%s", ownerNetworkId)
}

// Checks one sign-up from the known extender at addr, which its address budget
// admitted, against the budgets of its owner and of its source network, and
// counts it in each when both admit it. pastOrdinary is whether an ordinary
// address would have been refused: only then it takes from the owner's. result
// is the refusal's, "" when admitted. As for an ordinary address, a source
// network budget that can't be read admits the sign-up (networkErr); an owner's
// refuses it, which leaves the address at the ordinary budget.
func checkNetworkCreateExtenderLimit(
	ctx context.Context,
	addr netip.Addr,
	ownerNetworkId server.Id,
	pastOrdinary bool,
	now time.Time,
	settings *NetworkCreateSourceLimitSettings,
) (decision networkCreateSourceDecision, result string, networkErr error) {
	if !settings.valid() {
		networkErr = fmt.Errorf("invalid source network settings")
		return
	}
	addr = addr.Unmap()
	ownerTag := networkCreateExtenderOwnerTag(ownerNetworkId)
	if pastOrdinary {
		if settings.ExtenderOwnerLimit <= 0 {
			decision.limited = networkCreateSourceBudgetLong
			_, _, _, longEnd := networkCreateSourceKeys(ownerTag, now, settings)
			decision.retryAfterSeconds = networkCreateSourceRetryAfterSeconds(now, longEnd)
			result = extenderSignupRefusedOwner
			return
		}
		ownerDecision, err := checkNetworkCreateBudget(ctx, ownerTag, now, settings, 0, settings.ExtenderOwnerLimit)
		if err != nil {
			glog.Warningf("[signup]the sign-up budget of an extender's owner could not be read; its address has the ordinary one: %s\n", err)
			decision.limited = networkCreateSourceBudgetLong
			result = extenderSignupRefusedOwner
			return
		}
		if ownerDecision.limited != "" {
			decision = ownerDecision
			result = extenderSignupRefusedOwner
			return
		}
		defer func() {
			if result != "" {
				// the source network refused it: it takes nothing from its
				// owner's budget
				returnNetworkCreateBudget(ctx, ownerTag, now, settings)
			} else if ownerDecision.longCount == int64(settings.ExtenderOwnerLimit) {
				noteExtenderSignupLimitReached(extenderSignupLimitOwner, ownerNetworkId, settings.ExtenderOwnerLimit)
			}
		}()
	}

	networkTag := networkCreateExtenderNetworkTag(addr, settings)
	decision, networkErr = checkNetworkCreateBudget(ctx, networkTag, now, settings, settings.ExtenderShortLimit, settings.ExtenderLongLimit)
	if networkErr != nil {
		return
	}
	if decision.limited != "" {
		result = extenderSignupRefusedRange
		return
	}
	if decision.longCount == int64(settings.ExtenderLongLimit) {
		noteExtenderSignupLimitReached(extenderSignupLimitRange, ownerNetworkId, settings.ExtenderLongLimit)
	}
	if !pastOrdinary {
		// counted for the network's other addresses as before, and refused by
		// nothing there
		if _, err := checkNetworkCreateBudget(ctx, networkCreateSourceNetworkTag(addr, settings), now, settings, 0, 0); err != nil {
			glog.Warningf("[signup]a sign-up through an extender is not counted for its source network: %s\n", err)
		}
	}
	return
}

// Takes one from each counter that is not at zero, and leaves its expiry.
var networkCreateBudgetReturnScript = redis.NewScript(`
for _, key in ipairs(KEYS) do
    if 0 < tonumber(redis.call('GET', key) or '0') then
        redis.call('DECR', key)
    end
end
return 0
`)

// Gives back what checkNetworkCreateBudget counted at `now` for a sign-up that a
// later budget refused. A failure leaves it counted.
func returnNetworkCreateBudget(ctx context.Context, tag string, now time.Time, settings *NetworkCreateSourceLimitSettings) {
	shortKey, _, longKey, _ := networkCreateSourceKeys(tag, now, settings)
	var err error
	server.Redis(ctx, func(r server.RedisClient) {
		err = networkCreateBudgetReturnScript.Run(ctx, r, []string{shortKey, longKey}).Err()
	})
	if err != nil {
		glog.Warningf("[signup]a refused sign-up through an extender stays counted for its owner: %s\n", err)
	}
}
