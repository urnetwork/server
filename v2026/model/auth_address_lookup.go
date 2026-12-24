package model

// The budgets of the signed-in answers about another account's email or phone.
// The sign-in routes' budget is in auth_model_attempt.go.
//
// Two signed-in routes refuse an address that another account holds, and so
// tell their caller that the address has an account:
//   - the email change (StartEmailChange) answers "Another account already
//     uses that email";
//   - adding an email or phone sign-in (AddAuth) answers that the address
//     belongs to a different user.
//
// Neither answer spent a budget. The email change checked the address before
// its request budget, and AddAuth records its budget only for a success. So
// one signed-in account could test any number of addresses, from any ip.
//
// Each address these routes name is now charged first, before anything is
// read, to two budgets of distinct addresses (spendAddressLookup):
//   - the caller's account's own budget, which bounds an account however many
//     ips it uses. It comes first, so an account over its own budget spends
//     none of its ip's budget, which everyone at the ip shares;
//   - the caller ip's lookup budget, the one sign-in attempts spend
//     (UserAuthAttempt): the same history, counted by the same keyed hash of
//     the address. One ip looks up no more addresses signed in than signed out,
//     and a person's sign-in and change of their own address spend one.
//
// A repeat of an address already counted spends nothing more, so a resent
// change costs nothing. A refused name is recorded too, so a caller that keeps
// going stays refused until it stops for a lookback. Over either budget the
// route answers a 429 with a Retry-After, whatever the address, before it
// reads who holds it.
//
// The histories hold keyed hashes of the addresses, never the addresses, and
// each ends a lookback after its last entry.

import (
	"fmt"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The budgets that each address a signed-in route names spends
// (spendAddressLookup).
type AddressLookupSettings struct {
	// The distinct emails and phones one account may name within
	// AccountLookback. Naming one more is refused, and so is every name while
	// the window holds more. Both positive.
	//
	// Default 5 per 24 hours. An account changes its email, or adds a sign-in,
	// one address at a time, so 5 leaves room for a typo or a second choice,
	// while one account learns of at most 5 addresses a day, as many as it may
	// add as sign-ins (AccountActionAddAuthDailyLimit).
	AccountLookback time.Duration
	AccountLimit    int
	// The caller ip's lookup budget, which sign-in attempts spend too
	// (userAuthAttemptSettings.lookupLookback and the rest).
	// DefaultAddressLookupSettings takes their defaults, so both routes count
	// one history the same way. All positive; the prefix lengths are 1 to 32
	// and 1 to 128.
	IpLookback     time.Duration
	IpLimit        int
	Ipv4PrefixBits int
	Ipv6PrefixBits int
	// How many times IpLimit a known extender's address is allowed, in the
	// history its sign-in attempts spend (signInExtenderBudget).
	ExtenderFanOut int
}

// Returns the production budgets, a new instance on every call.
func DefaultAddressLookupSettings() *AddressLookupSettings {
	attemptSettings := defaultUserAuthAttemptSettings()
	return &AddressLookupSettings{
		AccountLookback: 24 * time.Hour,
		AccountLimit:    5,
		IpLookback:      attemptSettings.lookupLookback,
		IpLimit:         attemptSettings.lookupLimit,
		Ipv4PrefixBits:  attemptSettings.lookupIpv4PrefixBits,
		Ipv6PrefixBits:  attemptSettings.lookupIpv6PrefixBits,
		ExtenderFanOut:  server.ExtenderLimitFanOut(),
	}
}

// The history of the addresses an account named, beside the ip lookup
// histories (server.IpRateLimitLookupSettings.KeyPrefix).
func addressLookupAccountRedisKey(userId server.Id) string {
	return fmt.Sprintf("%s{lookup_%s}.account", userAuthAttemptRedisKeyPrefix, userId)
}

// The 429 of an account that named too many different addresses. Retry-After
// is the lookback: a name stops counting that long after it was made.
func maxAccountAddressLookupsError(lookback time.Duration) error {
	return &rateLimitError{
		message: fmt.Sprintf(
			"429 This account has named too many different email addresses and phone numbers in the last %s. Please try again in %s.",
			accountActionWindowText(lookback),
			accountActionRetryText(lookback),
		),
		retryAfterSeconds: int(lookback / time.Second),
	}
}

// The 429 of the caller ip's lookup budget, worded for a limit shared by
// everyone at the caller's address and spent by sign-ins too, as
// maxUserAuthLookupsError is.
func maxIpAddressLookupsError(lookback time.Duration) error {
	return &rateLimitError{
		message: fmt.Sprintf(
			"429 Too many recent sign-ins and account changes from your network "+
				"address. This limit is scoped to the address you are connecting from "+
				"and is shared with everyone else on it, so someone else on your "+
				"network may have used it. Please try again in %s.",
			accountActionRetryText(lookback),
		),
		retryAfterSeconds: int(lookback / time.Second),
	}
}

// Charges a normalized email or phone that the signed-in account userId names
// to the account's lookup budget, then to the caller ip's. Returns the 429 of
// the budget that refused it, or nil. The fixed acceptance phone, which skips
// the attempt limits (UserAuthAttempt), skips these too. A session whose
// address cannot be read is refused, as UserAuthAttempt refuses it.
func spendAddressLookup(
	clientSession *session.ClientSession,
	userId server.Id,
	userAuth string,
	now time.Time,
	settings *AddressLookupSettings,
) error {
	if testAuthPolicyForUserAuth(&userAuth).BypassRateLimits {
		return nil
	}
	rateLimitClient, ok := userAuthRateLimitClient(clientSession)
	if !ok {
		return maxIpAddressLookupsError(settings.IpLookback)
	}
	// the keyed hash the attempt limits count the address by, never the
	// address itself
	identity := userAuthAttemptGlobalHashTag(&userAuth)

	allowed, err := server.CheckRateLimitLookup(
		clientSession.Ctx,
		addressLookupAccountRedisKey(userId),
		identity,
		now,
		server.RateLimitLookupSettings{
			Lookback: settings.AccountLookback,
			Limit:    settings.AccountLimit,
		},
	)
	server.Raise(err)
	if !allowed {
		return maxAccountAddressLookupsError(settings.AccountLookback)
	}

	_, allowed, err = checkAuthAddressLookup(
		clientSession.Ctx,
		rateLimitClient,
		signInExtenderBudget(settings.ExtenderFanOut),
		identity,
		now,
		server.IpRateLimitLookupSettings{
			KeyPrefix:      userAuthAttemptRedisKeyPrefix,
			Lookback:       settings.IpLookback,
			Limit:          settings.IpLimit,
			Ipv4PrefixBits: settings.Ipv4PrefixBits,
			Ipv6PrefixBits: settings.Ipv6PrefixBits,
		},
	)
	server.Raise(err)
	if !allowed {
		return maxIpAddressLookupsError(settings.IpLookback)
	}
	return nil
}
