package model

// The root causes the dead-hop bench (verify_dead_hop.go) removes, against the
// test environment's Postgres and Redis. The rule before it benched a provider
// with no confirmation of 50 assignments in 24 h, so one that confirmed a tenth
// of them, or had fewer, was drawn on; it drew the first probe at once and one
// every 4 h; one lucky confirmation freed a provider for a day; and an outage of
// a day benched every provider there was. These tests use only the draw, the
// refresh, the tier B selection and the rollup rows, so they run unchanged
// against that rule, where each of them fails. Identities are synthetic.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

func testVerifyDeadHopId(i int) (clientId server.Id) {
	binary.BigEndian.PutUint64(clientId[8:], uint64(i+1))
	return
}

func testVerifyDeadHopRow(settings *VerifySettings, clientId server.Id, at time.Time, assignments int64, confirmations int64) *VerifyProviderStatsRow {
	periodStart := VerifyStatsPeriodStart(at, settings)
	return &VerifyProviderStatsRow{
		PeriodStart: periodStart, PeriodEnd: periodStart.Add(settings.StatsPeriod),
		ClientId: clientId, Assignments: assignments, Confirmations: confirmations,
	}
}

// Writes the rows of one provider that confirms nearly every draw, in each
// period from the day before from through to: the trails work.
func testVerifyDeadHopTrailsWork(ctx context.Context, settings *VerifySettings, from time.Time, to time.Time) {
	clientId := server.NewId()
	rows := []*VerifyProviderStatsRow{}
	for at := from.Add(-settings.DeadHopWindow - 3*settings.StatsPeriod); !to.Before(at); at = at.Add(settings.StatsPeriod) {
		rows = append(rows, testVerifyDeadHopRow(settings, clientId, at, 60, 58))
	}
	UpsertVerifyProviderStats(ctx, rows)
}

// The rollup rows of testdata/verify-dead-hop-48h.txt.gz, from start.
func testVerifyDeadHopFixture(t testing.TB, start time.Time, settings *VerifySettings) []*VerifyProviderStatsRow {
	t.Helper()
	content, err := os.ReadFile("testdata/verify-dead-hop-48h.txt.gz")
	if err != nil {
		t.Fatal(err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	rows := []*VerifyProviderStatsRow{}
	scanner := bufio.NewScanner(reader)
	for provider := 0; scanner.Scan(); provider += 1 {
		period := 0
		for _, entry := range strings.Fields(scanner.Text()) {
			var gap int
			var assignments, confirmations int64
			if _, err := fmt.Sscanf(entry, "%d.%d.%d", &gap, &assignments, &confirmations); err != nil {
				t.Fatalf("provider %d: %q: %s", provider, entry, err)
			}
			period += gap
			at := start.Add(time.Duration(period) * settings.StatsPeriod)
			rows = append(rows, testVerifyDeadHopRow(settings, testVerifyDeadHopId(provider), at, assignments, confirmations))
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

// In: at least 20 assignments in the trailing 24 h, at most a tenth confirmed.
func TestVerifyDeadHopBenchEntry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
		testVerifyDeadHopTrailsWork(ctx, settings, now, now)
		type row struct {
			assignments, confirmations int64
			ago                        time.Duration
		}
		period := settings.StatsPeriod
		cases := []struct {
			name string
			rows []row
			want bool
		}{
			{name: "2 of 20", rows: []row{{20, 2, time.Hour}}, want: true},
			{name: "3 of 20", rows: []row{{20, 3, time.Hour}}},
			{name: "0 of 19", rows: []row{{19, 0, time.Hour}}},
			{name: "0 of 20", rows: []row{{20, 0, time.Hour}}, want: true},
			{name: "10 of 100", rows: []row{{100, 10, time.Hour}}, want: true},
			{name: "11 of 100", rows: []row{{100, 11, time.Hour}}},
			{name: "the window's first period", rows: []row{{20, 0, 24 * time.Hour}}, want: true},
			{name: "the period before the window", rows: []row{{20, 0, 24*time.Hour + period}}},
			{name: "misses on both sides of the window's edge", rows: []row{{19, 0, 24 * time.Hour}, {30, 0, 24*time.Hour + period}}},
			{name: "confirmations on both sides of the window's edge", rows: []row{{20, 2, 24 * time.Hour}, {30, 30, 24*time.Hour + period}}, want: true},
			{name: "the running period", rows: []row{{19, 0, time.Hour}, {1, 0, 0}}, want: true},
			{name: "a working provider that went dead two hours ago", rows: []row{{20, 19, 3 * time.Hour}, {20, 0, time.Hour}}},
			{name: "a new entrant's first draws", rows: []row{{7, 0, 2 * period}, {7, 0, period}}},
		}
		rows := []*VerifyProviderStatsRow{}
		for i, c := range cases {
			for _, r := range c.rows {
				rows = append(rows, testVerifyDeadHopRow(settings, testVerifyDeadHopId(i), now.Add(-r.ago), r.assignments, r.confirmations))
			}
		}
		UpsertVerifyProviderStats(ctx, rows)

		refreshVerifyDeadHop(ctx, now, settings)
		benched := testVerifyDeadHopMembers(ctx)
		for i, c := range cases {
			if got := benched[testVerifyDeadHopId(i).String()]; got != c.want {
				t.Errorf("%s: benched %t, want %t", c.name, got, c.want)
			}
		}
	})
}

// The first new confirmation ends a bench, and the count starts afresh: the rows
// from before don't bench the provider again, and 20 more draws with a tenth of
// them confirmed do, the probe's confirmation aside.
func TestVerifyDeadHopReleaseStartsAFreshCount(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		benchedAt := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
		testVerifyDeadHopTrailsWork(ctx, settings, benchedAt, benchedAt.Add(14*time.Hour))
		provider := testVerifyDeadHopId(0)
		benched := func(at time.Time) bool {
			refreshVerifyDeadHop(ctx, at, settings)
			return testVerifyDeadHopMembers(ctx)[provider.String()]
		}
		put := func(at time.Time, assignments int64, confirmations int64) {
			UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{testVerifyDeadHopRow(settings, provider, at, assignments, confirmations)})
		}
		put(benchedAt.Add(-time.Hour), 60, 0)
		if !benched(benchedAt) {
			t.Fatal("0 of 60 did not bench the provider")
		}
		put(benchedAt.Add(8*time.Hour+15*time.Minute), 1, 1)
		releasedAt := benchedAt.Add(8*time.Hour + 30*time.Minute)
		if benched(releasedAt) {
			t.Fatal("a confirmed probe did not end the bench")
		}
		// the window holds 1 of 61, none of it since the release
		if benched(releasedAt.Add(5 * time.Minute)) {
			t.Fatal("the rows from before the release benched the provider again")
		}
		put(releasedAt.Add(time.Hour), 19, 1)
		if benched(releasedAt.Add(2 * time.Hour)) {
			t.Fatal("19 draws since the release benched the provider")
		}
		put(releasedAt.Add(2*time.Hour), 1, 0)
		if !benched(releasedAt.Add(3 * time.Hour)) {
			t.Fatal("1 of 20 since the release did not bench the provider: its confirmed probe kept it in the draw")
		}
	})
}

// The confirmations a provider is benched with never end its bench, whatever
// the window holds; its first new one does.
func TestVerifyDeadHopOldConfirmationsEndNoBench(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		benchedAt := time.Date(2026, 12, 3, 12, 5, 0, 0, time.UTC)
		testVerifyDeadHopTrailsWork(ctx, settings, benchedAt, benchedAt.Add(14*time.Hour))
		provider := testVerifyDeadHopId(0)
		benched := func(at time.Time) bool {
			refreshVerifyDeadHop(ctx, at, settings)
			return testVerifyDeadHopMembers(ctx)[provider.String()]
		}
		UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{
			testVerifyDeadHopRow(settings, provider, benchedAt.Add(-time.Hour), 80, 8),
			testVerifyDeadHopRow(settings, provider, benchedAt, 20, 2),
		})
		for _, after := range []time.Duration{0, 5 * time.Minute, time.Hour, 8 * time.Hour} {
			if !benched(benchedAt.Add(after)) {
				t.Fatalf("%s after the bench, a confirmation from before it keeps the provider in the draw", after)
			}
		}
		// the period it was benched in gains a confirmation that the rollup had
		// not seen: it may be from before the bench
		UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{testVerifyDeadHopRow(settings, provider, benchedAt, 21, 3)})
		if !benched(benchedAt.Add(9 * time.Hour)) {
			t.Fatal("a confirmation in the period of the bench ended it")
		}
		UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{testVerifyDeadHopRow(settings, provider, benchedAt.Add(9*time.Hour), 1, 1)})
		if benched(benchedAt.Add(10 * time.Hour)) {
			t.Fatal("a new confirmation did not end the bench")
		}
	})
}

// The first probe comes one interval, 8 h, after the bench, and each one holds
// the slot for another, in the cohort draw and in the uniform draw.
func TestVerifyDeadHopProbesEveryEightHours(t *testing.T) {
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
			testVerifyDeadHopTrailsWork(ctx, settings, now, now)
			testVerifyDeadHopHistory(ctx, settings, dead, 60, 0, now)
			for _, provider := range live {
				testVerifyDeadHopHistory(ctx, settings, provider, 60, 56, now)
			}
			slot := func() time.Duration {
				var ttl time.Duration
				server.Redis(ctx, func(r server.RedisClient) {
					var err error
					ttl, err = r.TTL(ctx, verifyDeadHopProbeKey(dead.String())).Result()
					server.Raise(err)
				})
				return ttl
			}
			wantSlot := func(when string) {
				if ttl := slot(); 8*time.Hour < ttl || ttl < 8*time.Hour-10*time.Minute {
					t.Fatalf("cohort=%t: %s the probe slot is held for %s, want 8 h", cohort, when, ttl)
				}
			}

			counts := testVerifyDeadHopDraws(t, ctx, settings, 120)
			if counts[dead] != 0 {
				t.Fatalf("cohort=%t: a provider just benched was drawn %d times, want no probe for 8 h: %v", cohort, counts[dead], counts)
			}
			testVerifyDeadHopLiveDrawn(t, live, counts)
			wantSlot("after the bench")

			// the interval passes: one probe, then none for another interval
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.Del(ctx, verifyDeadHopProbeKey(dead.String())).Err())
			})
			if counts := testVerifyDeadHopDraws(t, ctx, settings, 120); counts[dead] != 1 {
				t.Fatalf("cohort=%t: after its probe interval the provider was drawn %d times, want one probe: %v", cohort, counts[dead], counts)
			}
			wantSlot("after the probe")
		})
	}
}

// A total outage of 26 h, as long as a validator or operator fault has every
// draw fail, benches nobody who worked before it, while it lasts or after.
func TestVerifyDeadHopOutageBenchesNobodyWhoWorked(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		const providers = 12
		outageStart := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
		outageEnd := outageStart.Add(26 * time.Hour)
		end := outageEnd.Add(6 * time.Hour)
		rows := []*VerifyProviderStatsRow{}
		for at := outageStart.Add(-24 * time.Hour); at.Before(end); at = at.Add(settings.StatsPeriod) {
			for i := range providers {
				confirmations := int64(4)
				if !at.Before(outageStart) && at.Before(outageEnd) {
					confirmations = 0
				}
				rows = append(rows, testVerifyDeadHopRow(settings, testVerifyDeadHopId(i), at, 4, confirmations))
			}
		}
		UpsertVerifyProviderStats(ctx, rows)
		for at := outageStart.Add(-time.Hour); !end.Before(at); at = at.Add(30 * time.Minute) {
			if benched, _, _ := refreshVerifyDeadHop(ctx, at.Add(-time.Second), settings); 0 < benched {
				t.Fatalf("%d of %d working providers were benched %s into an outage of %s", benched, providers, at.Sub(outageStart), outageEnd.Sub(outageStart))
			}
		}
	})
}

// At most half of the providers a draw takes are benched, the fewest
// confirmations per assignment first, then the most assignments.
func TestVerifyDeadHopBenchesAtMostHalf(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		providers, _ := testVerifyCohortProviders(ctx, settings, 10)
		now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
		testVerifyDeadHopTrailsWork(ctx, settings, now, now)
		rows := []*VerifyProviderStatsRow{
			testVerifyDeadHopRow(settings, providers[6], now.Add(-time.Hour), 60, 1),
			testVerifyDeadHopRow(settings, providers[7], now.Add(-time.Hour), 60, 2),
			testVerifyDeadHopRow(settings, providers[8], now.Add(-time.Hour), 60, 57),
			testVerifyDeadHopRow(settings, providers[9], now.Add(-time.Hour), 60, 57),
		}
		for i := range 6 {
			rows = append(rows, testVerifyDeadHopRow(settings, providers[i], now.Add(-time.Hour), int64(65-i), 0))
		}
		UpsertVerifyProviderStats(ctx, rows)
		for range 2 {
			refreshVerifyDeadHop(ctx, now, settings)
			benched := testVerifyDeadHopMembers(ctx)
			for i, provider := range providers {
				if want := i < 5; benched[provider.String()] != want {
					t.Errorf("provider %d: benched %t, want %t", i, benched[provider.String()], want)
				}
			}
			if len(benched) != 5 {
				t.Fatalf("%d of 10 providers are benched, want 5", len(benched))
			}
		}
	})
}

// With a cohort the half is this epoch's. One the cap held back when an epoch
// ended stays in the draw until the next epoch's cohort has it and has room.
func TestVerifyDeadHopBenchesAtMostHalfOfTheCohort(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := testVerifyCohortSettings(8, 16)
		now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
		testVerifyDeadHopTrailsWork(ctx, settings, now, now.Add(time.Hour))
		admit := func(epoch uint64, providers ...int) {
			testVerifyCohortSetEpoch(ctx, epoch)
			server.Redis(ctx, func(r server.RedisClient) {
				for _, provider := range providers {
					if admitted, _ := admitVerifyCohort(ctx, r, newVerifyCohortKeys(settings.CohortDeploymentKey, epoch), testVerifyDeadHopId(provider).String(), settings, true, nil); !admitted {
						t.Fatalf("epoch %d refused provider %d", epoch, provider)
					}
				}
			})
		}
		rows := []*VerifyProviderStatsRow{}
		for i := range 4 {
			rows = append(rows, testVerifyDeadHopRow(settings, testVerifyDeadHopId(i), now.Add(-time.Hour), int64(65-i), 0))
		}
		UpsertVerifyProviderStats(ctx, rows)
		benched := func(at time.Time) []int {
			refreshVerifyDeadHop(ctx, at, settings)
			members := testVerifyDeadHopMembers(ctx)
			providers := []int{}
			for i := range 8 {
				if members[testVerifyDeadHopId(i).String()] {
					providers = append(providers, i)
				}
			}
			return providers
		}
		admit(6, 0, 1, 2, 3, 4, 5)
		if got := benched(now); !slices.Equal(got, []int{0, 1, 2}) {
			t.Fatalf("epoch 6 benched %v of its six members, want 0, 1 and 2", got)
		}
		testVerifyCohortSetEpoch(ctx, 7)
		if got := benched(now.Add(5 * time.Minute)); !slices.Equal(got, []int{0, 1, 2}) {
			t.Fatalf("the end of epoch 6 benched %v, want 0, 1 and 2: the cap held 3 back", got)
		}
		admit(7, 3, 4)
		if got := benched(now.Add(10 * time.Minute)); !slices.Equal(got, []int{0, 1, 2, 3}) {
			t.Fatalf("epoch 7 benched %v, want 3 too, one of its two members", got)
		}
	})
}

// The first day of an epoch that refilled its cohort with 1,500 providers, 45%
// of them dead: after 24 hours the rule before the bench had 48 of them on
// probation, the bench over 500.
func TestVerifyDeadHopColdStartFixture(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		start := time.Date(2026, 6, 1, 18, 30, 0, 0, time.UTC)
		rows := testVerifyDeadHopFixture(t, start, settings)
		day := []*VerifyProviderStatsRow{}
		for _, row := range rows {
			if row.PeriodStart.Before(start.Add(24 * time.Hour)) {
				day = append(day, row)
			}
		}
		for len(day) != 0 {
			batch := day[:min(len(day), 4096)]
			UpsertVerifyProviderStats(ctx, batch)
			day = day[len(batch):]
		}
		benched := 0
		for hour := 1; hour <= 24; hour += 1 {
			// the period that begins at this hour has no row yet
			benched, _, _ = refreshVerifyDeadHop(ctx, start.Add(time.Duration(hour)*time.Hour-time.Second), settings)
		}
		if benched < 500 {
			t.Fatalf("24 hours into the epoch %d of its 1,500 providers are benched, want at least 500", benched)
		}
	})
}

// With 45% of the providers dead a trail still finds its seven live hops, each
// time and without repeats, in the cohort draw and in the uniform draw.
func TestVerifyDeadHopTrailsFindSevenLiveHops(t *testing.T) {
	for _, cohort := range []bool{true, false} {
		server.DefaultTestEnv().Run(t, func(t testing.TB) {
			ctx := context.Background()
			settings := DefaultVerifySettings()
			if cohort {
				settings = testVerifyCohortSettings(20, 40)
				testVerifyCohortSetEpoch(ctx, 7)
			}
			providers, _ := testVerifyCohortProviders(ctx, settings, 20)
			now := server.NowUtc()
			testVerifyDeadHopTrailsWork(ctx, settings, now, now)
			live := map[server.Id]bool{}
			rows := []*VerifyProviderStatsRow{}
			for i, provider := range providers {
				confirmations := int64(0)
				if i%20 < 11 {
					live[provider] = true
					confirmations = 18
				}
				rows = append(rows, testVerifyDeadHopRow(settings, provider, now.Add(-time.Hour), 20, confirmations))
			}
			UpsertVerifyProviderStats(ctx, rows)
			for range 30 {
				seed := server.NewId()
				trail := []server.Id{seed}
				for hop := 1; hop <= 7; hop += 1 {
					nextHop, _ := SampleVerifyNextHop(ctx, trail, settings)
					if nextHop == nil {
						t.Fatalf("cohort=%t: hop %d found nobody", cohort, hop)
					}
					if !live[*nextHop] {
						t.Fatalf("cohort=%t: hop %d is a provider that confirmed none of 20", cohort, hop)
					}
					if slices.Contains(trail, *nextHop) {
						t.Fatalf("cohort=%t: hop %d repeats", cohort, hop)
					}
					trail = append(trail, *nextHop)
				}
			}
		})
	}
}

// An epoch ends and the next one's cohort is drawn: a member that confirmed 2 of
// its 20 assignments stays on the bench, so it is re-admitted only by its probe.
func TestVerifyDeadHopBenchOutlastsTheEpoch(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := testVerifyCohortSettings(8, 16)
		providers, _ := testVerifyCohortProviders(ctx, settings, 4)
		dead, live := providers[0], providers[1:]
		testVerifyCohortSetEpoch(ctx, 6)
		server.Redis(ctx, func(r server.RedisClient) {
			for _, provider := range providers {
				if admitted, _ := admitVerifyCohort(ctx, r, newVerifyCohortKeys(settings.CohortDeploymentKey, 6), provider.String(), settings, true, nil); !admitted {
					t.Fatalf("epoch 6 refused %s", provider)
				}
			}
		})
		now := server.NowUtc()
		testVerifyDeadHopTrailsWork(ctx, settings, now, now)
		testVerifyDeadHopHistory(ctx, settings, dead, 28, 0, now.Add(-settings.StatsPeriod))
		UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{testVerifyDeadHopRow(settings, dead, now.Add(-2*time.Hour), 2, 2)})
		for _, provider := range live {
			testVerifyDeadHopHistory(ctx, settings, provider, 60, 56, now)
		}

		if counts := testVerifyDeadHopDraws(t, ctx, settings, 120); counts[dead] != 0 {
			t.Fatalf("epoch 6 drew a provider that confirmed 2 of 30 assignments %d times: %v", counts[dead], counts)
		}
		testVerifyCohortSetEpoch(ctx, 7)
		keys := newVerifyCohortKeys(settings.CohortDeploymentKey, 7)
		counts := testVerifyDeadHopDraws(t, ctx, settings, 120)
		if counts[dead] != 0 || testVerifyCohortMembers(ctx, keys.epoch)[dead.String()] {
			t.Fatalf("epoch 7 re-admitted a benched member and drew it %d times: %v", counts[dead], counts)
		}
		testVerifyDeadHopLiveDrawn(t, live, counts)

		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, verifyDeadHopProbeKey(dead.String())).Err())
		})
		counts = testVerifyDeadHopDraws(t, ctx, settings, 120)
		if counts[dead] != 1 || !testVerifyCohortMembers(ctx, keys.epoch)[dead.String()] {
			t.Fatalf("epoch 7 drew a benched member %d times once its probe was due, want once: %v", counts[dead], counts)
		}
	})
}

// A ranked network's representative that goes on the bench is replaced at the
// next board fold.
func TestVerifyDeadHopBenchReplacesARankedRepresentative(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := testVerifyCohortSettings(8, 16)
		networkId := testVerifyDeadHopId(100)
		first, second := testVerifyDeadHopId(101), testVerifyDeadHopId(102)
		top := map[server.Id]bool{networkId: true}
		fold := func() []server.Id {
			counted, benched := GetVerifyCohortRankedLookups(ctx, settings, []server.Id{first, second})
			return SelectVerifyCohortRanked(
				[]VerifyCohortRankedNetwork{{NetworkId: networkId, Position: 1}},
				[]map[server.Id]bool{top, top, top, top},
				[]VerifyCohortRankedProvider{{ClientId: first, NetworkId: networkId, Eligible: true}, {ClientId: second, NetworkId: networkId, Eligible: true}},
				counted, benched,
			)
		}
		if got := fold(); len(got) != 1 || got[0] != first {
			t.Fatalf("representatives %v, want the lowest id", got)
		}
		testVerifyCohortSetEpoch(ctx, 7)
		now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
		testVerifyDeadHopTrailsWork(ctx, settings, now, now)
		UpsertVerifyProviderStats(ctx, []*VerifyProviderStatsRow{testVerifyDeadHopRow(settings, first, now.Add(-time.Hour), 20, 2)})
		refreshVerifyDeadHop(ctx, now, settings)
		if got := fold(); len(got) != 1 || got[0] != second {
			t.Fatalf("representatives %v, want the benched one replaced", got)
		}
	})
}
