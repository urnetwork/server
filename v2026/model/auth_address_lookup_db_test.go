package model

// The lookup budgets of the signed-in routes that refuse an address another
// account holds (auth_address_lookup.go), against the test env, with the
// production limits. The root-cause runs through the routes are
// auth_add_auth_lookup_db_test.go and, for the email change route,
// controller/auth_email_change_lookup_db_test.go; these pin the budgets
// themselves.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Reports whether err is a lookup budget's 429 with a Retry-After of wait
// whose message has text. Fails the test for any other error but answer, the
// route's answer that another account holds the address.
func addressLookupRefused(t testing.TB, err error, answer error, wait time.Duration, text string) bool {
	t.Helper()
	if errors.Is(err, answer) {
		return false
	}
	verifyCodeTestRequireRefusal(t, err, wait, text)
	return true
}

// One account names addresses other accounts sign in with through the email
// change. The first AccountLimit answer that another account uses them; every
// later one, and a free address too, is refused with the account's 429 and a
// Retry-After of the lookback, before the address is read: nothing is started
// and no other budget is spent. A lookback later, on the limits' clock, the
// account may name addresses again.
func TestEmailChangeAccountLookupBudgetRefusesBeforeReading(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		clock := newVerifyCodeTestClock()
		ctx := clock.context(context.Background())
		settings := DefaultEmailChangeSettings()
		accountLookback := settings.AddressLookup.AccountLookback
		networkId, userId, _ := emailChangeTestNetwork(t, ctx)
		clientSession := addressLookupTestSession(ctx, "198.51.100.10:40001", networkId, userId)
		defer clientSession.Cancel()
		start := func(newEmail string) error {
			_, err := StartEmailChange(clientSession, settings, userId, networkId, newEmail)
			return err
		}

		firstRefused := 0
		for i := 1; i <= addressLookupTestRun; i += 1 {
			refused := addressLookupRefused(t, start(addressLookupTestHeldEmail(t, ctx)), ErrEmailChangeEmailInUse, accountLookback, "This account has named too many")
			switch {
			case refused && firstRefused == 0:
				firstRefused = i
			case !refused && firstRefused != 0:
				t.Fatalf("address %d answered in use after address %d was refused", i, firstRefused)
			}
		}
		if want := settings.AddressLookup.AccountLimit + 1; firstRefused != want {
			t.Fatalf("the first refusal was address %d, want %d", firstRefused, want)
		}

		// a free address is refused alike, and nothing was started
		verifyCodeTestRequireRefusal(t, start(emailClaimTestAddress("free")), accountLookback, "This account has named too many")
		if state := GetEmailChange(ctx, userId, networkId); state != nil {
			t.Fatalf("a refused change waits: %+v", state)
		}
		if count := countRows(ctx, `SELECT COUNT(*) FROM network_user_action_attempt WHERE user_id = $1`, userId); count != 0 {
			t.Fatalf("the refused names spent %d of the account's request and code budgets", count)
		}

		// a lookback later the account names again
		clock.advance(accountLookback)
		if addressLookupRefused(t, start(addressLookupTestHeldEmail(t, ctx)), ErrEmailChangeEmailInUse, accountLookback, "This account has named too many") {
			t.Fatal("a lookback after the refusals, the account was still refused")
		}
	})
}

// Every account at one ip spends the ip's lookup budget, the one sign-in
// lookups spend. The ip looks up addresses through /auth/login, then two
// accounts at it name addresses other accounts hold through the email change.
// Once the ip's budget is spent each is refused with the ip's 429 though its
// own budget has room, and so is a sign-in lookup. An account at another ip
// keeps its own budget.
func TestEmailChangeLookupsOfAccountsAtOneIpShareItsBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultEmailChangeSettings()
		ipLookback := settings.AddressLookup.IpLookback
		ipLimit := settings.AddressLookup.IpLimit
		accountLimit := settings.AddressLookup.AccountLimit
		clientAddress := "198.51.100.20:40001"

		networkIdA, userIdA, _ := emailChangeTestNetwork(t, ctx)
		sessionA := addressLookupTestSession(ctx, clientAddress, networkIdA, userIdA)
		defer sessionA.Cancel()
		networkIdB, userIdB, _ := emailChangeTestNetwork(t, ctx)
		sessionB := addressLookupTestSession(ctx, clientAddress, networkIdB, userIdB)
		defer sessionB.Cancel()
		startA := func(newEmail string) error {
			_, err := StartEmailChange(sessionA, settings, userIdA, networkIdA, newEmail)
			return err
		}
		startB := func(newEmail string) error {
			_, err := StartEmailChange(sessionB, settings, userIdB, networkIdB, newEmail)
			return err
		}
		signInSession := authAttemptTestSession(ctx, clientAddress)
		defer signInSession.Cancel()

		// sign-in lookups leave room for accountLimit-1 names of A and 2 of B
		signInLookups := ipLimit - (accountLimit - 1) - 2
		for i := 1; i <= signInLookups; i += 1 {
			if authLoginLookupRefused(t, signInSession, fmt.Sprintf("ip-share-signin-%d-%s@example.com", i, emailClaimTestId())) {
				t.Fatalf("sign-in lookup %d of %d was refused", i, signInLookups)
			}
		}
		for i := 1; i <= accountLimit-1; i += 1 {
			if addressLookupRefused(t, startA(addressLookupTestHeldEmail(t, ctx)), ErrEmailChangeEmailInUse, ipLookback, "shared with everyone else on it") {
				t.Fatalf("account A's name %d was refused", i)
			}
		}
		for i := 1; i <= 2; i += 1 {
			if addressLookupRefused(t, startB(addressLookupTestHeldEmail(t, ctx)), ErrEmailChangeEmailInUse, ipLookback, "shared with everyone else on it") {
				t.Fatalf("account B's name %d was refused", i)
			}
		}

		// the ip's budget is spent: B, A and a sign-in are refused by it
		if !addressLookupRefused(t, startB(addressLookupTestHeldEmail(t, ctx)), ErrEmailChangeEmailInUse, ipLookback, "shared with everyone else on it") {
			t.Fatalf("account B's third name answered in use after the ip named %d addresses", ipLimit)
		}
		if !addressLookupRefused(t, startA(addressLookupTestHeldEmail(t, ctx)), ErrEmailChangeEmailInUse, ipLookback, "shared with everyone else on it") {
			t.Fatalf("account A's last name within its own budget answered in use after the ip named %d addresses", ipLimit)
		}
		if !authLoginLookupRefused(t, signInSession, fmt.Sprintf("ip-share-signin-after-%s@example.com", emailClaimTestId())) {
			t.Fatal("a sign-in lookup passed after the email changes spent the ip's budget")
		}

		// an account at another ip, even a neighbor, keeps its own
		networkIdC, userIdC, _ := emailChangeTestNetwork(t, ctx)
		sessionC := addressLookupTestSession(ctx, "198.51.100.21:40001", networkIdC, userIdC)
		defer sessionC.Cancel()
		if _, err := StartEmailChange(sessionC, settings, userIdC, networkIdC, addressLookupTestHeldEmail(t, ctx)); !errors.Is(err, ErrEmailChangeEmailInUse) {
			t.Fatalf("an account at another ip: %v, want the in-use answer", err)
		}
	})
}

// A change within the budgets goes ahead as before, and spends one name: the
// change is asked for, asked for again (a resend, which replaces it) and
// confirmed with both codes, and the account's history holds the one address,
// as a keyed hash.
func TestEmailChangeWithinTheLookupBudgetsCompletes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultEmailChangeSettings()
		networkId, userId, _ := emailChangeTestNetwork(t, ctx)
		clientSession := addressLookupTestSession(ctx, "198.51.100.30:40001", networkId, userId)
		defer clientSession.Cancel()
		newEmail := emailClaimTestAddress("within")

		if _, err := StartEmailChange(clientSession, settings, userId, networkId, newEmail); err != nil {
			t.Fatal(err)
		}
		start, err := StartEmailChange(clientSession, settings, userId, networkId, newEmail)
		if err != nil {
			t.Fatalf("the resend: %v", err)
		}
		confirm, err := ConfirmEmailChange(ctx, settings, userId, networkId, start.CurrentCode, start.NewCode)
		if err != nil || !confirm.Complete || confirm.Email != newEmail {
			t.Fatalf("the confirmation: %+v %v", confirm, err)
		}
		if userAuth, verified, _ := emailChangeTestSignIn(t, ctx, userId); userAuth != newEmail || !verified {
			t.Fatalf("the email sign-in is %s (verified %t)", userAuth, verified)
		}
		if count := authAttemptRedisCardinality(t, ctx, addressLookupAccountRedisKey(userId)); count != 1 {
			t.Fatalf("the account's history holds %d addresses, want 1", count)
		}
		normalNewEmail, _ := NormalUserAuth(newEmail)
		for _, entry := range authAttemptRedisEntries(t, ctx, addressLookupAccountRedisKey(userId)) {
			if member := fmt.Sprint(entry.Member); strings.Contains(member, normalNewEmail) || member != userAuthAttemptGlobalHashTag(&normalNewEmail) {
				t.Fatalf("the account's history holds %q", member)
			}
		}
	})
}

// The email change and adding a sign-in spend one budget of the account: names
// through one route leave the other only the rest.
func TestEmailChangeAndAddAuthShareTheAccountLookupBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultEmailChangeSettings()
		accountLimit := settings.AddressLookup.AccountLimit
		networkId, userId, _ := emailChangeTestNetwork(t, ctx)
		clientSession := addressLookupTestSession(ctx, "198.51.100.50:40001", networkId, userId)
		defer clientSession.Cancel()

		for i := 1; i <= accountLimit-1; i += 1 {
			if _, err := StartEmailChange(clientSession, settings, userId, networkId, addressLookupTestHeldEmail(t, ctx)); !errors.Is(err, ErrEmailChangeEmailInUse) {
				t.Fatalf("email change name %d: %v, want the in-use answer", i, err)
			}
		}
		if addAuthLookupRefused(t, clientSession, addressLookupTestHeldEmail(t, ctx)) {
			t.Fatalf("adding a sign-in was refused with %d of %d names spent", accountLimit-1, accountLimit)
		}
		if !addAuthLookupRefused(t, clientSession, addressLookupTestHeldEmail(t, ctx)) {
			t.Fatalf("adding a sign-in passed past the account's budget of %d", accountLimit)
		}
		_, err := StartEmailChange(clientSession, settings, userId, networkId, addressLookupTestHeldEmail(t, ctx))
		verifyCodeTestRequireRefusal(t, err, settings.AddressLookup.AccountLookback, "This account has named too many")
	})
}
