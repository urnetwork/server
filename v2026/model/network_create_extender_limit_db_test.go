package model

// The sign-up budgets of a known extender (network_create_extender_limit.go). An
// extender carries many people's sign-ups from one address: it may make
// server.ExtenderAccountDailyLimit accounts a day, more than another address,
// the extenders of one source network and those of one owner have a budget
// together, and one that is withdrawn is an ordinary address again with what it
// made counted. The directory's snapshot is synthetic, but for the ban's test,
// and every address is a documentation address.

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// A UTC hour with the whole day ahead, for the clock of the counters in Redis.
var extenderSignupTestTime = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

// How many sign-ups, up to max, the address makes at now before one is refused,
// and the refusal.
func testSignupsUntilRefused(t testing.TB, ctx context.Context, ip string, now time.Time, settings *NetworkCreateSourceLimitSettings, max int) (int, error) {
	t.Helper()
	clientSession := regressionSession(ctx, netip.AddrPortFrom(netip.MustParseAddr(ip), 40000).String())
	defer clientSession.Cancel()
	for i := range max {
		if err := checkNetworkCreateRateLimit(ctx, clientSession, now, settings, networkCreateSignupPassword); err != nil {
			return i, err
		}
	}
	return max, nil
}

// Checks how many sign-ups each address makes before its refusal, in order.
// text is part of the refusal's, empty where none is wanted.
func testSignupsEach(t testing.TB, ctx context.Context, now time.Time, settings *NetworkCreateSourceLimitSettings, cases []extenderSignupTestCase) {
	t.Helper()
	for _, c := range cases {
		got, err := testSignupsUntilRefused(t, ctx, c.ip, now, settings, c.max)
		if got != c.want {
			t.Errorf("%s: %d sign-ups before the refusal, want %d", c.what, got, c.want)
		}
		if (err != nil) != (c.text != "") || err != nil && !(strings.HasPrefix(err.Error(), "429 ") && strings.Contains(err.Error(), c.text)) {
			t.Errorf("%s: refused with %v, want a 429 with %q", c.what, err, c.text)
		}
	}
}

type extenderSignupTestCase struct {
	what string
	ip   string
	max  int
	want int
	text string
}

const (
	extenderSignupAddressText = "from your network address"
	extenderSignupRangeText   = "address range"
)

func extenderSignupTestRetryAfter(t testing.TB, err error) int {
	t.Helper()
	var retryAfter interface{ RetryAfterSeconds() int }
	if !errors.As(err, &retryAfter) {
		t.Fatalf("the refusal %v carries no retry hint", err)
	}
	return retryAfter.RetryAfterSeconds()
}

// The admitted sign-ups a hash tag's long window counts at now.
func extenderSignupTestLongCount(t testing.TB, ctx context.Context, tag string, now time.Time, settings *NetworkCreateSourceLimitSettings) int64 {
	t.Helper()
	_, _, longKey, _ := networkCreateSourceKeys(tag, now, settings)
	return redisCount(t, ctx, longKey)
}

// The root cause: the sixth person of a day who signed up behind an extender was
// refused for the five before, and then the fan-out of the limits on connections
// set how many may. With the production budgets a known extender's address makes
// the 20 accounts a day of its own number, in one hour too, and is then refused
// with the 429 any address gets. Another address of its /24 has its own five, and
// so has a stranger.
func TestNetworkCreateThroughAnExtenderHasItsOwnNumber(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testKnownExtenders("192.0.2.10", "2001:db8:80::10")()
		settings := DefaultNetworkCreateSourceLimitSettings()
		testSignupsEach(t, ctx, extenderSignupTestTime, settings, []extenderSignupTestCase{
			{what: "an extender", ip: "192.0.2.10", max: 200, want: 20, text: extenderSignupAddressText},
			{what: "another address of its /24", ip: "192.0.2.100", max: 200, want: NetworkCreateDailyLimit, text: extenderSignupAddressText},
			{what: "a temporary address of an ipv6 extender", ip: "2001:db8:80::9e:1", max: 200, want: 20, text: extenderSignupAddressText},
			{what: "a stranger", ip: "198.51.100.10", max: 200, want: NetworkCreateDailyLimit, text: extenderSignupAddressText},
		})
		if count := networkCreateAttemptRowCount(t, ctx); count != 50 {
			t.Errorf("%d sign-ups recorded, want the 50 admitted", count)
		}
	})
}

// With the number of an ordinary address an extender is an address as any other.
func TestNetworkCreateWithTheOrdinaryNumberTakesAnExtenderForAnAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testKnownExtenders("192.0.2.10")()
		settings := DefaultNetworkCreateSourceLimitSettings()
		settings.ExtenderAddressLimit = NetworkCreateDailyLimit
		settings.ShortLimit = 3
		testSignupsEach(t, ctx, extenderSignupTestTime, settings, []extenderSignupTestCase{
			{what: "an extender", ip: "192.0.2.10", max: 10, want: 3, text: extenderSignupRangeText},
		})
	})
}

// The known extenders of one /24 make together what one of them may, in an hour
// and in a day, and a refusal by that budget is recorded nowhere. The /24's
// other addresses keep the budget they had: an extender counts there with no
// more than an ordinary address could make.
func TestNetworkCreateExtendersOfOneRangeShareABudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		owner := server.NewId()
		defer testing_setKnownExtenderOwners(map[netip.Addr]server.Id{
			netip.MustParseAddr("192.0.2.10"):    owner,
			netip.MustParseAddr("192.0.2.18"):    owner,
			netip.MustParseAddr("192.0.2.26"):    server.NewId(),
			netip.MustParseAddr("198.51.100.10"): server.NewId(),
		})()
		settings := DefaultNetworkCreateSourceLimitSettings()
		settings.ShortLimit = 12
		settings.LongLimit = 12
		settings.ExtenderAddressLimit = 8
		settings.ExtenderShortLimit = 14
		settings.ExtenderLongLimit = 16
		hour0, hour1 := extenderSignupTestTime, extenderSignupTestTime.Add(time.Hour)
		ownerTag := networkCreateExtenderOwnerTag(owner)

		testSignupsEach(t, ctx, hour0, settings, []extenderSignupTestCase{
			{what: "an extender", ip: "192.0.2.10", max: 20, want: 8, text: extenderSignupAddressText},
			{what: "the /24's second extender", ip: "192.0.2.18", max: 20, want: 6, text: extenderSignupRangeText},
			{what: "the /24's third extender", ip: "192.0.2.26", max: 20, want: 0, text: extenderSignupRangeText},
			{what: "an extender of another /24", ip: "198.51.100.10", max: 20, want: 8, text: extenderSignupAddressText},
		})
		// three past an ordinary address's five and one more; the range's
		// refusal of a second was given back
		if count := extenderSignupTestLongCount(t, ctx, ownerTag, hour0, settings); count != 4 {
			t.Errorf("the owner's budget counts %d sign-ups, want 4", count)
		}
		if count := networkCreateAttemptRowCount(t, ctx); count != 22 {
			t.Errorf("%d sign-ups recorded, want the 22 admitted", count)
		}

		testSignupsEach(t, ctx, hour1, settings, []extenderSignupTestCase{
			{what: "the /24's third extender an hour later", ip: "192.0.2.26", max: 20, want: 2, text: extenderSignupRangeText},
			// ten from the two extenders and two from the third are counted
			{what: "another address of the /24", ip: "192.0.2.100", max: 20, want: 0, text: extenderSignupRangeText},
		})
		if count := extenderSignupTestLongCount(t, ctx, networkCreateSourceNetworkTag(netip.MustParseAddr("192.0.2.10"), settings), hour1, settings); count != 12 {
			t.Errorf("the /24 counts %d sign-ups for its other addresses, want 12", count)
		}
	})
}

// Whoever runs extenders in many networks has one budget for what they make past
// the ordinary five: once it is used up each of them has the five of any
// address, with the 429 that says so. Another owner's extender isn't affected,
// and the next UTC day has a new budget.
func TestNetworkCreateExtendersOfOneOwnerShareABudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		owner := server.NewId()
		defer testing_setKnownExtenderOwners(map[netip.Addr]server.Id{
			netip.MustParseAddr("192.0.2.10"):    owner,
			netip.MustParseAddr("198.51.100.10"): owner,
			netip.MustParseAddr("2001:db8::10"):  owner,
			netip.MustParseAddr("203.0.113.10"):  server.NewId(),
		})()
		settings := DefaultNetworkCreateSourceLimitSettings()
		settings.ExtenderAddressLimit = 12
		settings.ExtenderOwnerLimit = 10
		testSignupsEach(t, ctx, extenderSignupTestTime, settings, []extenderSignupTestCase{
			{what: "an owner's extender", ip: "192.0.2.10", max: 20, want: 12, text: extenderSignupAddressText},
			{what: "their second extender", ip: "198.51.100.10", max: 20, want: 8, text: extenderSignupAddressText},
			{what: "their third extender", ip: "2001:db8::10", max: 20, want: NetworkCreateDailyLimit, text: extenderSignupAddressText},
			{what: "another owner's extender", ip: "203.0.113.10", max: 20, want: 12, text: extenderSignupAddressText},
		})
		_, err := testSignupsUntilRefused(t, ctx, "2001:db8::10", extenderSignupTestTime, settings, 1)
		// from 10:00 to midnight
		if seconds := extenderSignupTestRetryAfter(t, err); seconds != 14*3600 {
			t.Errorf("the owner's refusal says retry after %d seconds, want %d", seconds, 14*3600)
		}
		if count := networkCreateAttemptRowCount(t, ctx); count != 37 {
			t.Errorf("%d sign-ups recorded, want the 37 admitted", count)
		}
		testSignupsEach(t, ctx, extenderSignupTestTime.Add(24*time.Hour), settings, []extenderSignupTestCase{
			{what: "their third extender the next day", ip: "2001:db8::10", max: 20, want: 7, text: extenderSignupAddressText},
		})
	})
}

// Without its owner's budget an extender has the ordinary five; without its
// network's it goes on, as any address does.
func TestNetworkCreateThroughAnExtenderWhenABudgetCantBeRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		owner := server.NewId()
		defer testing_setKnownExtenderOwners(map[netip.Addr]server.Id{
			netip.MustParseAddr("192.0.2.10"):    owner,
			netip.MustParseAddr("198.51.100.10"): server.NewId(),
			netip.MustParseAddr("203.0.113.10"):  server.NewId(),
		})()
		settings := DefaultNetworkCreateSourceLimitSettings()
		// not a number, which the script can't read
		breakCounter := func(tag string) {
			_, _, longKey, _ := networkCreateSourceKeys(tag, extenderSignupTestTime, settings)
			server.Redis(ctx, func(r server.RedisClient) {
				if err := r.LPush(ctx, longKey, "x").Err(); err != nil {
					t.Fatal(err)
				}
			})
		}
		breakCounter(networkCreateExtenderOwnerTag(owner))
		breakCounter(networkCreateExtenderNetworkTag(netip.MustParseAddr("198.51.100.10"), settings))
		testSignupsEach(t, ctx, extenderSignupTestTime, settings, []extenderSignupTestCase{
			{what: "an extender without its owner's budget", ip: "192.0.2.10", max: 20, want: NetworkCreateDailyLimit, text: extenderSignupAddressText},
			{what: "an extender without its network's", ip: "198.51.100.10", max: 20, want: 20},
		})
		settings.ExtenderOwnerLimit = 0
		testSignupsEach(t, ctx, extenderSignupTestTime, settings, []extenderSignupTestCase{
			{what: "an extender whose owner has none", ip: "203.0.113.10", max: 20, want: NetworkCreateDailyLimit, text: extenderSignupAddressText},
		})
	})
}

// An extender that is withdrawn is an ordinary address at once, and what it made
// in the running day counts: one that made more than five is refused until all
// but four of them are a day old, and one that made fewer has the rest.
func TestNetworkCreateCountsWhatAnExtenderMadeOnceItIsWithdrawn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultNetworkCreateSourceLimitSettings()
		settings.ExtenderAddressLimit = 40
		settings.ExtenderShortLimit = 40
		settings.ExtenderLongLimit = 40
		restore := testKnownExtenders("192.0.2.10", "192.0.2.18")
		testSignupsEach(t, ctx, extenderSignupTestTime, settings, []extenderSignupTestCase{
			{what: "a busy extender", ip: "192.0.2.10", max: 30, want: 30},
			{what: "a quiet extender", ip: "192.0.2.18", max: 3, want: 3},
		})
		restore()
		defer testKnownExtenders()()

		// the busy one's sign-ups, a minute apart, the last of them now
		addressHash := server.ClientIpHashForAddr(netip.MustParseAddr("192.0.2.10"))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_create_attempt
				SET create_time = (now() AT TIME ZONE 'UTC') - interval '1 minute' * (30 - ordered.i)
				FROM (
					SELECT network_create_attempt_id, row_number() OVER (ORDER BY create_time, network_create_attempt_id) AS i
					FROM network_create_attempt
					WHERE client_address_hash = $1
				) ordered
				WHERE ordered.network_create_attempt_id = network_create_attempt.network_create_attempt_id
			`, addressHash[:]))
		})
		testSignupsEach(t, ctx, extenderSignupTestTime, settings, []extenderSignupTestCase{
			{what: "the busy one withdrawn", ip: "192.0.2.10", max: 10, want: 0, text: extenderSignupAddressText},
			{what: "the quiet one withdrawn", ip: "192.0.2.18", max: 10, want: 2, text: extenderSignupAddressText},
		})
		_, err := testSignupsUntilRefused(t, ctx, "192.0.2.10", extenderSignupTestTime, settings, 1)
		// the 26th of the 30 leaves the day four minutes before the last
		want := int((NetworkCreateDailyWindow - 4*time.Minute) / time.Second)
		if seconds := extenderSignupTestRetryAfter(t, err); seconds < want-60 || want < seconds {
			t.Errorf("the withdrawn extender's refusal says retry after %d seconds, want %d", seconds, want)
		}
	})
}

// People sign up through an extender of the directory, past an ordinary
// address's five. Once its network is banned and the directory is read again,
// the next is refused.
func TestNetworkCreateThroughAnExtenderEndsWithItsNetworksBan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		address := testExtenderCacheAddress("192.0.2.120", true)
		address.ActivateTime = server.NowUtc()
		extender := testKnownExtender(ctx, "signup-extender", true, address)
		Testing_ResetExtenderAddressCache()
		t.Cleanup(Testing_ResetExtenderAddressCache)

		if owner, known := knownExtenderOwnerLoaded(netip.MustParseAddr("192.0.2.120")); !known || owner != extender.NetworkId {
			t.Fatalf("the extender's owner is %s/%t, want %s", owner, known, extender.NetworkId)
		}
		for i := range NetworkCreateDailyLimit + 2 {
			clientSession := regressionSession(ctx, "192.0.2.120:40000")
			mustSeedphraseCreate(t, clientSession, fmt.Sprintf("sign-up %d through the extender", i+1))
			clientSession.Cancel()
		}
		BanNetwork(ctx, extender.NetworkId, NetworkBanReasonHostedProxySmtp)
		Testing_RefreshExtenderAddressCache()
		clientSession := regressionSession(ctx, "192.0.2.120:40000")
		defer clientSession.Cancel()
		if _, err := seedphraseCreate(clientSession); err == nil || !strings.Contains(err.Error(), extenderSignupAddressText) {
			t.Fatalf("a sign-up through a banned network's extender: %v, want the address's 429", err)
		}
	})
}

// The counters name how each sign-up through an extender ended and which budget
// was used up, and leave out every other address's.
func TestExtenderSignupCounters(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		owner := server.NewId()
		defer testing_setKnownExtenderOwners(map[netip.Addr]server.Id{
			netip.MustParseAddr("192.0.2.10"):    owner,
			netip.MustParseAddr("198.51.100.10"): owner,
			netip.MustParseAddr("198.51.100.18"): owner,
		})()
		read := func() map[string]float64 {
			counts := map[string]float64{}
			for _, result := range []string{extenderSignupCreated, extenderSignupRefusedAttempts, extenderSignupRefusedAddress, extenderSignupRefusedRange, extenderSignupRefusedOwner} {
				counts[result] = testutil.ToFloat64(extenderSignupsCounter.WithLabelValues(result))
			}
			for _, limit := range []string{extenderSignupLimitAddress, extenderSignupLimitRange, extenderSignupLimitOwner} {
				counts[limit] = testutil.ToFloat64(extenderSignupLimitsReachedCounter.WithLabelValues(limit))
			}
			return counts
		}
		before := read()

		settings := DefaultNetworkCreateSourceLimitSettings()
		settings.ExtenderAddressLimit = 7
		settings.ExtenderShortLimit = 7
		settings.ExtenderLongLimit = 7
		settings.ExtenderOwnerLimit = 3
		testSignupsEach(t, ctx, extenderSignupTestTime, settings, []extenderSignupTestCase{
			// uses up its own budget and its range's
			{what: "the first extender", ip: "192.0.2.10", max: 20, want: 7, text: extenderSignupAddressText},
			// and this one the owner's
			{what: "the second extender", ip: "198.51.100.10", max: 20, want: 6, text: extenderSignupAddressText},
			// one more in its range, which it uses up
			{what: "the third extender", ip: "198.51.100.18", max: 20, want: 1, text: extenderSignupRangeText},
			{what: "a stranger", ip: "203.0.113.10", max: 20, want: 5, text: extenderSignupAddressText},
		})
		attempts := authAttemptTestSession(ctx, "192.0.2.10:40000")
		defer attempts.Cancel()
		for range 20*AttemptFailedCountThreshold - 1 {
			if _, allow := userAuthCreateAttempt(nil, attempts); !allow {
				t.Fatal("an attempt was refused before the budget's end")
			}
		}
		if _, allow := userAuthCreateAttempt(nil, attempts); allow {
			t.Fatal("the attempt after the budget's end was admitted")
		}
		for _, address := range []string{"198.51.100.18:40000", "203.0.113.10:40000"} {
			clientSession := regressionSession(ctx, address)
			NoteExtenderSignupCreated(clientSession)
			clientSession.Cancel()
		}

		after := read()
		for name, want := range map[string]float64{
			extenderSignupCreated:         1,
			extenderSignupRefusedAttempts: 1,
			extenderSignupRefusedAddress:  1,
			extenderSignupRefusedRange:    1,
			extenderSignupRefusedOwner:    1,
			extenderSignupLimitAddress:    1,
			extenderSignupLimitRange:      2,
			extenderSignupLimitOwner:      1,
		} {
			if got := after[name] - before[name]; got != want {
				t.Errorf("%s counted %v, want %v", name, got, want)
			}
		}
	})
}
