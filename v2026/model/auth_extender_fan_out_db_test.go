package model

// The sign-in and code budgets at a known extender's address
// (authExtenderBudget). An extender carries many people's sign-ins from one
// address: the budgets of an address alone are server.ExtenderLimitFanOut times
// as high for it, an account's and a code's limits are the same from every
// address, and creating an account has budgets of its own as high, which its
// sign-ins don't spend. The directory's snapshot is synthetic
// (Testing_SetKnownExtenderAddresses) and every address is a documentation
// address.

import (
	"context"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Makes the addresses, and no others, known extenders' until restore.
func testKnownExtenders(ips ...string) (restore func()) {
	addrs := []netip.Addr{}
	for _, ip := range ips {
		addrs = append(addrs, netip.MustParseAddr(ip))
	}
	return Testing_SetKnownExtenderAddresses(addrs...)
}

// How many different emails, up to max, the address looks up at now before the
// lookup budget refuses one.
func testLookupsUntilRefused(t testing.TB, ctx context.Context, address string, now time.Time, settings userAuthAttemptSettings, max int) int {
	t.Helper()
	clientSession := authAttemptTestSession(ctx, address)
	defer clientSession.Cancel()
	for i := range max {
		userAuth := emailClaimTestAddress("lookup")
		token, allow := userAuthAttemptAt(&userAuth, clientSession, now, settings)
		if !allow {
			assertLookupBudgetRefusal(t, token, allow, userAuth, settings.lookupLookback)
			return i
		}
	}
	return max
}

// How many attempts without a user auth, up to max, the address makes before
// one is refused.
func testAttemptsUntilRefused(t testing.TB, ctx context.Context, address string, attempt func(*string, *session.ClientSession) (UserAuthAttemptId, bool), max int) int {
	t.Helper()
	clientSession := authAttemptTestSession(ctx, address)
	defer clientSession.Cancel()
	for i := range max {
		if token, allow := attempt(nil, clientSession); !allow {
			if err := token.refusal(nil); !strings.HasPrefix(err.Error(), "429 ") {
				t.Fatalf("%s: refused with %v", address, err)
			}
			return i
		}
	}
	return max
}

// How many wrong codes, up to max, the address enters before one is refused.
// The clock of ctx stands still, so a refusal's wait is the whole window.
func testWrongCodesUntilRefused(t testing.TB, ctx context.Context, address string, max int) int {
	t.Helper()
	clientSession := session.Testing_CreateClientSession(ctx, nil)
	clientSession.ClientAddress = address
	for i := range max {
		// a wrong try keeps its places
		if err := newVerifyCodeTryLimits(clientSession, "nobody@example.com").admit(); err != nil {
			verifyCodeTestRequireRefusal(t, err, VerifyCodeSourceWrongTryWindow, "from your network address")
			return i
		}
	}
	return max
}

// An extender's address looks up fanOut times as many different emails as
// another address, whatever value the config gives the fan-out, and is then
// refused with the same 429. A neighbor has its own budget. The sign-ups at an
// extender have a budget as high, which its lookups leave whole.
func TestUserAuthAttemptFansOutAnExtendersLookupBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testKnownExtenders("192.0.2.10", "192.0.2.18", "192.0.2.26")()
		now := server.NowUtc()
		// three different emails a minute
		settings := lookupBudgetTestSettings()
		settings.extenderBudget = signInExtenderBudget(20)
		signUpSettings := settings
		signUpSettings.extenderBudget = createExtenderBudget(20)
		otherSettings := settings
		otherSettings.extenderBudget = signInExtenderBudget(5)
		offSettings := settings
		offSettings.extenderBudget = signInExtenderBudget(1)
		for _, c := range []struct {
			what     string
			address  string
			settings userAuthAttemptSettings
			want     int
		}{
			{what: "an extender", address: "192.0.2.10:40000", settings: settings, want: 60},
			{what: "a neighbor", address: "192.0.2.11:40000", settings: settings, want: 3},
			{what: "a sign-up at the extender after its lookups", address: "192.0.2.10:40001", settings: signUpSettings, want: 60},
			{what: "another extender with another fan-out", address: "192.0.2.18:40000", settings: otherSettings, want: 15},
			{what: "a third extender without a fan-out", address: "192.0.2.26:40000", settings: offSettings, want: 3},
		} {
			if got := testLookupsUntilRefused(t, ctx, c.address, now, c.settings, 100); got != c.want {
				t.Errorf("%s: %d different emails before the refusal, want %d", c.what, got, c.want)
			}
		}
		for what, budget := range map[string]authExtenderBudget{
			"sign-in": defaultUserAuthAttemptSettings().extenderBudget,
			"sign-up": createExtenderBudget(server.ExtenderLimitFanOut()),
		} {
			if budget.factor != server.ExtenderLimitFanOut() || budget.factor != 20 {
				t.Errorf("the production %s fan-out is %d, the process's %d, want 20", what, budget.factor, server.ExtenderLimitFanOut())
			}
		}
	})
}

// A sign-in without an email (Google, Apple, a wallet, a seed phrase) is counted
// for its address alone, and refused at five in five minutes: the fifth person
// behind an extender was refused for the four before. The known extenders of one
// network share the higher budget. The network's other addresses have the
// ordinary one, which the extender's attempts spend too, as before.
func TestUserAuthAttemptFansOutAnExtendersIdentityLessAttempts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// one /29, and another
		defer testKnownExtenders("192.0.2.10", "192.0.2.11", "192.0.2.26")()
		const ordinary = AttemptFailedCountThreshold - 1
		const fannedOut = 20*AttemptFailedCountThreshold - 1
		for _, c := range []struct {
			what    string
			address string
			attempt func(*string, *session.ClientSession) (UserAuthAttemptId, bool)
			want    int
		}{
			{what: "an extender", address: "192.0.2.10:40000", attempt: UserAuthAttempt, want: fannedOut},
			{what: "another extender of its network", address: "192.0.2.11:40000", attempt: UserAuthAttempt, want: 0},
			{what: "a neighbor", address: "192.0.2.12:40000", attempt: UserAuthAttempt, want: 0},
			{what: "a stranger", address: "192.0.2.20:40000", attempt: UserAuthAttempt, want: ordinary},
			{what: "a sign-up at another extender", address: "192.0.2.26:40000", attempt: userAuthCreateAttempt, want: fannedOut},
			{what: "a sign-in there", address: "192.0.2.26:40001", attempt: UserAuthAttempt, want: fannedOut},
		} {
			if got := testAttemptsUntilRefused(t, ctx, c.address, c.attempt, 200); got != c.want {
				t.Errorf("%s: %d attempts before the refusal, want %d", c.what, got, c.want)
			}
		}

		// a sign-in that succeeds clears both histories, as an ordinary one's
		clientSession := authAttemptTestSession(ctx, "192.0.2.26:40002")
		defer clientSession.Cancel()
		token, _ := UserAuthAttempt(nil, clientSession)
		SetUserAuthAttemptSuccess(ctx, token, true)
		if token.extenderRedisKey == "" || token.extenderRedisKey == token.addressRedisKey {
			t.Fatalf("an extender's attempt has the histories %q and %q", token.addressRedisKey, token.extenderRedisKey)
		}
		for _, key := range []string{token.addressRedisKey, token.extenderRedisKey} {
			if count := authAttemptRedisCardinality(t, ctx, key); count != 0 {
				t.Errorf("%d attempts left in a history after a success", count)
			}
		}
	})
}

// An extender's address enters 400 wrong codes an hour, and is then refused. A
// caller of its /56 outside its /64 is no extender's: it has the ordinary 20,
// less what the /56 entered, as before.
func TestVerifyCodeWrongTriesFanOutAtAnExtender(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := newVerifyCodeTestClock().context(context.Background())
		defer testKnownExtenders("2001:db8:80::10", "2001:db8:90::10")()
		for _, c := range []struct {
			what    string
			address string
			max     int
			want    int
		}{
			{what: "a temporary address of an extender's /64", address: "[2001:db8:80::9e:1]:4000", max: 1000, want: 20 * VerifyCodeSourceWrongTryLimit},
			{what: "its /56's next /64", address: "[2001:db8:80:1::9e:1]:4000", max: 1000, want: 0},
			{what: "five at another extender", address: "[2001:db8:90::10]:4000", max: 5, want: 5},
			{what: "that /56's next /64", address: "[2001:db8:90:1::10]:4000", max: 1000, want: VerifyCodeSourceWrongTryLimit - 5},
			{what: "a stranger", address: "[2001:db8:a0::10]:4000", max: 1000, want: VerifyCodeSourceWrongTryLimit},
		} {
			if got := testWrongCodesUntilRefused(t, ctx, c.address, c.max); got != c.want {
				t.Errorf("%s: %d wrong codes, want %d", c.what, got, c.want)
			}
		}
	})
}

// An address that is no longer a known extender's has the ordinary budgets at
// once, and what it spent in the running window counts: one that spent more than
// an ordinary budget is refused, and one that spent less has the rest. A window
// later it has a whole ordinary budget.
func TestSignInCountsWhatAnExtenderSpentOnceItIsWithdrawn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		clock := newVerifyCodeTestClock()
		ctx := clock.context(context.Background())
		now := server.NowUtc()
		settings := lookupBudgetTestSettings()
		settings.extenderBudget = signInExtenderBudget(20)
		const busy, quiet = "192.0.2.10:40000", "192.0.2.18:40000"

		restore := testKnownExtenders("192.0.2.10", "192.0.2.18")
		for _, c := range []struct {
			address  string
			lookups  int
			attempts int
			codes    int
		}{
			{address: busy, lookups: 10, attempts: 10, codes: 30},
			{address: quiet, lookups: 2, attempts: 1, codes: 5},
		} {
			if got := testLookupsUntilRefused(t, ctx, c.address, now, settings, c.lookups); got != c.lookups {
				t.Fatalf("%s as an extender: %d lookups, want %d", c.address, got, c.lookups)
			}
			if got := testAttemptsUntilRefused(t, ctx, c.address, UserAuthAttempt, c.attempts); got != c.attempts {
				t.Fatalf("%s as an extender: %d attempts, want %d", c.address, got, c.attempts)
			}
			if got := testWrongCodesUntilRefused(t, ctx, c.address, c.codes); got != c.codes {
				t.Fatalf("%s as an extender: %d wrong codes, want %d", c.address, got, c.codes)
			}
		}
		restore()

		defer testKnownExtenders()()
		for _, c := range []struct {
			address  string
			lookups  int
			attempts int
			codes    int
		}{
			{address: busy},
			{address: quiet, lookups: 1, attempts: AttemptFailedCountThreshold - 2, codes: VerifyCodeSourceWrongTryLimit - 5},
		} {
			if got := testLookupsUntilRefused(t, ctx, c.address, now, settings, 100); got != c.lookups {
				t.Errorf("%s withdrawn: %d lookups before the refusal, want %d", c.address, got, c.lookups)
			}
			if got := testAttemptsUntilRefused(t, ctx, c.address, UserAuthAttempt, 100); got != c.attempts {
				t.Errorf("%s withdrawn: %d attempts before the refusal, want %d", c.address, got, c.attempts)
			}
			if got := testWrongCodesUntilRefused(t, ctx, c.address, 100); got != c.codes {
				t.Errorf("%s withdrawn: %d wrong codes before the refusal, want %d", c.address, got, c.codes)
			}
		}

		if got := testAttemptsUntilRefused(t, ctx, busy, userAuthCreateAttempt, 100); got != 0 {
			t.Errorf("%s withdrawn: %d sign-ups before the refusal, want none left of the budget it shares with its sign-ins again", busy, got)
		}
		if got := testLookupsUntilRefused(t, ctx, busy, now.Add(settings.lookupLookback), settings, 100); got != settings.lookupLimit {
			t.Errorf("a window later: %d lookups before the refusal, want %d", got, settings.lookupLimit)
		}
		clock.advance(VerifyCodeSourceWrongTryWindow)
		if got := testWrongCodesUntilRefused(t, ctx, busy, 100); got != VerifyCodeSourceWrongTryLimit {
			t.Errorf("a window later: %d wrong codes before the refusal, want %d", got, VerifyCodeSourceWrongTryLimit)
		}
	})
}

// Somebody who guesses the codes of one account through known extenders gets
// exactly the answers they get from other addresses: the fifth try of the
// account at one address in five minutes is refused, the fifth wrong try of a
// code kills it, and the second code killed so locks the account's email out of
// codes, the right one included.
func TestGuessingOneAccountsCodesIsTheSameThroughExtenders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := newVerifyCodeTestClock().context(context.Background())
		sources := &verifyCodeTestSources{ctx: ctx}
		// a client network each
		extenders := []string{"192.0.2.1", "192.0.2.9", "192.0.2.17", "192.0.2.25"}
		others := []string{"198.51.100.1", "198.51.100.9", "198.51.100.17", "198.51.100.25"}
		defer testKnownExtenders(extenders...)()

		guess := func(ips []string) (answers []string) {
			at := func(i int) *session.ClientSession {
				clientSession := sources.session(nil)
				clientSession.ClientAddress = ips[i] + ":40000"
				return clientSession
			}
			own := sources.session(nil)
			userAuth := emailClaimTestAddress("guessed")
			_, userId := emailClaimSignUp(t, ctx, own, userAuth, "own-password")
			try := func(i int, code string) {
				result, err := verifyCodeTestTry(at(i), userAuth, code)
				switch {
				case err != nil:
					answers = append(answers, err.Error())
				case result.Network != nil:
					answers = append(answers, "signed in")
				default:
					answers = append(answers, result.Error.Message)
				}
			}
			code := emailClaimProvenCode(t, own, userAuth, &userId)
			for k := range 5 {
				try(0, verifyCodeTestWrongGuess(code, k))
			}
			try(1, verifyCodeTestWrongGuess(code, 5))
			try(1, code)
			code = emailClaimProvenCode(t, sources.session(nil), userAuth, &userId)
			for k := range 4 {
				try(2, verifyCodeTestWrongGuess(code, k))
			}
			try(3, verifyCodeTestWrongGuess(code, 4))
			try(3, code)
			return
		}

		answers := guess(extenders)
		for i, want := range map[int]string{
			4:  "sign-in attempts for this account",
			5:  AuthVerifyCodeSpentMessage,
			11: "Too many wrong codes",
			12: "Too many wrong codes were entered for this email or phone",
		} {
			if len(answers) != 13 || !strings.Contains(answers[i], want) {
				t.Fatalf("through extenders, answer %d of %q is not %q", i+1, answers, want)
			}
		}
		for _, answer := range answers {
			if answer == "signed in" {
				t.Fatalf("a guesser signed in: %q", answers)
			}
		}
		if elsewhere := guess(others); !reflect.DeepEqual(answers, elsewhere) {
			t.Fatalf("through extenders:\n%q\nfrom other addresses:\n%q", answers, elsewhere)
		}
	})
}

// Guessing one account's password is limited as anywhere: the fifth wrong
// password in five minutes is refused for the account, at an extender's address
// too.
func TestAuthLoginWithPasswordAccountLimitIsTheSameAtAnExtender(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testKnownExtenders("192.0.2.10")()
		userAuth := Testing_CreateNetwork(ctx, server.NewId(), "extenderaccount", server.NewId())
		for _, address := range []string{"192.0.2.10:40000", "198.51.100.10:40000"} {
			clientSession := authAttemptTestSession(ctx, address)
			defer clientSession.Cancel()
			for i := range AttemptFailedCountThreshold {
				_, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: userAuth, Password: "synthetic-wrong-password"}, clientSession)
				last := i == AttemptFailedCountThreshold-1
				if (err != nil) != last || last && !strings.Contains(err.Error(), "sign-in attempts for this account") {
					t.Fatalf("%s, wrong password %d: %v; want the account's refusal at the fifth", address, i+1, err)
				}
			}
		}
	})
}

// People go on creating accounts through a busy extender, where another address
// is refused: after 50 sign-ins of each kind there, ten email sign-ups go
// through, past the five of an address, and then 99 attempts without an email.
// In the count they share with sign-ins at an ordinary address, an extender's
// sign-ins would have left them none. Every account is counted.
func TestSignUpsThroughABusyExtenderHaveABudgetOfTheirOwn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testKnownExtenders("192.0.2.10")()
		signIns := authAttemptTestSession(ctx, "192.0.2.10:40000")
		defer signIns.Cancel()
		for i := range 50 {
			if authLoginLookupRefused(t, signIns, emailClaimTestAddress("signin")) {
				t.Fatalf("email sign-in %d through the extender was refused", i+1)
			}
			if _, allow := UserAuthAttempt(nil, signIns); !allow {
				t.Fatalf("sign-in %d without an email through the extender was refused", i+1)
			}
		}
		createdBefore := testutil.ToFloat64(extenderSignupsCounter.WithLabelValues(extenderSignupCreated))
		for _, c := range []struct {
			address  string
			created  int
			attempts int
		}{
			{address: "192.0.2.10:40001", created: 10, attempts: 20*AttemptFailedCountThreshold - 1},
			{address: "198.51.100.10:40001", created: NetworkCreateDailyLimit, attempts: AttemptFailedCountThreshold - 1},
		} {
			address := c.address
			clientSession := authAttemptTestSession(ctx, address)
			defer clientSession.Cancel()
			created := 0
			for range 10 {
				userAuth := emailClaimTestAddress("signup")
				password := "own-password"
				result, err := NetworkCreate(NetworkCreateArgs{
					UserName:    "claim",
					UserAuth:    &userAuth,
					Password:    &password,
					NetworkName: emailClaimTestName("claim"),
					Terms:       true,
				}, clientSession)
				if err != nil {
					if !strings.HasPrefix(err.Error(), "429 ") {
						t.Fatalf("%s: sign-up %d failed with %v", address, created+1, err)
					}
					break
				}
				if result.Error != nil || result.Network == nil {
					t.Fatalf("%s: sign-up %d answered %+v", address, created+1, result)
				}
				created += 1
			}
			if created != c.created {
				t.Errorf("%s: %d email sign-ups of ten went through, want %d", address, created, c.created)
			}
			if got := testAttemptsUntilRefused(t, ctx, address, userAuthCreateAttempt, 200); got != c.attempts {
				t.Errorf("%s: %d sign-ups without an email before the refusal, want %d", address, got, c.attempts)
			}
		}
		if created := testutil.ToFloat64(extenderSignupsCounter.WithLabelValues(extenderSignupCreated)) - createdBefore; created != 10 {
			t.Errorf("%v accounts counted as created through extenders, want 10", created)
		}
	})
}

// Creating an account at an extender's address has the fan-out: the address may
// name 400 emails in sign-ups, 20 times another's, and NetworkCreate is refused
// after them, while a sign-in is not.
func TestNetworkCreateHasTheFanOutAtAnExtender(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testKnownExtenders("192.0.2.10")()
		clientSession := authAttemptTestSession(ctx, "192.0.2.10:40000")
		defer clientSession.Cancel()
		for i := range 20 * defaultUserAuthAttemptSettings().lookupLimit {
			userAuth := emailClaimTestAddress("signup")
			if _, allow := userAuthCreateAttempt(&userAuth, clientSession); !allow {
				t.Fatalf("sign-up %d was refused", i+1)
			}
		}
		userAuth := emailClaimTestAddress("signup")
		password := "own-password"
		result, err := NetworkCreate(NetworkCreateArgs{
			UserName:    "claim",
			UserAuth:    &userAuth,
			Password:    &password,
			NetworkName: emailClaimTestName("claim"),
			Terms:       true,
		}, clientSession)
		if !lookupBudgetRefused(t, err) {
			t.Fatalf("one more sign-up: %+v %v, want the address's refusal", result, err)
		}
		if authLoginLookupRefused(t, clientSession, userAuth) {
			t.Fatal("a sign-in at the extender was refused for the sign-ups there")
		}
	})
}

// A signed-in account names five new emails a day, at an extender's address too;
// the accounts behind the extender share fanOut times an address's budget.
func TestSpendAddressLookupFansOutOnlyTheAddressBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testKnownExtenders("192.0.2.10")()
		settings := DefaultAddressLookupSettings()
		if settings.ExtenderFanOut != 20 || settings.AccountLimit != 5 {
			t.Fatalf("fan-out %d and %d a day for an account, want 20 and 5", settings.ExtenderFanOut, settings.AccountLimit)
		}
		settings.IpLimit = 2
		settings.ExtenderFanOut = 3
		now := server.NowUtc()
		until := func(address string, name string) (int, error) {
			clientSession := authAttemptTestSession(ctx, address)
			defer clientSession.Cancel()
			userId := server.NewId()
			for i := range 20 {
				if err := spendAddressLookup(clientSession, userId, fmt.Sprintf("%s-%d@example.com", name, i), now, settings); err != nil {
					return i, err
				}
			}
			return 20, nil
		}
		const accountText = "This account has named too many"
		const addressText = "account changes from your network"
		for _, c := range []struct {
			what    string
			address string
			want    int
			text    string
		}{
			{what: "an account at the extender", address: "192.0.2.10:40000", want: 5, text: accountText},
			{what: "the next account at the extender", address: "192.0.2.10:40001", want: 1, text: addressText},
			{what: "an account at a neighbor", address: "192.0.2.11:40000", want: 2, text: addressText},
		} {
			if got, err := until(c.address, strings.ReplaceAll(c.what, " ", "-")); got != c.want || err == nil || !strings.Contains(err.Error(), c.text) {
				t.Errorf("%s: %d emails, then %v; want %d, then %q", c.what, got, err, c.want, c.text)
			}
		}
	})
}

// A process that registers no connections has no snapshot of the directory
// until a sign-in loads it: the first sign-in through an extender already has
// the extender's budget.
func TestSignInLoadsTheExtenderDirectory(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		address := testExtenderCacheAddress("192.0.2.110", true)
		address.ActivateTime = now.Add(-time.Hour)
		extender := testExtenderCacheExtender(ctx, "signin", true, address)
		Testing_CreateNetwork(ctx, extender.NetworkId, "signinextender", server.NewId())
		Testing_ResetExtenderAddressCache()
		t.Cleanup(Testing_ResetExtenderAddressCache)

		clientSession := authAttemptTestSession(ctx, "192.0.2.110:40000")
		defer clientSession.Cancel()
		for i := range AttemptFailedCountThreshold {
			if _, allow := UserAuthAttempt(nil, clientSession); !allow {
				t.Fatalf("sign-in %d at the extender was refused", i+1)
			}
		}
	})
}
