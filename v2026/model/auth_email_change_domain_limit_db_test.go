package model

// The email change against the domain budget of codes
// (auth_code_domain_limit.go).
//
// The root cause: the domain budget counted the codes of verification and
// password resets, and an email change sent its two codes without reading it.
// A domain whose hour's budget a sign-up flood had spent was still sent the
// change codes of every account that asked. TestEmailChangeRefusesAFloodedDomain
// uses only what the code before the change has, besides the verification
// code limits' test clock, so it fails there.

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Sign-ups at one catch-all domain spend its hour's budget, each at an address
// and from a client network of its own, as the farm did. Then an account with
// a verified address asks to change it to an address at the domain: the
// change is refused with the domain's 429 and the wait to the end of the hour,
// and it spends none of the account's budgets, gives back the code it counted
// at the current address's domain and leaves no change waiting. The next hour
// the same change goes ahead. Before, the change was started and both of its
// codes were sent.
func TestEmailChangeRefusesAFloodedDomain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		// thirty minutes into an hour, so the flood falls in one window
		clock := &verifyCodeTestClock{now: server.NowUtc().Truncate(time.Hour).Add(30 * time.Minute)}
		ctx := clock.context(context.Background())
		sources := &verifyCodeTestSources{ctx: ctx}
		// DefaultUserAuthCodeDomainLimitSettings().DomainLimit
		const domainLimit = 60

		for i := 0; i < domainLimit; i += 1 {
			userAuth := fmt.Sprintf("signup-%d-%s@s%d.catchall.example", i, emailClaimTestId(), i)
			// each sign-up from an ipv6 /48 of its own, so no sign-up budget
			// of a source refuses one (network_create_rate_limit.go)
			signUpSession := session.Testing_CreateClientSession(ctx, nil)
			signUpSession.ClientAddress = fmt.Sprintf("[2001:db8:%x::1]:4000", 0xd000+i)
			emailClaimSignUp(t, ctx, signUpSession, userAuth, "own-password")
			if _, err := verifyCodeTestSend(sources.session(nil), userAuth, VerifyCodeNumeric, nil); err != nil {
				t.Fatalf("sign-up code %d to the domain was refused: %v", i+1, err)
			}
		}

		settings := DefaultEmailChangeSettings()
		clientSession := emailChangeTestSession(ctx)
		defer clientSession.Cancel()
		networkId, userId, currentUserAuth := emailChangeTestNetwork(t, ctx)
		currentDomain, ok := userAuthCodeDomain(currentUserAuth)
		if !ok {
			t.Fatalf("the current address %q has no domain", currentUserAuth)
		}
		currentDomainKey, _ := userAuthCodeDomainKey(currentDomain, clock.now, DefaultUserAuthCodeDomainLimitSettings())
		currentDomainCount := func() int {
			count := 0
			server.Redis(ctx, func(r server.RedisClient) {
				value, err := r.Get(ctx, currentDomainKey).Result()
				if err == redis.Nil {
					return
				}
				server.Raise(err)
				count, err = strconv.Atoi(value)
				server.Raise(err)
			})
			return count
		}
		currentDomainCountBefore := currentDomainCount()

		newUserAuth := fmt.Sprintf("changed-%s@catchall.example", emailClaimTestId())
		start, err := StartEmailChange(clientSession, settings, userId, networkId, newUserAuth)
		if err == nil {
			t.Fatalf("the change to an address at the flooded domain was started (codes to %s and %s): %+v", start.CurrentEmail, start.NewEmail, start)
		}
		verifyCodeTestRequireRefusal(t, err, 30*time.Minute, "at this domain")

		// the refusal spent nothing
		if count := countRows(ctx, `SELECT COUNT(*) FROM network_user_action_attempt WHERE user_id = $1 AND action = $2`, userId, AccountActionEmailChangeRequest); count != 0 {
			t.Fatalf("the refused change spent %d of the account's requests", count)
		}
		for _, address := range []string{currentUserAuth, newUserAuth} {
			if count := CountAccountActionAttempts(ctx, userAuthCodeSendBudgetId(address), AccountActionEmailChangeCodeSend, server.NowUtc().Add(-time.Hour), 10); count != 0 {
				t.Fatalf("the refused change spent %d of the code budget of %s", count, address)
			}
		}
		if count := currentDomainCount(); count != currentDomainCountBefore {
			t.Fatalf("the refused change left %d codes counted at the current address's domain, want %d", count, currentDomainCountBefore)
		}
		if state := GetEmailChange(ctx, userId, networkId); state != nil {
			t.Fatalf("a refused change waits: %+v", state)
		}

		clock.advance(time.Hour)
		start, err = StartEmailChange(clientSession, settings, userId, networkId, newUserAuth)
		if err != nil || start.NewEmail != newUserAuth || start.CurrentEmail != currentUserAuth {
			t.Fatalf("the next hour's change: %+v %v", start, err)
		}
	})
}
