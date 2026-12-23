// The limits on sign-in and sign-up attempts (UserAuthAttempt), counted in
// Redis.
//
// An attempt that names an email or phone (a user auth) is counted three ways:
//   - per account per caller subnet bucket: AttemptFailedCountThreshold in
//     AttemptLookback;
//   - per account from anywhere: AttemptFailedCountThreshold2 in
//     AttemptLookback2;
//   - per caller ip, across every address it names: the lookup budget. Each of
//     the routes that take a user auth answers, or lets the caller tell,
//     whether that address has an account (/auth/login names its sign-in
//     methods; /auth/verify-send and /auth/password-reset refuse an unknown
//     address). The per-account counts cannot bound that: looking up many
//     different addresses is one attempt per address. So every attempt with
//     a user auth is also charged to the caller ip's budget of distinct
//     addresses, which is what bounds bulk lookups from one ip. The signed-in
//     routes that can tell the same, the email change and adding a sign-in,
//     spend this budget too (auth_address_lookup.go).
//
// An attempt with no user auth (an SSO, wallet or seed phrase sign-in or
// sign-up, a password set) names no address to look up, and is counted per
// caller subnet bucket alone.
//
// A known extender carries many people's sign-ins from one address, so the
// budgets kept for an address alone, the lookup budget and that of the attempts
// with no user auth, are server.ExtenderLimitFanOut times as high for it
// (authExtenderBudget). An account's limits are the same from every address. An
// attempt that creates an account (userAuthCreateAttempt) has budgets of the
// same size everywhere; at a known extender's address sign-ins don't spend them.
package model

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// maxUserAuthAttemptsError reports the auth-attempt limit to the client.
//
// 429, not the 503 this used to return. A rate limit is client-attributable:
// the request was refused because of who sent it and how often, not because the
// service is broken. A 5xx tells every well-behaved client and SDK to retry,
// and every retry records another attempt (see server.CheckIpRateLimitAttempt), so the
// status itself made the condition worse and did so self-reinforcingly.
//
// The wording depends on which budget was spent, because the two are not the
// same event. With no user auth -- SSO signup, wallet signup, AuthPasswordSet
// -- userAuthAttemptRedisKeys builds a key with no identity component, so the
// budget is shared by everyone at the client address and the refused user may
// have done nothing at all. With a user auth the budget is that account's.
// Support cannot tell a wrongly-refused stranger from abuse if both are handed
// the same sentence, which is why the old single message ("User auth attempts
// exceeded limits.") is gone.
//
// Retry-After is the address lookback rather than the global one. Both windows
// feed this refusal, but the address window is the binding constraint in
// practice (5 attempts / 5 minutes against 300 / 30 minutes), and advising the
// longer wait would hold back a legitimate caller six times longer than needed.
// A caller that retries on the hint and is still over budget simply gets
// another 429 carrying a fresh hint.
func maxUserAuthAttemptsError(userAuth *string) error {
	retryAfterSeconds := int(AttemptLookback / time.Second)
	if userAuth == nil {
		return &rateLimitError{
			message: fmt.Sprintf(
				"429 Too many recent sign-in or account-creation attempts from your "+
					"network address. This limit is scoped to the address you are "+
					"connecting from and is shared with everyone else on it, so someone "+
					"else on your network may have used it. Please try again in %d minutes.",
				int(AttemptLookback/time.Minute),
			),
			retryAfterSeconds: retryAfterSeconds,
		}
	}
	return &rateLimitError{
		message: fmt.Sprintf(
			"429 Too many recent sign-in attempts for this account from your network "+
				"address. Please try again in %d minutes.",
			int(AttemptLookback/time.Minute),
		),
		retryAfterSeconds: retryAfterSeconds,
	}
}

// Reports the caller ip's lookup budget to the client: the same 429 and
// Retry-After as maxUserAuthAttemptsError, worded for a limit shared by
// everyone at the caller's address, since the refused user may have looked up
// only their own. Retry-After is the budget's lookback: a lookup stops
// counting that long after it was made.
func maxUserAuthLookupsError(lookback time.Duration) error {
	return &rateLimitError{
		message: fmt.Sprintf(
			"429 Too many recent sign-in attempts from your network address. This "+
				"limit is scoped to the address you are connecting from and is shared "+
				"with everyone else on it, so someone else on your network may have "+
				"used it. Please try again in %d minutes.",
			int(lookback/time.Minute),
		),
		retryAfterSeconds: int(lookback / time.Second),
	}
}

const AttemptLookback = 5 * time.Minute
const AttemptFailedCountThreshold = 5
const AttemptLookback2 = 30 * time.Minute
const AttemptFailedCountThreshold2 = 300

const userAuthAttemptRedisKeyPrefix = "auth_attempt."

type userAuthAttemptSettings struct {
	addressLookback time.Duration
	addressLimit    int
	globalLookback  time.Duration
	globalLimit     int

	// The caller ip's lookup budget (server.IpRateLimitLookupSettings): the
	// distinct emails and phones one ip may name in attempts within
	// lookupLookback. Every attempt with a user auth is charged to it, by the
	// address it names, so a person's lookup, password and code for their
	// own address spend one. A success does not give it back. All four are
	// positive.
	//
	// Default 20 addresses per 5 minutes, chosen from Main on 2026-12-12 at
	// the subnet buckets Main keeps (/29 and /56, coarser than the budget's
	// own /32 and /64): an address bucket that is not our own
	// infrastructure had at most 16 accounts connecting in 5 minutes (p99.9
	// 13), and at most 90 connected at once; admitted sign-ups per bucket in
	// 5 minutes reached p99.9 5. Sign-ins are rarer than connections, so 20
	// leaves room for a carrier NAT or an office, while one ip that looked up
	// 51 addresses in 90 s is held to 20 in each 5 minutes.
	lookupLookback time.Duration
	lookupLimit    int
	// 32 counts each IPv4 address on its own; 64 each IPv6 /64, the network
	// one IPv6 host chooses its addresses from.
	lookupIpv4PrefixBits int
	lookupIpv6PrefixBits int

	// What a known extender's address is allowed in place of the budgets of an
	// address alone (lookupLimit, and addressLimit for an attempt with no user
	// auth). The zero value allows it the same as any other.
	extenderBudget authExtenderBudget
}

// Returns the production attempt limits, a new instance on every call.
func defaultUserAuthAttemptSettings() userAuthAttemptSettings {
	return userAuthAttemptSettings{
		addressLookback:      AttemptLookback,
		addressLimit:         AttemptFailedCountThreshold,
		globalLookback:       AttemptLookback2,
		globalLimit:          AttemptFailedCountThreshold2,
		lookupLookback:       5 * time.Minute,
		lookupLimit:          20,
		lookupIpv4PrefixBits: 32,
		lookupIpv6PrefixBits: 64,
		extenderBudget:       signInExtenderBudget(server.ExtenderLimitFanOut()),
	}
}

// Whether an account created at a known extender's address has the fan-out too
// (createExtenderBudget). Off: it has as many attempts as at any other address.
const authExtenderCreateFansOut = false

// The budget of a known extender's address (KnownExtenderAddressLoaded), beside
// an address's ordinary one. The zero value is no such budget: the address is
// limited as any other.
//
// What such a caller spends is counted twice. The extender's budget, in a
// history of its own, decides. The ordinary history is kept as for any caller
// and decides nothing meanwhile: an address that stops being a known extender's
// is held to the ordinary budget at once, with what it spent in the running
// window. The known extenders of one caller network share the histories that
// are kept by caller network.
type authExtenderBudget struct {
	// put after the prefix of the ordinary history's name
	keyPrefix string
	// how many times the ordinary budget; zero for none
	factor int
}

// A known extender's budget for signing in and for codes, fanOut times an
// address's. None when there is no fan-out.
func signInExtenderBudget(fanOut int) authExtenderBudget {
	if fanOut <= 1 {
		return authExtenderBudget{}
	}
	return authExtenderBudget{keyPrefix: "extender.", factor: fanOut}
}

// A known extender's budget for creating accounts: as large as an address's,
// unless authExtenderCreateFansOut, but spent by nothing else. In the ordinary
// history, which sign-ins spend too, the many sign-ins of an extender would leave
// it none.
func createExtenderBudget(fanOut int) authExtenderBudget {
	if fanOut <= 1 {
		return authExtenderBudget{}
	}
	factor := 1
	if authExtenderCreateFansOut {
		factor = fanOut
	}
	return authExtenderBudget{keyPrefix: "extender_create.", factor: factor}
}

// Whether the budget is the caller's. A caller known only by a stored hash, and
// an excluded one, which has no budget, are never an extender's.
func (self authExtenderBudget) applies(rateLimitClient *server.RateLimitClient) bool {
	return 0 < self.factor && !rateLimitClient.Excluded() && KnownExtenderAddressLoaded(rateLimitClient.Addr())
}

// Charges a lookup of identity to the caller ip's budget (settings), and to
// extenderBudget where that is the caller's. Returns the history that decided
// and whether the lookup is within it.
func checkAuthAddressLookup(
	ctx context.Context,
	rateLimitClient *server.RateLimitClient,
	extenderBudget authExtenderBudget,
	identity string,
	now time.Time,
	settings server.IpRateLimitLookupSettings,
) (redisKey string, allowed bool, returnErr error) {
	redisKey, allowed, returnErr = server.CheckIpRateLimitLookup(ctx, rateLimitClient, identity, now, settings)
	if returnErr != nil || !extenderBudget.applies(rateLimitClient) {
		return
	}
	settings.KeyPrefix += extenderBudget.keyPrefix
	settings.Limit *= extenderBudget.factor
	return server.CheckIpRateLimitLookup(ctx, rateLimitClient, identity, now, settings)
}

// UserAuthAttemptId is an opaque handle to the Redis histories changed by an
// authentication attempt, and, for an attempt that was not allowed, to why. It
// deliberately contains no raw user auth value.
type UserAuthAttemptId struct {
	addressRedisKey string
	globalRedisKey  string
	// the history of a known extender's attempts with no user auth, beside
	// addressRedisKey; empty otherwise
	extenderRedisKey string
	// the caller ip's lookup history, which a success never clears
	lookupRedisKey string
	// the refusal of an attempt the lookup budget refused; nil otherwise
	lookupRefusal error
}

// The 429 for an attempt UserAuthAttempt did not allow: the caller ip's lookup
// budget's when that refused it, else the attempt limits'.
func (self UserAuthAttemptId) refusal(userAuth *string) error {
	if self.lookupRefusal != nil {
		return self.lookupRefusal
	}
	return maxUserAuthAttemptsError(userAuth)
}

func userAuthAttemptRedisKeys(
	userAuth *string,
	clientAddressHashHex string,
) (addressRedisKey string, globalRedisKey string) {
	return server.IpRateLimitAttemptRedisKeys(
		userAuthAttemptRedisKeyPrefix,
		userAuthAttemptGlobalHashTag(userAuth),
		clientAddressHashHex,
	)
}

func userAuthAttemptGlobalHashTag(userAuth *string) string {
	if userAuth == nil {
		return ""
	}

	// User auths are PII. HMAC gives us a stable cluster-distribution key
	// without putting an email address or phone number in Redis keyspace.
	mac := hmac.New(sha256.New, passwordPepper())
	_, err := mac.Write([]byte("auth-attempt-user\x00"))
	server.Raise(err)
	_, err = mac.Write([]byte(*userAuth))
	server.Raise(err)
	userAuthHashHex := hex.EncodeToString(mac.Sum(nil))
	return "user_" + userAuthHashHex
}

func UserAuthAttempt(
	userAuth *string,
	clientSession *session.ClientSession,
) (userAuthAttemptId UserAuthAttemptId, allow bool) {
	return userAuthAttempt(userAuth, clientSession, defaultUserAuthAttemptSettings())
}

// UserAuthAttempt for an attempt that creates an account
// (createExtenderBudget).
func userAuthCreateAttempt(
	userAuth *string,
	clientSession *session.ClientSession,
) (userAuthAttemptId UserAuthAttemptId, allow bool) {
	settings := defaultUserAuthAttemptSettings()
	settings.extenderBudget = createExtenderBudget(server.ExtenderLimitFanOut())
	return userAuthAttempt(userAuth, clientSession, settings)
}

func userAuthAttempt(
	userAuth *string,
	clientSession *session.ClientSession,
	settings userAuthAttemptSettings,
) (userAuthAttemptId UserAuthAttemptId, allow bool) {
	// The fixed acceptance phone is intentionally exercised repeatedly in
	// immediate reruns. Its tests.yml policy requires both the exact normalized
	// phone and a configured fixture password, so only that phone skips
	// histories; every email and identity-less SSO, wallet, and reset-code
	// attempt retains normal limits.
	if userAuth != nil && testAuthPolicyForUserAuth(userAuth).BypassRateLimits {
		return UserAuthAttemptId{}, true
	}
	return userAuthAttemptAt(
		userAuth,
		clientSession,
		server.NowUtc(),
		settings,
	)
}

func userAuthAttemptAt(
	userAuth *string,
	clientSession *session.ClientSession,
	now time.Time,
	settings userAuthAttemptSettings,
) (userAuthAttemptId UserAuthAttemptId, allow bool) {
	if settings.addressLookback < time.Millisecond || settings.addressLimit <= 0 ||
		settings.globalLookback < time.Millisecond || settings.globalLimit <= 0 ||
		settings.lookupLookback < time.Millisecond || settings.lookupLimit <= 0 ||
		settings.lookupIpv4PrefixBits <= 0 || 32 < settings.lookupIpv4PrefixBits ||
		settings.lookupIpv6PrefixBits <= 0 || 128 < settings.lookupIpv6PrefixBits {
		panic("invalid user auth attempt settings")
	}

	rateLimitClient, ok := userAuthRateLimitClient(clientSession)
	if !ok {
		return
	}
	return userAuthAttemptAtForClient(
		userAuth,
		clientSession,
		now,
		settings,
		rateLimitClient,
	)
}

// The caller as the ip limits count it: its address, or, for a deferred session
// that kept only the hash of its bucket, that hash. False for a session with
// neither, which the limits refuse.
func userAuthRateLimitClient(clientSession *session.ClientSession) (*server.RateLimitClient, bool) {
	rateLimitClient, err := server.NewRateLimitClient(clientSession.ClientAddress)
	if err == nil {
		return rateLimitClient, true
	}
	// Deferred sessions can carry only a persisted hash. They cannot be
	// newly classified, but retain their original address budget.
	clientAddressHash, _, err := clientSession.ClientAddressHashPort()
	if err != nil {
		return nil, false
	}
	return server.NewStoredRateLimitClient(clientAddressHash), true
}

func userAuthAttemptAtForClient(
	userAuth *string,
	clientSession *session.ClientSession,
	now time.Time,
	settings userAuthAttemptSettings,
	rateLimitClient *server.RateLimitClient,
) (userAuthAttemptId UserAuthAttemptId, allow bool) {
	globalHashTag := userAuthAttemptGlobalHashTag(userAuth)

	// The caller ip's lookup budget comes first, counted by the account's
	// keyed hash, never the address itself. An attempt it refuses goes no
	// further, so it spends none of the account's own histories.
	lookupRedisKey := ""
	if globalHashTag != "" {
		var lookupAllowed bool
		var err error
		lookupRedisKey, lookupAllowed, err = checkAuthAddressLookup(
			clientSession.Ctx,
			rateLimitClient,
			settings.extenderBudget,
			globalHashTag,
			now,
			server.IpRateLimitLookupSettings{
				KeyPrefix:      userAuthAttemptRedisKeyPrefix,
				Lookback:       settings.lookupLookback,
				Limit:          settings.lookupLimit,
				Ipv4PrefixBits: settings.lookupIpv4PrefixBits,
				Ipv6PrefixBits: settings.lookupIpv6PrefixBits,
			},
		)
		server.Raise(err)
		if !lookupAllowed {
			return UserAuthAttemptId{
				lookupRedisKey: lookupRedisKey,
				lookupRefusal:  maxUserAuthLookupsError(settings.lookupLookback),
			}, false
		}
	}

	attemptSettings := server.IpRateLimitAttemptSettings{
		KeyPrefix:       userAuthAttemptRedisKeyPrefix,
		AddressLookback: settings.addressLookback,
		AddressLimit:    settings.addressLimit,
		GlobalLookback:  settings.globalLookback,
		GlobalLimit:     settings.globalLimit,
	}
	attemptId, allow, err := server.CheckIpRateLimitAttempt(
		clientSession.Ctx,
		rateLimitClient,
		globalHashTag,
		now,
		attemptSettings,
	)
	server.Raise(err)
	userAuthAttemptId = UserAuthAttemptId{
		addressRedisKey: attemptId.AddressRedisKey,
		globalRedisKey:  attemptId.GlobalRedisKey,
		lookupRedisKey:  lookupRedisKey,
	}
	// With a user auth the address history is the account's at this address,
	// and an account's limits are the same everywhere.
	if globalHashTag == "" && settings.extenderBudget.applies(rateLimitClient) {
		attemptSettings.KeyPrefix += settings.extenderBudget.keyPrefix
		attemptSettings.AddressLimit *= settings.extenderBudget.factor
		attemptId, allow, err = server.CheckIpRateLimitAttempt(
			clientSession.Ctx,
			rateLimitClient,
			globalHashTag,
			now,
			attemptSettings,
		)
		server.Raise(err)
		userAuthAttemptId.extenderRedisKey = attemptId.AddressRedisKey
	}
	return userAuthAttemptId, allow
}

// Clears the account's histories after a successful sign-in. The caller ip's
// lookup history stays: a success must not give back the budget, or one
// account's sign-in would reset the budget of every lookup made before it.
func SetUserAuthAttemptSuccess(
	ctx context.Context,
	userAuthAttemptId UserAuthAttemptId,
	success bool,
) {
	if !success {
		return
	}
	server.Raise(server.ClearIpRateLimitAttempt(
		ctx,
		server.IpRateLimitAttemptId{
			AddressRedisKey: userAuthAttemptId.addressRedisKey,
			GlobalRedisKey:  userAuthAttemptId.globalRedisKey,
		},
	))
	server.Raise(server.ClearIpRateLimitAttempt(
		ctx,
		server.IpRateLimitAttemptId{
			AddressRedisKey: userAuthAttemptId.extenderRedisKey,
		},
	))
}

// Clears the histories of `userAuths`, every email and phone one account signs
// in with, at the caller's address and from anywhere, after a password reset
// that proved the account's address (AuthPasswordSet): the failed sign-ins and
// the reset sends before it no longer count, as they would not after a
// successful sign-in. Before this a person who reached the limit, reset the
// password and signed in at once was refused again for the limit's lookback
// (support inbox 10236). The caller ip's lookup budget stays, as after a
// sign-in. The password has changed by then, so a store that cannot clear is
// logged and the reset still succeeds.
func setUserAuthAttemptsResetSuccess(
	clientSession *session.ClientSession,
	userAuths []string,
) {
	rateLimitClient, ok := userAuthRateLimitClient(clientSession)
	if !ok {
		return
	}
	for _, userAuth := range userAuths {
		addressRedisKey, globalRedisKey := userAuthAttemptRedisKeys(&userAuth, rateLimitClient.IpHashHex())
		if rateLimitClient.Excluded() {
			// as CheckIpRateLimitAttempt: an excluded caller has no address history
			addressRedisKey = ""
		}
		err := server.ClearIpRateLimitAttempt(
			clientSession.Ctx,
			server.IpRateLimitAttemptId{
				AddressRedisKey: addressRedisKey,
				GlobalRedisKey:  globalRedisKey,
			},
		)
		if err != nil {
			glog.Infof("[auth]password set: attempt histories not cleared: %s\n", err)
		}
	}
}
