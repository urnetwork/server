package model

// The dead-hop bench (verify_dead_hop.go) against the test environment's
// Postgres and Redis: the probe that lets a provider come back, one per slot
// however many draws race for it, and given back when an outage swallowed it; a
// refresh that fails, that races another one, or that follows a Redis loss or a
// release without the bench times; the gauges; and the Wilson inputs, which the
// bench reads but never writes. Identities are synthetic.

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/server/v2026"
)

func testVerifyDeadHopMembers(ctx context.Context) map[string]bool {
	return testVerifyCohortMembers(ctx, verifyDeadHopKey)
}

// Lets the next draw refresh, as the marker's lapse does.
func testVerifyDeadHopRefreshDue(ctx context.Context) {
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.Del(ctx, verifyDeadHopRefreshKey).Err())
	})
}

// Holds the marker, so no draw refreshes.
func testVerifyDeadHopRefreshHeld(ctx context.Context) {
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.Set(ctx, verifyDeadHopRefreshKey, 1, time.Hour).Err())
	})
}

// The bench as Redis holds it, with the probe slots of the given providers.
type testVerifyDeadHopStored struct {
	Members  map[string]bool
	Benched  map[string]string
	Released map[string]string
	State    map[string]string
	Slots    map[string]string
}

func testVerifyDeadHopRead(ctx context.Context, clientIds ...server.Id) testVerifyDeadHopStored {
	stored := testVerifyDeadHopStored{Members: testVerifyDeadHopMembers(ctx), Slots: map[string]string{}}
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		stored.Benched, err = r.HGetAll(ctx, verifyDeadHopBenchedKey).Result()
		server.Raise(err)
		stored.Released, err = r.HGetAll(ctx, verifyDeadHopReleasedKey).Result()
		server.Raise(err)
		stored.State, err = r.HGetAll(ctx, verifyDeadHopStateKey).Result()
		server.Raise(err)
		for _, clientId := range clientIds {
			slot, err := r.Get(ctx, verifyDeadHopProbeKey(clientId.String())).Result()
			if errors.Is(err, redis.Nil) {
				continue
			}
			server.Raise(err)
			stored.Slots[clientId.String()] = slot
		}
	})
	return stored
}

// Every key of the bench is in one cluster slot: a slot is the hash of the text
// between the first braces of a key, or of the whole key without them. A script
// or a transaction over keys of several slots fails on Main's cluster, which the
// test environment's single Redis does not show.
func TestVerifyDeadHopKeysShareOneClusterSlot(t *testing.T) {
	hashed := func(key string) string {
		if _, rest, ok := strings.Cut(key, "{"); ok {
			if tag, _, ok := strings.Cut(rest, "}"); ok && tag != "" {
				return tag
			}
		}
		return key
	}
	for _, key := range []string{verifyDeadHopBenchedKey, verifyDeadHopReleasedKey, verifyDeadHopStateKey} {
		if hashed(key) != hashed(verifyDeadHopKey) {
			t.Errorf("%s hashes %q, the set %q", key, hashed(key), hashed(verifyDeadHopKey))
		}
	}
}

// A benched provider gets one probe per interval and nothing else. One that
// confirms ends its bench: the provider is drawn like the rest again. One that
// does not leaves it on the bench. In the cohort draw and in the uniform draw.
func TestVerifyDeadHopProbeAndRecovery(t *testing.T) {
	for _, cohort := range []bool{true, false} {
		server.DefaultTestEnv().Run(t, func(t testing.TB) {
			ctx := context.Background()
			settings := DefaultVerifySettings()
			if cohort {
				settings = testVerifyCohortSettings(8, 16)
				testVerifyCohortSetEpoch(ctx, 7)
			}
			providers, _ := testVerifyCohortProviders(ctx, settings, 4)
			dead, live := providers[0], providers[1:]
			now := server.NowUtc()
			testVerifyDeadHopTrailsWork(ctx, settings, now, now.Add(20*time.Hour))
			testVerifyDeadHopHistory(ctx, settings, dead, 60, 0, now)
			for _, provider := range live {
				testVerifyDeadHopHistory(ctx, settings, provider, 60, 56, now)
			}
			probes := testutil.ToFloat64(verifyDeadHopProbes)
			outcomes := func() map[string]float64 {
				counts := map[string]float64{}
				for _, outcome := range []string{verifyDeadHopProbeConfirmed, verifyDeadHopProbeMissed, verifyDeadHopProbeReturned} {
					counts[outcome] = testutil.ToFloat64(verifyDeadHopProbeOutcomes.WithLabelValues(outcome))
				}
				return counts
			}
			before := outcomes()

			refreshVerifyDeadHop(ctx, now, settings)
			testVerifyDeadHopRefreshHeld(ctx)
			if counts := testVerifyDeadHopDraws(t, ctx, settings, 60); counts[dead] != 0 {
				t.Fatalf("cohort=%t: a provider just benched was drawn %d times: %v", cohort, counts[dead], counts)
			}
			slotLapses := func() {
				server.Redis(ctx, func(r server.RedisClient) {
					server.Raise(r.Del(ctx, verifyDeadHopProbeKey(dead.String())).Err())
				})
			}
			// the slot lapses twice: a probe that misses, and one that confirms
			slotLapses()
			if counts := testVerifyDeadHopDraws(t, ctx, settings, 120); counts[dead] != 1 {
				t.Fatalf("cohort=%t: the provider was drawn %d times in a probe interval, want its one probe: %v", cohort, counts[dead], counts)
			}
			if benched, _, left := refreshVerifyDeadHop(ctx, now.Add(9*time.Hour), settings); benched != 1 || left != 0 {
				t.Fatalf("cohort=%t: after a missed probe %d are benched, %d left", cohort, benched, left)
			}
			slotLapses()
			if counts := testVerifyDeadHopDraws(t, ctx, settings, 120); counts[dead] != 1 {
				t.Fatalf("cohort=%t: after its probe interval the provider was drawn %d times, want one probe: %v", cohort, counts[dead], counts)
			}
			UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{testVerifyDeadHopRow(settings, dead, now.Add(17*time.Hour), 1, 1)})
			if benched, _, left := refreshVerifyDeadHop(ctx, now.Add(18*time.Hour), settings); benched != 0 || left != 1 {
				t.Fatalf("cohort=%t: after a confirmed probe %d are benched, %d left", cohort, benched, left)
			}
			counts := testVerifyDeadHopDraws(t, ctx, settings, 120)
			if counts[dead] < 5 {
				t.Fatalf("cohort=%t: a provider that left the bench was drawn %d of 120 times: %v", cohort, counts[dead], counts)
			}
			testVerifyDeadHopLiveDrawn(t, live, counts)
			stored := testVerifyDeadHopRead(ctx)
			if len(stored.Benched) != 0 || stored.Released[dead.String()] != strconv.FormatInt(now.Add(18*time.Hour).UnixMilli(), 10) {
				t.Fatalf("cohort=%t: bench times %v, release times %v", cohort, stored.Benched, stored.Released)
			}

			after := outcomes()
			if drawn := testutil.ToFloat64(verifyDeadHopProbes) - probes; drawn != 2 {
				t.Errorf("cohort=%t: %v probes counted, want 2", cohort, drawn)
			}
			for outcome, want := range map[string]float64{verifyDeadHopProbeConfirmed: 1, verifyDeadHopProbeMissed: 1, verifyDeadHopProbeReturned: 0} {
				if got := after[outcome] - before[outcome]; got != want {
					t.Errorf("cohort=%t: %v probes %s, want %v", cohort, got, outcome, want)
				}
			}
		})
	}
}

// However many draws race for a due probe, one of them gets it. The only
// provider is benched, so every other draw finds nobody.
func TestVerifyDeadHopProbeOncePerRace(t *testing.T) {
	for _, cohort := range []bool{true, false} {
		server.DefaultTestEnv().Run(t, func(t testing.TB) {
			ctx := context.Background()
			settings := DefaultVerifySettings()
			if cohort {
				settings = testVerifyCohortSettings(8, 16)
				testVerifyCohortSetEpoch(ctx, 7)
			}
			providers, _ := testVerifyCohortProviders(ctx, settings, 1)
			testVerifyDeadHopRefreshHeld(ctx)
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.SAdd(ctx, verifyDeadHopKey, providers[0].String()).Err())
			})
			for round := range 2 {
				const draws = 16
				start := make(chan struct{})
				drawn := make(chan *server.Id, draws)
				var group sync.WaitGroup
				for range draws {
					group.Go(func() {
						<-start
						nextHop, _ := SampleVerifyNextHop(ctx, nil, settings)
						drawn <- nextHop
					})
				}
				close(start)
				group.Wait()
				close(drawn)
				probes := 0
				for nextHop := range drawn {
					if nextHop != nil {
						probes += 1
					}
				}
				if probes != 1 {
					t.Fatalf("cohort=%t round %d: %d of %d racing draws took the probe, want one", cohort, round, probes, draws)
				}
				server.Redis(ctx, func(r server.RedisClient) {
					server.Raise(r.Del(ctx, verifyDeadHopProbeKey(providers[0].String())).Err())
				})
			}
		})
	}
}

// While the last two complete periods are an outage no draw takes a probe, in
// the cohort draw and in the uniform draw. Once they are not, a due probe is
// drawn again.
func TestVerifyDeadHopOutageHoldsProbesBack(t *testing.T) {
	for _, cohort := range []bool{true, false} {
		server.DefaultTestEnv().Run(t, func(t testing.TB) {
			ctx := context.Background()
			settings := DefaultVerifySettings()
			if cohort {
				settings = testVerifyCohortSettings(8, 16)
				testVerifyCohortSetEpoch(ctx, 7)
			}
			providers, _ := testVerifyCohortProviders(ctx, settings, 4)
			dead, live := providers[0], providers[1:]
			now := server.NowUtc()
			testVerifyDeadHopTrailsWork(ctx, settings, now, now.Add(-2*time.Hour))
			testVerifyDeadHopHistory(ctx, settings, dead, 60, 0, now.Add(-3*time.Hour))
			testVerifyDeadHopRefreshHeld(ctx)
			if benched, entered, _ := refreshVerifyDeadHop(ctx, now.Add(-2*time.Hour), settings); benched != 1 || entered != 1 {
				t.Fatalf("cohort=%t: %d benched, %d in", cohort, benched, entered)
			}
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.Del(ctx, verifyDeadHopProbeKey(dead.String())).Err())
			})

			// two hours without a draw of a provider that works
			refreshVerifyDeadHop(ctx, now, settings)
			if state := testVerifyDeadHopRead(ctx).State; state["outage"] != "1" {
				t.Fatalf("cohort=%t: two periods without draws are not an outage: %v", cohort, state)
			}
			counts := testVerifyDeadHopDraws(t, ctx, settings, 60)
			if counts[dead] != 0 || len(testVerifyDeadHopRead(ctx, dead).Slots) != 0 {
				t.Fatalf("cohort=%t: an outage took a probe: %v", cohort, counts)
			}
			testVerifyDeadHopLiveDrawn(t, live, counts)
			if outage := testutil.ToFloat64(verifyDeadHopOutage); outage != 1 {
				t.Fatalf("cohort=%t: the outage gauge reads %v", cohort, outage)
			}

			testVerifyDeadHopTrailsWork(ctx, settings, now, now)
			refreshVerifyDeadHop(ctx, now, settings)
			if counts := testVerifyDeadHopDraws(t, ctx, settings, 120); counts[dead] != 1 {
				t.Fatalf("cohort=%t: after the outage the provider was drawn %d times, want the probe it was due: %v", cohort, counts[dead], counts)
			}
			if outage := testutil.ToFloat64(verifyDeadHopOutage); outage != 0 {
				t.Fatalf("cohort=%t: after the outage its gauge reads %v", cohort, outage)
			}
		})
	}
}

// A probe is settled once its period and the next are complete. One sent in an
// outage, or that no assignment was recorded of, gives its slot back, so the
// provider's next probe is due at once; one that missed keeps the slot for the
// rest of its interval; a newer one and a slot without a probe are left alone.
func TestVerifyDeadHopSettlesProbes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
		// the trails work, but for an outage from 06:00 to 08:00
		clientId := server.NewId()
		rows := []*VerifyProviderStatsRow{}
		for at := now.Add(-26 * time.Hour); !now.Before(at); at = at.Add(settings.StatsPeriod) {
			confirmations := int64(58)
			if 6 <= at.Hour() && at.Hour() < 8 && at.Day() == now.Day() {
				confirmations = 0
			}
			rows = append(rows, testVerifyDeadHopRow(settings, clientId, at, 60, confirmations))
		}
		UpsertVerifyProviderStats(ctx, rows)
		unixMillis := func(at time.Time) string {
			return strconv.FormatInt(at.UnixMilli(), 10)
		}
		cases := []struct {
			name string
			slot string
			// when its assignment was recorded, before now
			assignedAgo time.Duration
			want        string
		}{
			{name: "missed", slot: unixMillis(now.Add(-3*time.Hour + time.Minute)), assignedAgo: 3*time.Hour - time.Minute, want: verifyDeadHopProbeSettled},
			{name: "missed over a period's end", slot: unixMillis(now.Add(-3 * time.Hour)), assignedAgo: 3*time.Hour + time.Second, want: verifyDeadHopProbeSettled},
			{name: "no assignment of it", slot: unixMillis(now.Add(-3 * time.Hour))},
			{name: "an assignment of an earlier probe", slot: unixMillis(now.Add(-3 * time.Hour)), assignedAgo: 3*time.Hour + settings.StatsPeriod + time.Second},
			{name: "in an outage", slot: unixMillis(now.Add(-5 * time.Hour)), assignedAgo: 5 * time.Hour},
			{name: "in an outage's first period", slot: unixMillis(now.Add(-6 * time.Hour)), assignedAgo: 6 * time.Hour},
			{name: "in an outage's last period", slot: unixMillis(now.Add(-4*time.Hour - time.Second)), assignedAgo: 4*time.Hour + time.Second},
			{name: "two periods ago", slot: unixMillis(now.Add(-2 * settings.StatsPeriod)), assignedAgo: 2 * settings.StatsPeriod, want: verifyDeadHopProbeSettled},
			{name: "its next period is not complete", slot: unixMillis(now.Add(-settings.StatsPeriod)), want: unixMillis(now.Add(-settings.StatsPeriod))},
			{name: "no probe since the bench", slot: verifyDeadHopProbeSettled, want: verifyDeadHopProbeSettled},
			{name: "a release without probe times", slot: "1", want: "1"},
			{name: "a slot that is due"},
		}
		clientIds := make([]server.Id, len(cases))
		for i, c := range cases {
			clientIds[i] = testVerifyDeadHopId(i)
			if c.assignedAgo != 0 {
				UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{testVerifyDeadHopRow(settings, clientIds[i], now.Add(-c.assignedAgo), 1, 0)})
			}
		}
		server.Redis(ctx, func(r server.RedisClient) {
			for i, c := range cases {
				server.Raise(r.SAdd(ctx, verifyDeadHopKey, clientIds[i].String()).Err())
				server.Raise(r.HSet(ctx, verifyDeadHopBenchedKey, clientIds[i].String(), now.Add(-20*time.Hour).UnixMilli()).Err())
				if c.slot != "" {
					server.Raise(r.Set(ctx, verifyDeadHopProbeKey(clientIds[i].String()), c.slot, 5*time.Hour).Err())
				}
			}
		})
		missed := testutil.ToFloat64(verifyDeadHopProbeOutcomes.WithLabelValues(verifyDeadHopProbeMissed))
		returned := testutil.ToFloat64(verifyDeadHopProbeOutcomes.WithLabelValues(verifyDeadHopProbeReturned))
		for range 2 {
			if benched, _, _ := refreshVerifyDeadHop(ctx, now, settings); benched != len(cases) {
				t.Fatalf("%d of %d providers are benched", benched, len(cases))
			}
			slots := testVerifyDeadHopRead(ctx, clientIds...).Slots
			for i, c := range cases {
				if slot := slots[clientIds[i].String()]; slot != c.want {
					t.Errorf("%s: the slot holds %q, want %q", c.name, slot, c.want)
				}
			}
		}
		// each outcome once, however many refreshes see the slot
		if got := testutil.ToFloat64(verifyDeadHopProbeOutcomes.WithLabelValues(verifyDeadHopProbeMissed)) - missed; got != 3 {
			t.Errorf("%v probes missed, want 3", got)
		}
		if got := testutil.ToFloat64(verifyDeadHopProbeOutcomes.WithLabelValues(verifyDeadHopProbeReturned)) - returned; got != 5 {
			t.Errorf("%v probes returned, want 5", got)
		}
		server.Redis(ctx, func(r server.RedisClient) {
			ttl, err := r.TTL(ctx, verifyDeadHopProbeKey(clientIds[0].String())).Result()
			server.Raise(err)
			if ttl <= 0 || 5*time.Hour < ttl {
				t.Errorf("a missed probe's slot lapses in %s, want what was left of its interval", ttl)
			}
			// a slot another probe took since is not settled by the old one
			server.Raise(r.Set(ctx, verifyDeadHopProbeKey(clientIds[0].String()), "20", time.Hour).Err())
			settled, err := r.Eval(ctx, verifyDeadHopSettleScript, []string{verifyDeadHopProbeKey(clientIds[0].String())}, "10", 1, verifyDeadHopProbeSettled).Int()
			server.Raise(err)
			if slot, err := r.Get(ctx, verifyDeadHopProbeKey(clientIds[0].String())).Result(); settled != 0 || err != nil || slot != "20" {
				t.Errorf("settling an older probe changed a newer one's slot: %d, %q, %v", settled, slot, err)
			}
		})
	})
}

// Past the cap the rule leaves providers in the draw and says so: the gauges and
// the counter, at the refresh and at any process's next draw.
func TestVerifyDeadHopCapIsCounted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		providers, _ := testVerifyCohortProviders(ctx, settings, 7)
		now := server.NowUtc()
		testVerifyDeadHopTrailsWork(ctx, settings, now, now)
		for _, provider := range providers[:5] {
			testVerifyDeadHopHistory(ctx, settings, provider, 60, 0, now)
		}
		for _, provider := range providers[5:] {
			testVerifyDeadHopHistory(ctx, settings, provider, 60, 56, now)
		}
		// a provider outside the eligible set takes none of the cap
		testVerifyDeadHopHistory(ctx, settings, testVerifyDeadHopId(0), 60, 0, now)
		held := testutil.ToFloat64(verifyDeadHopCapHeld)

		gauges := func() map[string]float64 {
			testVerifyDeadHopDraws(t, ctx, settings, 1)
			values := map[string]float64{}
			for name, gauge := range map[string]prometheus.Gauge{
				"benched": verifyDeadHopBenched, "cohort_benched": verifyDeadHopCohortBenched, "cohort_limit": verifyDeadHopCohortLimit,
				"cap_reached": verifyDeadHopCapReached, "outage": verifyDeadHopOutage,
			} {
				values[name] = testutil.ToFloat64(gauge)
			}
			return values
		}
		gauges()
		if got, want := gauges(), (map[string]float64{"benched": 4, "cohort_benched": 3, "cohort_limit": 3, "cap_reached": 1, "outage": 0}); !reflect.DeepEqual(got, want) {
			t.Fatalf("gauges %v, want %v", got, want)
		}
		if got := testutil.ToFloat64(verifyDeadHopCapHeld) - held; got != 2 {
			t.Fatalf("%v providers held by the cap, want 2", got)
		}
		members := testVerifyDeadHopMembers(ctx)
		counts := testVerifyDeadHopDraws(t, ctx, settings, 200)
		for _, provider := range providers {
			if drawn := 0 < counts[provider]; drawn == members[provider.String()] {
				t.Errorf("a provider was drawn %d times, benched %t", counts[provider], members[provider.String()])
			}
		}

		// two of the held providers confirm: the cap is not reached any more
		for _, provider := range providers[:5] {
			if !members[provider.String()] {
				testVerifyDeadHopHistory(ctx, settings, provider, 60, 56, now)
			}
		}
		testVerifyDeadHopRefreshDue(ctx)
		gauges()
		if got, want := gauges(), (map[string]float64{"benched": 4, "cohort_benched": 3, "cohort_limit": 3, "cap_reached": 0, "outage": 0}); !reflect.DeepEqual(got, want) {
			t.Fatalf("gauges %v, want %v", got, want)
		}
	})
}

// With an unknown settlement epoch no draw assigns anyone, and no refresh
// benches anyone; the bench there is stands.
func TestVerifyDeadHopUnknownEpochBenchesNobody(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := testVerifyCohortSettings(8, 16)
		now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
		testVerifyDeadHopTrailsWork(ctx, settings, now, now.Add(2*time.Hour))
		first, second := testVerifyDeadHopId(0), testVerifyDeadHopId(1)
		UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{testVerifyDeadHopRow(settings, first, now.Add(-time.Hour), 20, 0)})
		if benched, _, _ := refreshVerifyDeadHop(ctx, now, settings); benched != 0 {
			t.Fatalf("an unknown epoch benched %d", benched)
		}
		testVerifyCohortSetEpoch(ctx, 7)
		if benched, _, _ := refreshVerifyDeadHop(ctx, now, settings); benched != 1 {
			t.Fatalf("epoch 7 benched %d, want 1", benched)
		}
		UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{testVerifyDeadHopRow(settings, second, now, 20, 0)})
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, stEpochSummaryRedisKey(settings.CohortDeploymentKey)).Err())
		})
		if benched, entered, left := refreshVerifyDeadHop(ctx, now.Add(time.Hour), settings); benched != 1 || entered != 0 || left != 0 {
			t.Fatalf("an epoch that became unknown left %d benched (%d in, %d out), want the 1 there was", benched, entered, left)
		}
	})
}

// Draws refresh once per refresh interval, and a bench that is turned off
// neither refreshes nor filters.
func TestVerifyDeadHopRefreshCadenceAndOff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		providers, _ := testVerifyCohortProviders(ctx, settings, 3)
		now := server.NowUtc()
		testVerifyDeadHopTrailsWork(ctx, settings, now, now)

		// the first draw refreshes and holds the marker for the interval
		testVerifyDeadHopDraws(t, ctx, settings, 1)
		server.Redis(ctx, func(r server.RedisClient) {
			ttl, err := r.TTL(ctx, verifyDeadHopRefreshKey).Result()
			server.Raise(err)
			if ttl <= 0 || settings.DeadHopRefreshInterval < ttl {
				t.Fatalf("refresh marker ttl %s, want at most %s", ttl, settings.DeadHopRefreshInterval)
			}
		})
		// a provider that goes dead inside the interval waits for the next refresh
		testVerifyDeadHopHistory(ctx, settings, providers[0], 60, 0, now)
		testVerifyDeadHopDraws(t, ctx, settings, 10)
		if testVerifyDeadHopMembers(ctx)[providers[0].String()] {
			t.Fatal("a draw refreshed while the marker was held")
		}
		testVerifyDeadHopRefreshDue(ctx)
		testVerifyDeadHopDraws(t, ctx, settings, 1)
		if !testVerifyDeadHopMembers(ctx)[providers[0].String()] {
			t.Fatal("the draw after the marker lapsed did not refresh")
		}
		server.Redis(ctx, func(r server.RedisClient) {
			for _, key := range []string{verifyDeadHopKey, verifyDeadHopBenchedKey, verifyDeadHopStateKey} {
				ttl, err := r.TTL(ctx, key).Result()
				server.Raise(err)
				if ttl <= 0 || verifyDeadHopTtl(settings) < ttl {
					t.Errorf("%s lapses in %s, want at most %s", key, ttl, verifyDeadHopTtl(settings))
				}
			}
		})

		// off: no refresh and no filter, whatever the set holds
		off := DefaultVerifySettings()
		off.DeadHopAssignments = 0
		testVerifyDeadHopRefreshDue(ctx)
		counts := testVerifyDeadHopDraws(t, ctx, off, 120)
		if counts[providers[0]] < 5 {
			t.Fatalf("a bench turned off still held a provider back: drawn %d of 120: %v", counts[providers[0]], counts)
		}
		server.Redis(ctx, func(r server.RedisClient) {
			exists, err := r.Exists(ctx, verifyDeadHopRefreshKey).Result()
			server.Raise(err)
			if exists != 0 {
				t.Fatal("a bench turned off took the refresh marker")
			}
		})
	})
}

// A refresh that cannot read the rows is counted and logged, keeps the last
// bench whole, and never fails the draw.
func TestVerifyDeadHopFailedRefreshKeepsTheLastBench(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		providers, _ := testVerifyCohortProviders(ctx, settings, 2)
		dead, live := providers[0], providers[1]
		now := server.NowUtc()
		testVerifyDeadHopTrailsWork(ctx, settings, now, now)
		testVerifyDeadHopHistory(ctx, settings, dead, 60, 0, now)
		testVerifyDeadHopDraws(t, ctx, settings, 1)
		before := testVerifyDeadHopRead(ctx, dead)
		if !before.Members[dead.String()] {
			t.Fatal("the first draw did not bench the dead provider")
		}
		failed := testutil.ToFloat64(verifyDeadHopRefreshes.WithLabelValues("failed"))

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE verify_provider_stats RENAME TO verify_provider_stats_hidden`))
		})
		testVerifyDeadHopRefreshDue(ctx)
		if counts := testVerifyDeadHopDraws(t, ctx, settings, 20); counts[live] != 20 {
			t.Fatalf("a failed refresh changed the draw: %v", counts)
		}
		if after := testVerifyDeadHopRead(ctx, dead); !reflect.DeepEqual(before, after) {
			t.Fatalf("a failed refresh changed the bench: %+v, was %+v", after, before)
		}
		if got := testutil.ToFloat64(verifyDeadHopRefreshes.WithLabelValues("failed")) - failed; got != 1 {
			t.Fatalf("%v failed refreshes counted, want 1", got)
		}
		server.Redis(ctx, func(r server.RedisClient) {
			exists, err := r.Exists(ctx, verifyDeadHopRefreshKey).Result()
			server.Raise(err)
			if exists != 1 {
				t.Fatal("a failed refresh released the marker, so every draw would retry it")
			}
		})
	})
}

// A refresh that read an older bench than the one there is replaces nothing, and
// refreshes that run together leave what one alone leaves.
func TestVerifyDeadHopConcurrentRefreshes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
		testVerifyDeadHopTrailsWork(ctx, settings, now, now.Add(10*time.Hour))
		released, stayed, entered := testVerifyDeadHopId(0), testVerifyDeadHopId(1), testVerifyDeadHopId(2)
		UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{
			testVerifyDeadHopRow(settings, released, now.Add(-time.Hour), 20, 0),
			testVerifyDeadHopRow(settings, stayed, now.Add(-time.Hour), 20, 1),
		})
		refreshVerifyDeadHop(ctx, now, settings)

		// a refresh judges the bench, and another replaces it before it commits
		later := now.Add(9 * time.Hour)
		history := readVerifyDeadHopHistory(ctx, later, settings)
		var bench *verifyDeadHopBench
		server.Redis(ctx, func(r server.RedisClient) {
			bench = readVerifyDeadHopBench(ctx, r, later, settings)
		})
		verdict := judgeVerifyDeadHop(later, history, bench, settings)
		change := changeVerifyDeadHop(later, bench, verdict, nil, settings)
		UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{
			testVerifyDeadHopRow(settings, released, now.Add(8*time.Hour), 1, 1),
			testVerifyDeadHopRow(settings, entered, now.Add(8*time.Hour), 20, 2),
		})
		if benched, in, out := refreshVerifyDeadHop(ctx, later, settings); benched != 2 || in != 1 || out != 1 {
			t.Fatalf("%d benched, %d in, %d out, want 2, 1, 1", benched, in, out)
		}
		before := testVerifyDeadHopRead(ctx, released, stayed, entered)
		server.Redis(ctx, func(r server.RedisClient) {
			if commitVerifyDeadHop(ctx, r, bench.generation, change, &verifyDeadHopCohort{}, verdict.outage, settings) {
				t.Fatal("a refresh that read an older bench replaced the newer one")
			}
		})
		if after := testVerifyDeadHopRead(ctx, released, stayed, entered); !reflect.DeepEqual(before, after) {
			t.Fatalf("a refused refresh changed the bench: %+v, was %+v", after, before)
		}
		stored := testVerifyDeadHopRead(ctx)
		if !reflect.DeepEqual(stored.Members, map[string]bool{stayed.String(): true, entered.String(): true}) ||
			stored.Benched[stayed.String()] != strconv.FormatInt(now.UnixMilli(), 10) ||
			stored.Benched[entered.String()] != strconv.FormatInt(later.UnixMilli(), 10) ||
			stored.Released[released.String()] != strconv.FormatInt(later.UnixMilli(), 10) {
			t.Fatalf("bench %+v", stored)
		}

		// eight at once, after one more provider went dead
		last := testVerifyDeadHopId(3)
		UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{testVerifyDeadHopRow(settings, last, now.Add(8*time.Hour), 20, 0)})
		at := later.Add(5 * time.Minute)
		start := make(chan struct{})
		var group sync.WaitGroup
		for range 8 {
			group.Go(func() {
				<-start
				refreshVerifyDeadHop(ctx, at, settings)
			})
		}
		close(start)
		group.Wait()
		together := testVerifyDeadHopRead(ctx, last)
		if len(together.Members) != 3 || together.Benched[last.String()] != strconv.FormatInt(at.UnixMilli(), 10) ||
			together.Slots[last.String()] != verifyDeadHopProbeSettled || len(together.Released) != 1 {
			t.Fatalf("bench after eight refreshes at once %+v", together)
		}
		generation, err := strconv.ParseInt(together.State["generation"], 10, 64)
		if err != nil || generation < 3 || 10 < generation {
			t.Fatalf("generation %q after eight refreshes of generation 2", together.State["generation"])
		}
		refreshVerifyDeadHop(ctx, at, settings)
		alone := testVerifyDeadHopRead(ctx, last)
		delete(alone.State, "generation")
		delete(together.State, "generation")
		if !reflect.DeepEqual(alone, together) {
			t.Fatalf("eight refreshes left %+v, one more %+v", together, alone)
		}
	})
}

// Redis loses the bench. The next draw refreshes at once: a provider whose rows
// still qualify is benched again, its probe an interval away; the outages keep
// leaving the counts, since they come from the rows; and one that the rows of
// the last day say too little about is drawn until it earns the bench again.
func TestVerifyDeadHopRedisLoss(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		providers, _ := testVerifyCohortProviders(ctx, settings, 8)
		qualifies, longBenched, outaged, live := providers[0], providers[1], providers[2], providers[3:]
		now := server.NowUtc()
		// an outage from 20 to 15 hours ago, in which outaged got its misses
		clientId := server.NewId()
		rows := []*VerifyProviderStatsRow{}
		for at := now.Add(-26 * time.Hour); !now.Before(at); at = at.Add(settings.StatsPeriod) {
			confirmations := int64(58)
			if ago := now.Sub(VerifyStatsPeriodStart(at, settings)); 15*time.Hour < ago && ago <= 20*time.Hour {
				confirmations = 0
				rows = append(rows, testVerifyDeadHopRow(settings, outaged, at, 3, 0))
			}
			rows = append(rows, testVerifyDeadHopRow(settings, clientId, at, 60, confirmations))
		}
		UpsertVerifyProviderStats(ctx, rows)
		testVerifyDeadHopHistory(ctx, settings, qualifies, 60, 0, now.Add(-time.Hour))
		testVerifyDeadHopHistory(ctx, settings, longBenched, 3, 0, now.Add(-time.Hour))
		server.Redis(ctx, func(r server.RedisClient) {
			for _, provider := range []server.Id{qualifies, longBenched} {
				server.Raise(r.SAdd(ctx, verifyDeadHopKey, provider.String()).Err())
				server.Raise(r.HSet(ctx, verifyDeadHopBenchedKey, provider.String(), now.Add(-48*time.Hour).UnixMilli()).Err())
				server.Raise(r.Set(ctx, verifyDeadHopProbeKey(provider.String()), verifyDeadHopProbeSettled, time.Hour).Err())
			}
		})
		counts := testVerifyDeadHopDraws(t, ctx, settings, 120)
		if counts[qualifies] != 0 || counts[longBenched] != 0 {
			t.Fatalf("a benched provider was drawn: %v", counts)
		}

		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, verifyDeadHopKey, verifyDeadHopBenchedKey, verifyDeadHopReleasedKey, verifyDeadHopStateKey,
				verifyDeadHopRefreshKey, verifyDeadHopProbeKey(qualifies.String()), verifyDeadHopProbeKey(longBenched.String())).Err())
		})
		counts = testVerifyDeadHopDraws(t, ctx, settings, 200)
		stored := testVerifyDeadHopRead(ctx, qualifies, longBenched)
		if !reflect.DeepEqual(stored.Members, map[string]bool{qualifies.String(): true}) || stored.Slots[qualifies.String()] != verifyDeadHopProbeSettled {
			t.Fatalf("after the loss the bench is %+v", stored)
		}
		if counts[qualifies] != 0 {
			t.Fatalf("a provider whose rows qualify was drawn %d times after the loss: %v", counts[qualifies], counts)
		}
		testVerifyDeadHopLiveDrawn(t, append([]server.Id{longBenched, outaged}, live...), counts)
	})
}

// The set a release before the bench times left is adopted: its members stay on
// the bench with the probe slots they hold, a confirmation in the window ends
// the bench as it did there, and a later one always does.
func TestVerifyDeadHopAdoptsTheEarlierSet(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
		testVerifyDeadHopTrailsWork(ctx, settings, now, now.Add(2*time.Hour))
		silent, confirmed, qualifies := testVerifyDeadHopId(0), testVerifyDeadHopId(1), testVerifyDeadHopId(2)
		UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{
			// only its probes, far under 20
			testVerifyDeadHopRow(settings, silent, now.Add(-4*time.Hour), 1, 0),
			testVerifyDeadHopRow(settings, silent, now.Add(-8*time.Hour), 1, 0),
			testVerifyDeadHopRow(settings, confirmed, now.Add(-4*time.Hour), 1, 1),
			testVerifyDeadHopRow(settings, qualifies, now.Add(-time.Hour), 40, 0),
		})
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.SAdd(ctx, verifyDeadHopKey, silent.String(), confirmed.String(), "not-an-id").Err())
			// the slot of a probe an hour ago, as that release wrote it
			server.Raise(r.Set(ctx, verifyDeadHopProbeKey(silent.String()), 1, 3*time.Hour).Err())
		})
		if benched, in, out := refreshVerifyDeadHop(ctx, now, settings); benched != 2 || in != 1 || out != 1 {
			t.Fatalf("%d benched, %d in, %d out, want 2, 1, 1", benched, in, out)
		}
		stored := testVerifyDeadHopRead(ctx, silent)
		if !reflect.DeepEqual(stored.Members, map[string]bool{silent.String(): true, qualifies.String(): true}) || stored.Slots[silent.String()] != "1" {
			t.Fatalf("bench %+v", stored)
		}
		server.Redis(ctx, func(r server.RedisClient) {
			ttl, err := r.TTL(ctx, verifyDeadHopProbeKey(silent.String())).Result()
			server.Raise(err)
			if ttl <= 0 || 3*time.Hour < ttl {
				t.Fatalf("an adopted member's probe slot lapses in %s, want what it had left", ttl)
			}
			// that release's refresh during the roll: it drops a member that this
			// rule benched on 2 of 20, and the next refresh here restores it
			server.Raise(r.Del(ctx, verifyDeadHopKey).Err())
			server.Raise(r.SAdd(ctx, verifyDeadHopKey, silent.String()).Err())
		})
		if benched, in, out := refreshVerifyDeadHop(ctx, now.Add(5*time.Minute), settings); benched != 2 || in != 0 || out != 0 || len(testVerifyDeadHopMembers(ctx)) != 2 {
			t.Fatalf("%d benched, %d in, %d out, want the 2 there were", benched, in, out)
		}
		UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{testVerifyDeadHopRow(settings, silent, now, 1, 1)})
		if benched, _, out := refreshVerifyDeadHop(ctx, now.Add(time.Hour), settings); benched != 1 || out != 1 {
			t.Fatalf("%d benched, %d out: an adopted member's confirmation did not end its bench", benched, out)
		}
	})
}

// The bench reads the Wilson inputs and never writes them. A dead provider's
// pending Redis counters and its rollup rows are the same after a refresh and a
// run of draws that skip it, and its reliability is 0 with or without the
// skipped draws. (A probe is an ordinary assignment, recorded by the controller
// like any other.)
func TestVerifyDeadHopLeavesWilsonInputsUnchanged(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		providers, _ := testVerifyCohortProviders(ctx, settings, 4)
		dead, live := providers[0], providers[1:]
		now := server.NowUtc()
		testVerifyDeadHopTrailsWork(ctx, settings, now, now)
		// the dead provider's assignments go through the real counters and
		// the rollup, as the controller's records do
		for i := 0; i < 60; i += 1 {
			RecordVerifyAssignment(ctx, dead, now, settings)
		}
		RecordVerifyConfirmation(ctx, dead, 900, now, settings)
		RollupVerifyProviderStats(ctx, now, settings)
		for _, provider := range live {
			testVerifyDeadHopHistory(ctx, settings, provider, 60, 56, now)
		}
		inputs := func() (rows []*VerifyProviderStatsRow, pending map[string]string, inSet bool) {
			rows = GetVerifyProviderStats(ctx, dead)
			server.Redis(ctx, func(r server.RedisClient) {
				var err error
				pending, err = r.HGetAll(ctx, verifyStatsKey(dead, VerifyStatsPeriodStart(now, settings))).Result()
				if err != nil && !errors.Is(err, redis.Nil) {
					server.Raise(err)
				}
				inSet, err = r.SIsMember(ctx, verifyStatClientsKey, dead.String()).Result()
				server.Raise(err)
			})
			return
		}
		rowsBefore, pendingBefore, inSetBefore := inputs()
		if len(rowsBefore) != 1 || rowsBefore[0].Assignments != 60 || rowsBefore[0].Confirmations != 1 || pendingBefore["assignments"] != "60" {
			t.Fatalf("setup: rows %+v pending %v", rowsBefore, pendingBefore)
		}

		counts := testVerifyDeadHopDraws(t, ctx, settings, 200)
		if !testVerifyDeadHopMembers(ctx)[dead.String()] || counts[dead] != 0 {
			t.Fatalf("the dead provider was drawn %d times, want none", counts[dead])
		}
		rowsAfter, pendingAfter, inSetAfter := inputs()
		if !reflect.DeepEqual(rowsBefore, rowsAfter) || !reflect.DeepEqual(pendingBefore, pendingAfter) || inSetBefore != inSetAfter {
			t.Fatalf("the bench changed the Wilson inputs: rows %+v -> %+v, pending %v -> %v", rowsBefore, rowsAfter, pendingBefore, pendingAfter)
		}
		// no confirmation means no reliability, at any exposure: the skipped
		// draws, had they been assigned and missed, change nothing
		aMin := uint64(settings.ReliabilityAMin)
		for _, assignments := range []uint64{20, 21, 260, 60_000} {
			if ppm := protocol.ReliabilityPPM(0, assignments, aMin); ppm != 0 {
				t.Fatalf("reliability of 0 confirmations of %d = %d ppm", assignments, ppm)
			}
		}
	})
}
