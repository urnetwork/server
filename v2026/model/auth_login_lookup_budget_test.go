// Root-cause tests for bulk sign-in lookups from one ip (security report of
// 2026-12-11, owner decision 2026-12-12). /auth/login names the sign-in
// methods of an address that has an account, and /auth/verify-send and
// /auth/password-reset refuse one that has none. The attempt limits counted
// per account only, so one ip looked up 51 different addresses in 90 seconds
// without a refusal. These run that pattern through the routes themselves,
// with the production limits, and use only the routes' own interfaces.
package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The researcher's run: 51 lookups of different addresses from one ip.
const lookupBudgetResearchRun = 51

// Reports whether a lookup was refused by the caller ip's lookup budget: a
// 429 with a Retry-After, worded for a limit shared by everyone at the
// address. Any other error fails the test.
func lookupBudgetRefused(t testing.TB, err error) bool {
	t.Helper()
	if err == nil {
		return false
	}
	var rateLimit interface{ RetryAfterSeconds() int }
	if !errors.As(err, &rateLimit) || !strings.HasPrefix(err.Error(), "429 ") {
		t.Fatalf("lookup failed with %q, want success or a 429 refusal", err)
	}
	if rateLimit.RetryAfterSeconds() <= 0 {
		t.Fatalf("refusal %q has no Retry-After", err)
	}
	if !strings.Contains(err.Error(), "shared with everyone else on it") {
		t.Fatalf("refusal %q is not worded for a limit shared at the address", err)
	}
	return true
}

// Looks up one new address with /auth/login and reports whether the lookup
// budget refused it. An allowed lookup must answer for that address.
func authLoginLookupRefused(t testing.TB, clientSession *session.ClientSession, userAuth string) bool {
	t.Helper()
	result, err := AuthLogin(AuthLoginArgs{UserAuth: &userAuth}, clientSession)
	if lookupBudgetRefused(t, err) {
		return true
	}
	if result == nil || result.UserAuth == nil || *result.UserAuth != userAuth {
		t.Fatalf("lookup of %s answered %+v, want the address back", userAuth, result)
	}
	return false
}

// The researcher's pattern from one IPv4 address: one lookup of each of 51
// different addresses. The ip is refused once its budget is spent, and stays
// refused for every new address after that.
func TestAuthLoginLookupsOfManyAddressesFromOneIpAreRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := authAttemptTestSession(ctx, "203.0.113.50:40001")
		defer clientSession.Cancel()

		firstRefused := 0
		for i := 1; i <= lookupBudgetResearchRun; i += 1 {
			refused := authLoginLookupRefused(t, clientSession, fmt.Sprintf("lookup-budget-v4-%d@example.com", i))
			switch {
			case refused && firstRefused == 0:
				firstRefused = i
			case !refused && firstRefused != 0:
				t.Fatalf("lookup %d passed after lookup %d was refused", i, firstRefused)
			}
		}
		if firstRefused == 0 {
			t.Fatalf("all %d lookups of different addresses from one ip passed", lookupBudgetResearchRun)
		}
		if firstRefused == 1 {
			t.Fatal("the ip's first lookup was refused")
		}
	})
}

// An IPv6 host picks addresses from its /64 at will, so the budget counts the
// /64: lookups that each come from a different address in one /64 spend one
// budget. Another /64, even in the same /56, has its own.
func TestAuthLoginLookupsAcrossOneIpv6SlashSixtyFourShareOneBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		firstRefused := 0
		for i := 1; i <= lookupBudgetResearchRun; i += 1 {
			clientSession := authAttemptTestSession(ctx, fmt.Sprintf("[2001:db8:97:a0:%x::%x]:40001", i, i))
			refused := authLoginLookupRefused(t, clientSession, fmt.Sprintf("lookup-budget-v6-%d@example.com", i))
			clientSession.Cancel()
			switch {
			case refused && firstRefused == 0:
				firstRefused = i
			case !refused && firstRefused != 0:
				t.Fatalf("lookup %d passed after lookup %d was refused", i, firstRefused)
			}
		}
		if firstRefused == 0 {
			t.Fatalf("all %d lookups from addresses in one /64 passed", lookupBudgetResearchRun)
		}
		if firstRefused == 1 {
			t.Fatal("the /64's first lookup was refused")
		}

		otherSession := authAttemptTestSession(ctx, "[2001:db8:97:a1::1]:40001")
		defer otherSession.Cancel()
		if authLoginLookupRefused(t, otherSession, "lookup-budget-v6-other@example.com") {
			t.Fatal("a lookup from another /64 was refused by the spent /64's budget")
		}
	})
}

// One ip spending its budget leaves every other ip its own, including a
// neighbor in the same IPv4 /29, which the per-account limits count together.
func TestAuthLoginLookupBudgetOfOneIpLeavesOtherIpsAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		sessionA := authAttemptTestSession(ctx, "203.0.113.60:40001")
		defer sessionA.Cancel()
		sessionB := authAttemptTestSession(ctx, "203.0.113.61:40002")
		defer sessionB.Cancel()

		allowedA := 0
		for allowedA < lookupBudgetResearchRun {
			if authLoginLookupRefused(t, sessionA, fmt.Sprintf("lookup-budget-a-%d@example.com", allowedA+1)) {
				break
			}
			allowedA += 1
		}
		if allowedA == lookupBudgetResearchRun {
			t.Fatalf("all %d lookups of different addresses from ip A passed", lookupBudgetResearchRun)
		}

		for i := 1; i <= allowedA; i += 1 {
			if authLoginLookupRefused(t, sessionB, fmt.Sprintf("lookup-budget-b-%d@example.com", i)) {
				t.Fatalf("ip B's lookup %d was refused; ip A was allowed %d", i, allowedA)
			}
		}
		if !authLoginLookupRefused(t, sessionB, fmt.Sprintf("lookup-budget-b-%d@example.com", allowedA+1)) {
			t.Fatalf("ip B passed more than ip A's budget of %d", allowedA)
		}
		if !authLoginLookupRefused(t, sessionA, "lookup-budget-a-again@example.com") {
			t.Fatal("ip A's spent budget was given back")
		}
	})
}

// Every route that takes an email or phone tells, one way or another, whether
// it has an account, so all of them spend the same budget: moving the run
// from /auth/login to /auth/password-reset or /auth/verify-send, or mixing
// them, does not escape it.
func TestUserAuthRoutesShareTheIpLookupBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := authAttemptTestSession(ctx, "203.0.113.70:40001")
		defer clientSession.Cancel()

		// an unknown address: /auth/login answers with the address,
		// login-with-password with its uniform refusal, and the code routes
		// with "400 Invalid login."
		invalidLogin := func(err error) error {
			if err != nil && err.Error() == "400 Invalid login." {
				return nil
			}
			return err
		}
		routes := []func(userAuth string) error{
			func(userAuth string) error {
				_, err := AuthLogin(AuthLoginArgs{UserAuth: &userAuth}, clientSession)
				return err
			},
			func(userAuth string) error {
				_, err := AuthPasswordResetCreateCode(AuthPasswordResetCreateCodeArgs{UserAuth: userAuth}, clientSession)
				return invalidLogin(err)
			},
			func(userAuth string) error {
				_, err := AuthVerifyCreateCode(AuthVerifyCreateCodeArgs{UserAuth: userAuth}, clientSession)
				return invalidLogin(err)
			},
			func(userAuth string) error {
				_, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: userAuth, Password: "not-the-password"}, clientSession)
				return err
			},
		}

		firstRefused := 0
		for i := 1; i <= lookupBudgetResearchRun; i += 1 {
			route := routes[i%len(routes)]
			refused := lookupBudgetRefused(t, route(fmt.Sprintf("lookup-budget-route-%d@example.com", i)))
			switch {
			case refused && firstRefused == 0:
				firstRefused = i
			case !refused && firstRefused != 0:
				t.Fatalf("lookup %d passed after lookup %d was refused", i, firstRefused)
			}
		}
		if firstRefused == 0 {
			t.Fatalf("all %d lookups of different addresses across the routes passed", lookupBudgetResearchRun)
		}
		for i, route := range routes {
			if !lookupBudgetRefused(t, route(fmt.Sprintf("lookup-budget-route-after-%d@example.com", i))) {
				t.Fatalf("route %d passed a new address after the budget was spent", i)
			}
		}
	})
}
