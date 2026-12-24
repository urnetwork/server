package model

import (
	"context"
	"net/netip"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

const NetworkCreateDailyLimit = 5
const NetworkCreateDailyWindow = 24 * time.Hour

// maxNetworkCreateAttemptsError reports the account-creation limit.
//
// The message used to read "You have reached the maximum number of account
// creations for today", which is false for almost everyone who sees it: the
// budget is keyed on the caller's network address (bucketed by subnet, see
// server.ClientIpHashForAddr), not on the person, so the usual recipient has
// created no accounts at all and is being refused for what others sharing the
// address did. Saying so plainly is what lets support tell a wrongly-refused
// user on a shared connection apart from actual abuse, instead of both being
// handed the same accusation.
//
// retryAfterSeconds is the real remaining time on the window: the oldest
// attempt still counted expires then, freeing exactly one slot.
func maxNetworkCreateAttemptsError(retryAfterSeconds int) error {
	return &rateLimitError{
		message: "429 Too many accounts have been created recently from your network " +
			"address. This limit is scoped to the address you are connecting from " +
			"and is shared with everyone else on it, so this may not be your own " +
			"activity. Please try again later or from a different connection.",
		retryAfterSeconds: retryAfterSeconds,
	}
}

// CheckNetworkCreateRateLimit checks a seed-phrase sign-up against the budgets
// of its source, records it in each, and returns a 429 error over any. Must be
// called BEFORE the network is actually created.
//
// The budgets, in order (network_create_source_limit.go):
//   - the address budget, NetworkCreateDailyLimit per address bucket per
//     rolling NetworkCreateDailyWindow, in PostgreSQL;
//   - the source network budget, DefaultNetworkCreateSourceLimitSettings, in
//     Redis, for a sign-up the address budget admitted.
//
// A sign-up refused by either is recorded in neither: the source network budget
// counts only admitted sign-ups, and its refusal removes the attempt the
// address budget recorded. So a person retrying a refusal does not extend it,
// and repeated attempts from one address bucket the address budget refuses never
// spend its source network's budget.
//
// An email or phone sign-up with a password spends the same budgets
// (CheckPasswordNetworkCreateRateLimit), and so does a wallet sign-up
// (CheckWalletNetworkCreateRateLimit). A known extender's address has higher
// ones (network_create_extender_limit.go).
func CheckNetworkCreateRateLimit(
	ctx context.Context,
	session *session.ClientSession,
) error {
	return checkNetworkCreateRateLimit(ctx, session, server.NowUtc(), DefaultNetworkCreateSourceLimitSettings(), networkCreateSignupSeedphrase)
}

// CheckPasswordNetworkCreateRateLimit checks an email or phone sign-up with a
// password against the budgets of its source, as CheckNetworkCreateRateLimit
// checks a seed-phrase sign-up, and records it in each (owner, 2026-12-08:
// "per-source limits for email"). Must be called BEFORE the network is
// actually created.
//
// A sign-up farm made about 9,000 accounts an hour at throwaway email domains
// from a residential proxy pool, past every budget but the per-address auth
// attempt limit, which a new email address escapes. The budgets are the
// seed-phrase sign-up's, shared with it: a source's email, phone and
// seed-phrase sign-ups count together in its address budget and its source
// network budget. An excluded infrastructure address and a tests.yml acceptance
// source are admitted, as for a seed-phrase sign-up. A password sign-up is not
// counted in the seed-phrase sign-up metrics.
func CheckPasswordNetworkCreateRateLimit(
	ctx context.Context,
	session *session.ClientSession,
) error {
	return checkNetworkCreateRateLimit(ctx, session, server.NowUtc(), DefaultNetworkCreateSourceLimitSettings(), networkCreateSignupPassword)
}

// CheckWalletNetworkCreateRateLimit checks a wallet sign-up against the
// budgets of its source, as CheckNetworkCreateRateLimit checks a seed-phrase
// sign-up, and records it in each. Must be called BEFORE the network is
// actually created, and after the wallet's challenge is proven, so that a
// signature mistake spends no budget.
//
// A wallet sign-up needs only a new key pair to sign its challenge, so, as for
// a seed-phrase sign-up, the caller's address is all it says about who makes
// it. Wallet sign-ups met only the auth attempt limit, whose history a
// successful sign-up clears, so a sign-up farm made free accounts through them
// without limit, with a new wallet each. The budgets are the seed-phrase
// sign-up's, shared with it and with password sign-ups: a source's sign-ups of
// every kind count together in its address budget and its source network
// budget. An excluded infrastructure address and a tests.yml acceptance source
// are admitted, as for a seed-phrase sign-up. A wallet sign-up is not counted
// in the seed-phrase sign-up metrics.
func CheckWalletNetworkCreateRateLimit(
	ctx context.Context,
	session *session.ClientSession,
) error {
	return checkNetworkCreateRateLimit(ctx, session, server.NowUtc(), DefaultNetworkCreateSourceLimitSettings(), networkCreateSignupWallet)
}

// The kinds of sign-up the source budgets count, as their log lines name them.
const (
	networkCreateSignupSeedphrase = "seed-phrase"
	networkCreateSignupPassword   = "password"
	networkCreateSignupWallet     = "wallet"
)

// CheckNetworkCreateRateLimit with the source network budget's clock and
// settings, for a sign-up of kind signupKind (networkCreateSignup*). Only a
// seed-phrase sign-up is counted in the seed-phrase sign-up metrics.
func checkNetworkCreateRateLimit(
	ctx context.Context,
	session *session.ClientSession,
	now time.Time,
	sourceSettings *NetworkCreateSourceLimitSettings,
	signupKind string,
) error {
	seedphrase := signupKind == networkCreateSignupSeedphrase
	noteAdmission := func(outcome seedphraseSignupOutcome, family string) {
		if seedphrase {
			noteSeedphraseSignupAdmission(outcome, family)
		}
	}
	observeSource := func(scope string, family string, count int64) {
		if seedphrase {
			observeSeedphraseSignupSource(scope, family, count)
		}
	}
	rateLimitClient, err := server.NewRateLimitClient(session.ClientAddress)
	if err != nil {
		// Deferred sessions can carry only the persisted privacy-preserving
		// address hash. They cannot be newly classified, but retain their
		// original budget ownership.
		clientAddressHash, _, err := session.ClientAddressHashPort()
		if err != nil {
			// Can't determine client address — allow.
			noteAdmission(seedphraseSignupUnscoped, seedphraseSignupFamily(netip.Addr{}))
			return nil
		}
		rateLimitClient = server.NewStoredRateLimitClient(clientAddressHash)
	} else if testSeedphraseRateLimitBypassForAddr(rateLimitClient.Addr()) {
		noteAdmission(seedphraseSignupUnscoped, seedphraseSignupFamily(rateLimitClient.Addr()))
		return nil
	}
	addr := rateLimitClient.Addr()
	family := seedphraseSignupFamily(addr)
	if rateLimitClient.Excluded() {
		noteAdmission(seedphraseSignupUnscoped, family)
		return nil
	}
	addressLimit := NetworkCreateDailyLimit
	extenderOwnerNetworkId, extender := sourceSettings.extenderOwner(rateLimitClient)
	if extender {
		addressLimit = sourceSettings.ExtenderAddressLimit
	}
	result := server.CheckNetworkCreateIpRateLimit(
		ctx,
		rateLimitClient,
		addressLimit,
		NetworkCreateDailyWindow,
	)

	if result.Count >= addressLimit {
		// clamp: a clock skew or a just-expired row must never produce a
		// nonsensical hint, and the wait can never exceed the window itself
		if result.RetryAfterSeconds < 1 {
			result.RetryAfterSeconds = 1
		}
		if maxSeconds := int(NetworkCreateDailyWindow / time.Second); maxSeconds < result.RetryAfterSeconds {
			result.RetryAfterSeconds = maxSeconds
		}
		noteAdmission(seedphraseSignupLimitedAddress, family)
		if extender {
			noteExtenderSignup(extenderSignupRefusedAddress)
		}
		return maxNetworkCreateAttemptsError(result.RetryAfterSeconds)
	}

	if !addr.IsValid() {
		// a stored address hash names no network to count in
		observeSource(seedphraseSignupScopeAddress, family, int64(result.Count)+1)
		noteAdmission(seedphraseSignupAddressOnly, family)
		return nil
	}

	var decision networkCreateSourceDecision
	extenderResult := ""
	if extender {
		decision, extenderResult, err = checkNetworkCreateExtenderLimit(
			ctx,
			addr,
			extenderOwnerNetworkId,
			NetworkCreateDailyLimit <= result.Count,
			now,
			sourceSettings,
		)
		if extenderResult == "" && result.Count+1 == addressLimit {
			noteExtenderSignupLimitReached(extenderSignupLimitAddress, extenderOwnerNetworkId, addressLimit)
		}
	} else {
		decision, err = checkNetworkCreateSourceLimit(ctx, addr, now, sourceSettings)
	}
	if err != nil {
		glog.Warningf("[signup]%s source network budget not counted; the sign-up goes ahead: %s\n", signupKind, err)
		observeSource(seedphraseSignupScopeAddress, family, int64(result.Count)+1)
		noteAdmission(seedphraseSignupUnavailable, family)
		return nil
	}
	if decision.limited != "" {
		// the address budget recorded this attempt; a refused attempt must not
		// spend it. When the removal fails, the attempt stays counted in the
		// address budget and the refusal still stands.
		server.HandleError(func() {
			server.RemoveNetworkCreateIpRateLimitAttempt(ctx, result.AttemptId)
		}, func(err error) {
			glog.Warningf("[signup]a %s sign-up refused by its source network stays counted in its address budget: %s\n", signupKind, err)
		})
		if extender {
			noteExtenderSignup(extenderResult)
		}
		if extenderResult == extenderSignupRefusedOwner {
			// the address is at the ordinary address budget
			noteAdmission(seedphraseSignupLimitedAddress, family)
			return maxNetworkCreateAttemptsError(decision.retryAfterSeconds)
		}
		if decision.limited == networkCreateSourceBudgetShort {
			noteAdmission(seedphraseSignupLimitedNetworkShort, family)
		} else {
			noteAdmission(seedphraseSignupLimitedNetworkLong, family)
		}
		return maxNetworkCreateSourceAttemptsError(decision.retryAfterSeconds)
	}

	observeSource(seedphraseSignupScopeAddress, family, int64(result.Count)+1)
	observeSource(seedphraseSignupScopeNetworkShort, family, decision.shortCount)
	observeSource(seedphraseSignupScopeNetworkLong, family, decision.longCount)
	// the autonomous system is counted for the seed-phrase histogram only
	if seedphrase && time.Millisecond <= sourceSettings.AsnWindow {
		if asn := server.GetIpAsn(addr); asn != nil {
			asnCount, err := countNetworkCreateSourceAsn(ctx, asn.Number, now, sourceSettings)
			if err == nil {
				observeSource(seedphraseSignupScopeAsn, family, asnCount)
			} else if glog.V(1) {
				glog.Infof("[signup]seed-phrase sign-up not counted for its autonomous system: %s\n", err)
			}
		}
	}
	noteAdmission(seedphraseSignupAllowed, family)
	return nil
}

// Attempts are kept as long as the window that counts them
// (NetworkCreateDailyWindow), which reads none older (owner, 2026-12-10: a rate
// limit keeps an address hash no longer than its window needs). The hourly
// sweep removes them, so an attempt is kept at most 25 hours; it was 49.
const NetworkCreateAttemptRetention = NetworkCreateDailyWindow

var networkCreateAttemptRetention = newTimeOrderedRetention(
	RetentionTableNetworkCreateAttempt,
	"network_create_attempt_id",
	"create_time",
)

// RemoveExpiredNetworkCreateAttempts removes the attempts older than minTime,
// oldest first, in bounded batches for at most retentionRunBudget.
func RemoveExpiredNetworkCreateAttempts(ctx context.Context, minTime time.Time) (removedCount int64) {
	removedCount, _ = networkCreateAttemptRetention.RemoveBefore(ctx, minTime, retentionBatchSize, time.Now().Add(retentionRunBudget))
	return
}
