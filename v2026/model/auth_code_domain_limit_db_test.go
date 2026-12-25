package model

// The domain budget of verification and password reset codes
// (auth_code_domain_limit.go) against the database and Redis.
//
// The root cause of the 2026-12-08 SES probation: nothing bounded the codes
// sent to the addresses of one domain. A sign-up farm made thousands of
// password sign-ups an hour at subdomains and addresses of a few catch-all
// domains, and each new address was within its own budget
// (auth_code_send_limit.go), so every sign-up and resend sent a code.
// TestAuthVerifyCreateCodeRefusesDomainFlood goes through what the routes call
// and uses only what the code before the budget has, besides the verification
// code limits' test clock, so it fails there.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A flood of sign-ups at one catch-all domain, each at an address of its own
// and asking from a client network of its own, as the farm did. The codes are
// sent until the domain has had its hour's budget, 60; the next address at the
// domain is refused with a 429 that names the domain and the wait to the end of
// the hour, the refusal spends none of that address's own budget, and a
// password reset code to a verified address at the domain is refused too.
// Another domain is unaffected, and the next hour the domain is sent codes
// again. Before, every code was sent.
func TestAuthVerifyCreateCodeRefusesDomainFlood(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		// thirty minutes into an hour, so the flood falls in one window
		clock := &verifyCodeTestClock{now: server.NowUtc().Truncate(time.Hour).Add(30 * time.Minute)}
		ctx := clock.context(context.Background())
		sources := &verifyCodeTestSources{ctx: ctx}
		// DefaultUserAuthCodeDomainLimitSettings().DomainLimit
		const domainLimit = 60
		const refusedText = "at this domain"

		floodAddress := func(i int) string {
			return fmt.Sprintf("signup-%d-%s@s%d.catchall.example", i, emailClaimTestId(), i)
		}
		// each sign-up from an ipv6 /48 of its own, so the sign-up budgets of
		// a source (network_create_rate_limit.go) never refuse one: the budget
		// under test is the domain's
		signUpSession := func(i int) *session.ClientSession {
			clientSession := session.Testing_CreateClientSession(ctx, nil)
			clientSession.ClientAddress = fmt.Sprintf("[2001:db8:%x::1]:4000", 0xd000+i)
			return clientSession
		}

		firstAddress := ""
		firstCode := ""
		for i := 0; i < domainLimit; i += 1 {
			userAuth := floodAddress(i)
			emailClaimSignUp(t, ctx, signUpSession(i), userAuth, "own-password")
			code, err := verifyCodeTestSend(sources.session(nil), userAuth, VerifyCodeNumeric, nil)
			if err != nil {
				t.Fatalf("code %d to the domain was refused: %v", i+1, err)
			}
			if i == 0 {
				firstAddress = userAuth
				firstCode = code
			}
		}
		// the first address verifies, so it may ask for a password reset code
		if result := emailClaimVerify(t, sources.session(nil), firstAddress, firstCode); result.Network == nil {
			t.Fatalf("the first address did not verify: %+v", result.Error)
		}

		flooded := floodAddress(domainLimit)
		emailClaimSignUp(t, ctx, signUpSession(domainLimit), flooded, "own-password")
		_, err := verifyCodeTestSend(sources.session(nil), flooded, VerifyCodeNumeric, nil)
		verifyCodeTestRequireRefusal(t, err, 30*time.Minute, refusedText)
		if count := CountAccountActionAttempts(ctx, userAuthCodeSendBudgetId(flooded), AccountActionVerifyCodeSend, server.NowUtc().Add(-time.Hour), 10); count != 0 {
			t.Fatalf("the refused code spent %d of the address's own budget", count)
		}

		_, err = AuthPasswordResetCreateCode(AuthPasswordResetCreateCodeArgs{UserAuth: firstAddress}, sources.session(nil))
		verifyCodeTestRequireRefusal(t, err, 30*time.Minute, refusedText)

		other := fmt.Sprintf("signup-%s@other.example", emailClaimTestId())
		emailClaimSignUp(t, ctx, signUpSession(domainLimit+1), other, "own-password")
		if _, err := verifyCodeTestSend(sources.session(nil), other, VerifyCodeNumeric, nil); err != nil {
			t.Fatalf("a code to another domain was refused: %v", err)
		}

		clock.advance(time.Hour)
		if _, err := verifyCodeTestSend(sources.session(nil), flooded, VerifyCodeNumeric, nil); err != nil {
			t.Fatalf("the next hour's code to the domain was refused: %v", err)
		}
	})
}

// The budget's counting in Redis: per registrable domain and fixed window,
// with the provider limit for a provider's domain, a refusal that counts
// nothing, and no budget for a non-positive limit.
func TestUserAuthCodeDomainBudgetCounts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := &UserAuthCodeDomainLimitSettings{
			Window:              time.Hour,
			DomainLimit:         2,
			ProviderDomainLimit: 3,
			ProviderDomains:     []string{"provider.example"},
		}
		now := server.NowUtc().Truncate(time.Hour).Add(45 * time.Minute)
		spend := func(userAuth string, at time.Time) error {
			return spendUserAuthCodeDomainBudget(ctx, userAuth, at, settings)
		}
		requireRefused := func(err error) {
			t.Helper()
			verifyCodeTestRequireRefusal(t, err, 15*time.Minute, "at this domain")
		}

		// subdomains share the domain's budget
		for _, userAuth := range []string{"a@x.catchall.example", "b@y.catchall.example"} {
			if err := spend(userAuth, now); err != nil {
				t.Fatalf("%s was refused: %v", userAuth, err)
			}
		}
		requireRefused(spend("c@catchall.example", now))
		requireRefused(spend("d@z.catchall.example", now))
		// a refusal counts nothing
		key, _ := userAuthCodeDomainKey("catchall.example", now, settings)
		count := ""
		server.Redis(ctx, func(r server.RedisClient) {
			var err error
			count, err = r.Get(ctx, key).Result()
			server.Raise(err)
		})
		if count != "2" {
			t.Fatalf("the domain's counter is %q after two codes and two refusals, want 2", count)
		}
		// the next window has the whole budget
		for range 2 {
			if err := spend("d@catchall.example", now.Add(time.Hour)); err != nil {
				t.Fatalf("the next window refused: %v", err)
			}
		}

		// another domain has a budget of its own
		if err := spend("a@other.example", now); err != nil {
			t.Fatalf("another domain was refused: %v", err)
		}

		// a provider's domain has the provider limit
		for i := range 3 {
			if err := spend(fmt.Sprintf("p%d@provider.example", i), now); err != nil {
				t.Fatalf("provider code %d was refused: %v", i+1, err)
			}
		}
		requireRefused(spend("p3@provider.example", now))

		// a phone has no domain budget
		for range 3 {
			if err := spend("+16095550100", now); err != nil {
				t.Fatalf("a phone was refused: %v", err)
			}
		}

		// a non-positive limit is no budget
		settings.DomainLimit = 0
		for range 3 {
			if err := spend("e@catchall.example", now); err != nil {
				t.Fatalf("a disabled budget refused: %v", err)
			}
		}
	})
}

// The count in a domain's counter at `now`, zero when it has none.
func userAuthCodeDomainTestCount(t testing.TB, ctx context.Context, domain string, now time.Time, settings *UserAuthCodeDomainLimitSettings) int {
	t.Helper()
	key, _ := userAuthCodeDomainKey(domain, now, settings)
	count := 0
	server.Redis(ctx, func(r server.RedisClient) {
		value, err := r.Get(ctx, key).Result()
		if err == redis.Nil {
			return
		}
		server.Raise(err)
		count, err = strconv.Atoi(value)
		server.Raise(err)
	})
	return count
}

// The codes of one request spend their domains' budgets all or none: when an
// address's domain is spent, the codes counted for the addresses before it are
// given back and the domain's refusal is returned. Two addresses at one
// domain spend two of its codes, and a phone spends none.
func TestUserAuthCodeDomainBudgetsSpendAllOrNone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := &UserAuthCodeDomainLimitSettings{Window: time.Hour, DomainLimit: 2}
		now := server.NowUtc().Truncate(time.Hour).Add(45 * time.Minute)
		count := func(domain string) int {
			return userAuthCodeDomainTestCount(t, ctx, domain, now, settings)
		}

		for i := range 2 {
			if err := spendUserAuthCodeDomainBudget(ctx, fmt.Sprintf("s%d@spent.example", i), now, settings); err != nil {
				t.Fatalf("code %d to spent.example was refused: %v", i+1, err)
			}
		}
		err := spendUserAuthCodeDomainBudgets(ctx, []string{"a@current.example", "b@spent.example"}, now, settings)
		verifyCodeTestRequireRefusal(t, err, 15*time.Minute, "at this domain")
		if n := count("current.example"); n != 0 {
			t.Fatalf("the refused request left %d codes counted at the first address's domain, want 0", n)
		}
		if n := count("spent.example"); n != 2 {
			t.Fatalf("the spent domain counts %d codes, want 2", n)
		}

		// two addresses at one domain spend two codes; a phone spends none
		if err := spendUserAuthCodeDomainBudgets(ctx, []string{"a@both.example", "+16095550100", "b@x.both.example"}, now, settings); err != nil {
			t.Fatalf("two codes to a domain with two left were refused: %v", err)
		}
		if n := count("both.example"); n != 2 {
			t.Fatalf("two addresses at one domain counted %d codes, want 2", n)
		}
		// a request whose last address is at the now spent domain counts nothing
		err = spendUserAuthCodeDomainBudgets(ctx, []string{"c@current.example", "d@other.example", "e@both.example"}, now, settings)
		verifyCodeTestRequireRefusal(t, err, 15*time.Minute, "at this domain")
		for _, domain := range []string{"current.example", "other.example"} {
			if n := count(domain); n != 0 {
				t.Fatalf("the refused request left %d codes counted at %s, want 0", n, domain)
			}
		}
		// the given-back codes are there for the next request
		if err := spendUserAuthCodeDomainBudgets(ctx, []string{"c@current.example", "d@other.example"}, now, settings); err != nil {
			t.Fatalf("a request after the refusal was refused: %v", err)
		}
	})
}

// Concurrent requests at one domain never count past its limit: the check and
// the count are one script, so of more codes asked at once than the limit,
// exactly the limit are admitted, every other request is refused with the
// domain's 429, and the counter holds the limit. The workers start together
// at a barrier, and each spends at subdomains that share the domain's budget.
func TestUserAuthCodeDomainBudgetNeverOvershootsConcurrently(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := &UserAuthCodeDomainLimitSettings{Window: time.Hour, DomainLimit: 25}
		now := server.NowUtc().Truncate(time.Hour).Add(30 * time.Minute)
		const workerCount = 16
		const spendsPerWorker = 10

		start := make(chan struct{})
		var admittedCount atomic.Int64
		var refusedCount atomic.Int64
		unexpectedErrs := make(chan error, workerCount*spendsPerWorker)
		var wg sync.WaitGroup
		for worker := range workerCount {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := range spendsPerWorker {
					userAuth := fmt.Sprintf("w%d-%d@s%d.catchall.example", worker, i, i)
					err := spendUserAuthCodeDomainBudget(ctx, userAuth, now, settings)
					var rateLimit interface{ RetryAfterSeconds() int }
					switch {
					case err == nil:
						admittedCount.Add(1)
					case errors.As(err, &rateLimit) && strings.Contains(err.Error(), "at this domain") && rateLimit.RetryAfterSeconds() == int((30*time.Minute)/time.Second):
						refusedCount.Add(1)
					default:
						unexpectedErrs <- err
					}
				}
			}()
		}
		close(start)
		wg.Wait()
		close(unexpectedErrs)
		for err := range unexpectedErrs {
			t.Fatalf("a concurrent spend failed: %v", err)
		}
		admitted, refused := admittedCount.Load(), refusedCount.Load()
		if admitted != int64(settings.DomainLimit) || refused != workerCount*spendsPerWorker-int64(settings.DomainLimit) {
			t.Fatalf("%d admitted and %d refused of %d concurrent codes, want %d admitted", admitted, refused, workerCount*spendsPerWorker, settings.DomainLimit)
		}
		if n := userAuthCodeDomainTestCount(t, ctx, "catchall.example", now, settings); n != settings.DomainLimit {
			t.Fatalf("the counter holds %d after concurrent spends, want %d", n, settings.DomainLimit)
		}
	})
}

// The production budget admits every provider domain at the busiest hour any
// provider domain had in the 14 days to 2026-12-09 (311 sign-ups, about 622
// codes at two a sign-up), all in one window, while a domain outside the list
// is held to its limit at the same volume.
func TestUserAuthCodeDomainBudgetAdmitsProvidersAtObservedVolume(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultUserAuthCodeDomainLimitSettings()
		now := server.NowUtc().Truncate(time.Hour).Add(30 * time.Minute)
		const observedCodes = 622
		const otherDomain = "catchall.example"

		domains := append(slices.Clone(settings.ProviderDomains), otherDomain)
		admittedCounts := make([]int, len(domains))
		var wg sync.WaitGroup
		for d, domain := range domains {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range observedCodes {
					if spendUserAuthCodeDomainBudget(ctx, fmt.Sprintf("p%d@%s", i, domain), now, settings) == nil {
						admittedCounts[d] += 1
					}
				}
			}()
		}
		wg.Wait()
		for d, domain := range domains {
			want := observedCodes
			if domain == otherDomain {
				want = settings.DomainLimit
			}
			if admittedCounts[d] != want {
				t.Errorf("%s: %d of %d codes in an hour admitted, want %d", domain, admittedCounts[d], observedCodes, want)
			}
		}
	})
}
