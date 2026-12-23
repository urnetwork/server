package model

// The dead-hop bench's rule (verify_dead_hop.go) without Postgres or Redis: runs
// of draws under it through outages and through an epoch's cold start, the
// recorded 48 hours of testdata/verify-dead-hop-48h.txt.gz, the cap's order, and
// a provider that goes away. Identities are synthetic.

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A run of draws under the rule. The providers take their draws in turn, so
// nothing depends on chance: each draw goes to the next provider that a draw may
// pick, a benched one only when its probe is due and no outage holds it back.
// The rule runs every refresh interval on the rows of the draws so far, as the
// rollup holds them, over a cohort of all the providers.
type testVerifyDeadHopRun struct {
	settings *VerifySettings
	now      time.Time
	// whether a provider's draw confirms, given how many it had before
	confirms func(provider int, at time.Time, draw int) bool
	// draws per refresh interval
	draws int

	bench  *verifyDeadHopBench
	outage bool
	// each provider's rows, oldest first
	counts [][]verifyDeadHopCount
	// each provider's draws, and those of them off the bench
	totalDraws    []int
	ordinaryDraws []int
	// when each benched provider's next probe is due
	probeTimes []time.Time
	next       int
	// how often each provider was benched, and its last release
	benches      []int
	releaseTimes []time.Time
}

func newTestVerifyDeadHopRun(settings *VerifySettings, start time.Time, providers int, draws int, confirms func(provider int, at time.Time, draw int) bool) *testVerifyDeadHopRun {
	return &testVerifyDeadHopRun{
		settings: settings, now: start, confirms: confirms, draws: draws,
		bench:         &verifyDeadHopBench{benchedIdTimes: map[server.Id]time.Time{}, releasedIdTimes: map[server.Id]time.Time{}},
		counts:        make([][]verifyDeadHopCount, providers),
		totalDraws:    make([]int, providers),
		ordinaryDraws: make([]int, providers),
		probeTimes:    make([]time.Time, providers),
		benches:       make([]int, providers),
		releaseTimes:  make([]time.Time, providers),
	}
}

// Adds one draw to a provider's rows.
func (self *testVerifyDeadHopRun) record(provider int, at time.Time, confirmed bool) {
	periodStart := VerifyStatsPeriodStart(at, self.settings)
	counts := self.counts[provider]
	if len(counts) == 0 || !counts[len(counts)-1].periodStart.Equal(periodStart) {
		counts = append(counts, verifyDeadHopCount{clientId: testVerifyDeadHopId(provider), periodStart: periodStart})
	}
	last := &counts[len(counts)-1]
	last.assignments += 1
	if confirmed {
		last.confirmations += 1
	}
	self.counts[provider] = counts
}

// The rows a refresh at now reads.
func (self *testVerifyDeadHopRun) history() *verifyDeadHopHistory {
	history := &verifyDeadHopHistory{confirmedIdTimes: map[server.Id]time.Time{}}
	start := verifyDeadHopHistoryStart(self.now, self.settings)
	for provider, counts := range self.counts {
		first, _ := slices.BinarySearchFunc(counts, start, func(count verifyDeadHopCount, start time.Time) int {
			return count.periodStart.Compare(start)
		})
		history.counts = append(history.counts, counts[first:]...)
		for i := first - 1; 0 <= i && !counts[i].periodStart.Before(start.Add(-self.settings.DeadHopWindow)); i -= 1 {
			if 0 < counts[i].confirmations {
				history.confirmedIdTimes[testVerifyDeadHopId(provider)] = counts[i].periodStart
				break
			}
		}
	}
	return history
}

// One refresh interval of draws, then the refresh.
func (self *testVerifyDeadHopRun) step() *verifyDeadHopChange {
	for draw := range self.draws {
		at := self.now.Add(time.Duration(draw) * self.settings.DeadHopRefreshInterval / time.Duration(self.draws))
		for range self.counts {
			provider := self.next
			self.next = (self.next + 1) % len(self.counts)
			_, benched := self.bench.benchedIdTimes[testVerifyDeadHopId(provider)]
			if benched && (self.outage || at.Before(self.probeTimes[provider])) {
				continue
			}
			if benched {
				self.probeTimes[provider] = at.Add(self.settings.DeadHopProbeInterval)
			} else {
				self.ordinaryDraws[provider] += 1
			}
			self.record(provider, at, self.confirms(provider, at, self.totalDraws[provider]))
			self.totalDraws[provider] += 1
			break
		}
	}
	self.now = self.now.Add(self.settings.DeadHopRefreshInterval)

	verdict := judgeVerifyDeadHop(self.now, self.history(), self.bench, self.settings)
	cohort := &verifyDeadHopCohort{size: len(self.counts), memberIds: map[server.Id]bool{}}
	for provider := range self.counts {
		cohort.memberIds[testVerifyDeadHopId(provider)] = true
	}
	change := changeVerifyDeadHop(self.now, self.bench, verdict, []*verifyDeadHopCohort{cohort}, self.settings)
	for provider := range self.counts {
		clientId := testVerifyDeadHopId(provider)
		if slices.Contains(change.enteredIds, clientId) {
			self.benches[provider] += 1
			self.probeTimes[provider] = self.now.Add(self.settings.DeadHopProbeInterval)
		}
		if slices.Contains(verdict.releasedIds, clientId) {
			self.releaseTimes[provider] = self.now
		}
	}
	self.bench, self.outage = change.bench, verdict.outage
	return change
}

// Confirms nine of a provider's ten draws, and misses them at other times than
// its neighbours do.
func testVerifyDeadHopWorks(provider int, draw int) bool {
	return (provider+draw)%10 != 9
}

// Every draw fails for 2, 20, 26 or 36 hours, the operator's or the validator's
// fault. Nobody who worked is benched by it, then or later, the dead stay
// benched, and it ends for the rule within the hour: a provider that came back
// in the meantime confirms the probe it was due. Without the guard 26 hours
// bench most of the providers that work, up to the cap.
func TestVerifyDeadHopOutages(t *testing.T) {
	const providers = 240
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	works := func(provider int) bool { return provider%12 < 7 }
	const cameBack = 11
	run := func(outage time.Duration, settings *VerifySettings) (workingBenched int, run *testVerifyDeadHopRun) {
		outageStart := start.Add(24 * time.Hour)
		outageEnd := outageStart.Add(outage)
		run = newTestVerifyDeadHopRun(settings, start, providers, 80, func(provider int, at time.Time, draw int) bool {
			if !at.Before(outageStart) && at.Before(outageEnd) {
				return false
			}
			return (works(provider) || provider == cameBack && !at.Before(outageEnd)) && testVerifyDeadHopWorks(provider, draw)
		})
		for run.now.Before(outageEnd.Add(12 * time.Hour)) {
			change := run.step()
			inOutage := outageStart.Add(45*time.Minute).Before(run.now) && !outageEnd.Before(run.now)
			if inOutage && 0 < settings.DeadHopOutageDraws && (!run.outage || 0 < len(change.enteredIds)) {
				t.Fatalf("%s outage, %s in: guard %t, %d benched", outage, run.now.Sub(outageStart), run.outage, len(change.enteredIds))
			}
			before := start.Add(time.Hour).Before(run.now) && !outageStart.Before(run.now)
			after := outageEnd.Add(time.Hour).Before(run.now)
			if (before || after) && run.outage {
				t.Fatalf("%s outage: the guard holds at %s, the outage is %s to %s", outage, run.now, outageStart, outageEnd)
			}
		}
		for provider := range providers {
			if works(provider) && 0 < run.benches[provider] {
				workingBenched += 1
			}
		}
		return
	}
	for _, outage := range []time.Duration{2 * time.Hour, 20 * time.Hour, 26 * time.Hour, 36 * time.Hour} {
		workingBenched, run := run(outage, DefaultVerifySettings())
		if workingBenched != 0 {
			t.Errorf("%s outage: %d of 140 working providers were benched", outage, workingBenched)
		}
		outageEnd := start.Add(24*time.Hour + outage)
		released := run.releaseTimes[cameBack]
		// its probe was due in any outage of 8 hours or more
		latest := outageEnd.Add(2 * time.Hour)
		if outage < 8*time.Hour {
			latest = outageEnd.Add(9 * time.Hour)
		}
		if released.IsZero() || latest.Before(released) {
			t.Errorf("%s outage: a provider that came back left the bench at %s, the outage ended at %s", outage, released, outageEnd)
		}
		dead := 0
		for provider := range providers {
			if _, benched := run.bench.benchedIdTimes[testVerifyDeadHopId(provider)]; benched && !works(provider) {
				dead += 1
			}
		}
		if dead != 99 {
			t.Errorf("%s outage: %d of the 99 providers that never work are benched", outage, dead)
		}
	}

	unguarded := DefaultVerifySettings()
	unguarded.DeadHopOutageDraws, unguarded.DeadHopOutagePercent = 0, 0
	if workingBenched, _ := run(26*time.Hour, unguarded); workingBenched != 20 {
		t.Errorf("without the guard a 26 h outage benched %d working providers beside 100 dead ones of 240, want up to half of them, 20", workingBenched)
	}
	unguarded = DefaultVerifySettings()
	unguarded.DeadHopOutageDraws, unguarded.DeadHopOutagePercent, unguarded.DeadHopCohortPercent = 0, 0, 100
	if workingBenched, _ := run(26*time.Hour, unguarded); workingBenched < 100 {
		t.Errorf("without the guard or the cap a 26 h outage benched %d of 140 working providers, want most", workingBenched)
	}
}

// A provider whose misses came while the trails worked is benched as soon as they
// work again, never while the last two complete periods are an outage: what its
// draws say then is not known yet.
func TestVerifyDeadHopOutageBenchesNobodyNew(t *testing.T) {
	settings := DefaultVerifySettings()
	day := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	works, missed := testVerifyDeadHopId(0), testVerifyDeadHopId(1)
	bench := &verifyDeadHopBench{benchedIdTimes: map[server.Id]time.Time{}, releasedIdTimes: map[server.Id]time.Time{}}
	// draws from the day before to 10:00 and from 11:00 on, and twenty misses at 09:00
	judge := func(at time.Time) *verifyDeadHopVerdict {
		history := &verifyDeadHopHistory{confirmedIdTimes: map[server.Id]time.Time{}}
		for periodStart := day.Add(-24 * time.Hour); periodStart.Before(at); periodStart = periodStart.Add(settings.StatsPeriod) {
			if periodStart.Before(day.Add(10*time.Hour)) || !periodStart.Before(day.Add(11*time.Hour)) {
				history.counts = append(history.counts, verifyDeadHopCount{clientId: works, periodStart: periodStart, assignments: 60, confirmations: 58})
			}
		}
		history.counts = append(history.counts, verifyDeadHopCount{clientId: missed, periodStart: day.Add(9 * time.Hour), assignments: 20})
		return judgeVerifyDeadHop(at, history, bench, settings)
	}
	for _, c := range []struct {
		at     time.Duration
		outage bool
	}{
		{at: 9*time.Hour + 30*time.Minute},
		// one period without draws, then two, then four
		{at: 10*time.Hour + 15*time.Minute},
		{at: 10*time.Hour + 30*time.Minute, outage: true},
		{at: 11*time.Hour + 14*time.Minute, outage: true},
		{at: 11*time.Hour + 15*time.Minute},
	} {
		verdict := judge(day.Add(c.at))
		if verdict.outage != c.outage || (len(verdict.candidates) == 1) == c.outage {
			t.Errorf("at %s: outage %t, %d to bench, want outage %t", c.at, verdict.outage, len(verdict.candidates), c.outage)
		}
	}
}

// What makes a pair of periods an outage: fewer than 50 draws of providers that
// confirmed in the day before, or under half of them confirmed. A provider whose
// last confirmation is older, one that never confirmed, one on the bench and the
// running period say nothing.
func TestVerifyDeadHopOutagePairs(t *testing.T) {
	settings := DefaultVerifySettings()
	period := settings.StatsPeriod
	now := time.Date(2026, 12, 3, 12, 5, 0, 0, time.UTC)
	// the last two complete periods, and the running one
	first, second, running := now.Add(-35*time.Minute), now.Add(-20*time.Minute), now.Add(-5*time.Minute)
	const established, former, unconfirmed, benched = 0, 1, 2, 3
	type draws struct {
		provider                   int
		periodStart                time.Time
		assignments, confirmations int64
	}
	for _, c := range []struct {
		name   string
		draws  []draws
		outage bool
	}{
		{name: "50 draws, half of them confirmed", draws: []draws{{established, first, 20, 0}, {established, second, 30, 25}}},
		{name: "50 draws, under half of them confirmed", draws: []draws{{established, first, 20, 0}, {established, second, 30, 24}}, outage: true},
		{name: "49 draws, all confirmed", draws: []draws{{established, first, 20, 20}, {established, second, 29, 29}}, outage: true},
		{name: "no draws", outage: true},
		{name: "the running period fails", draws: []draws{{established, first, 30, 30}, {established, second, 30, 30}, {established, running, 600, 0}}},
		{name: "the running period works", draws: []draws{{established, running, 600, 600}}, outage: true},
		{name: "a period before them works", draws: []draws{{established, first.Add(-period), 600, 600}}, outage: true},
		{name: "a provider that last confirmed over a day ago", draws: []draws{{former, second, 600, 600}}, outage: true},
		{name: "a provider that never confirmed", draws: []draws{{unconfirmed, second, 600, 600}}, outage: true},
		{name: "a provider that confirmed in the period before", draws: []draws{{unconfirmed, first, 10, 10}, {unconfirmed, second, 50, 50}}},
		{name: "a benched provider's probes", draws: []draws{{benched, second, 600, 600}}, outage: true},
		{name: "others miss, the established confirm", draws: []draws{{established, second, 50, 40}, {unconfirmed, second, 600, 0}, {former, second, 600, 0}, {benched, second, 600, 0}}},
	} {
		history := &verifyDeadHopHistory{confirmedIdTimes: map[server.Id]time.Time{
			// the period that began a day before, and the one before that
			testVerifyDeadHopId(established): second.Add(-settings.DeadHopWindow),
			testVerifyDeadHopId(former):      second.Add(-settings.DeadHopWindow - period),
			testVerifyDeadHopId(benched):     second.Add(-settings.DeadHopWindow),
		}}
		for _, d := range c.draws {
			history.counts = append(history.counts, verifyDeadHopCount{clientId: testVerifyDeadHopId(d.provider), periodStart: d.periodStart, assignments: d.assignments, confirmations: d.confirmations})
		}
		bench := &verifyDeadHopBench{benchedIdTimes: map[server.Id]time.Time{testVerifyDeadHopId(benched): now.Add(-9 * time.Hour)}}
		verdict := judgeVerifyDeadHop(now, history, bench, settings)
		if verdict.outage != c.outage || verdict.outageUnixSeconds[second.Unix()] != c.outage {
			t.Errorf("%s: outage %t, the period leaves the counts %t, want %t", c.name, verdict.outage, verdict.outageUnixSeconds[second.Unix()], c.outage)
		}
		if verdict.outageUnixSeconds[running.Unix()] {
			t.Errorf("%s: the running period leaves the counts", c.name)
		}
	}
}

// Nobody confirmed in the day before: a deployment's first draws, or a day after
// an outage began. Then no draw says whether trails work, and nobody is benched
// until some provider has confirmed and got draws again.
func TestVerifyDeadHopNobodyEstablished(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	silent := newTestVerifyDeadHopRun(DefaultVerifySettings(), start, 100, 100, func(provider int, at time.Time, draw int) bool { return false })
	for silent.now.Before(start.Add(30 * time.Hour)) {
		if change := silent.step(); 0 < len(change.enteredIds) || !silent.outage && start.Add(30*time.Minute).Before(silent.now) {
			t.Fatalf("%s in, with no confirmation ever: guard %t, %d benched", silent.now.Sub(start), silent.outage, len(change.enteredIds))
		}
	}
	// half of them begin to confirm after 30 hours
	begins := start.Add(30 * time.Hour)
	starting := newTestVerifyDeadHopRun(DefaultVerifySettings(), start, 100, 100, func(provider int, at time.Time, draw int) bool {
		return provider%2 == 0 && !at.Before(begins)
	})
	for starting.now.Before(begins.Add(6 * time.Hour)) {
		change := starting.step()
		if starting.now.Before(begins.Add(30*time.Minute)) && 0 < len(change.enteredIds) {
			t.Fatalf("%s before any provider was established %d were benched", begins.Add(30*time.Minute).Sub(starting.now), len(change.enteredIds))
		}
		for _, clientId := range change.enteredIds {
			if clientId[15]%2 == 1 {
				// the odd ids are the even providers
				t.Fatalf("a provider that confirms was benched %s after it began to", starting.now.Sub(begins))
			}
		}
	}
	if len(starting.bench.benchedIdTimes) != 50 {
		t.Fatalf("%d of the 50 silent providers are benched six hours after the others confirm", len(starting.bench.benchedIdTimes))
	}
}

// An epoch refills its cohort with 1,500 providers, 45% of them dead and a tenth
// of them known from the epoch before, at the 2,000 draws an hour of 2026-11-27.
// No dead provider takes more than 21 draws before it is benched, no live one is
// benched, and a trail always finds its seven live hops.
func TestVerifyDeadHopColdStart(t *testing.T) {
	const providers = 1500
	start := time.Date(2026, 12, 1, 18, 30, 0, 0, time.UTC)
	live := func(provider int) bool { return provider%20 < 11 }
	run := newTestVerifyDeadHopRun(DefaultVerifySettings(), start, providers, 167, func(provider int, at time.Time, draw int) bool {
		return live(provider) && testVerifyDeadHopWorks(provider, draw)
	})
	for at := start.Add(-25 * time.Hour); at.Before(start); at = at.Add(run.settings.StatsPeriod) {
		for provider := range providers {
			if provider%20 < 2 {
				run.record(provider, at, true)
			}
		}
	}
	draws := func(wanted bool) (total int) {
		for provider := range providers {
			if live(provider) == wanted {
				total += run.totalDraws[provider]
			}
		}
		return
	}
	var lastDead, lastLive int
	for run.now.Before(start.Add(24 * time.Hour)) {
		change := run.step()
		if run.outage || 0 < change.capHeld {
			t.Fatalf("%s in: guard %t, %d held by the cap", run.now.Sub(start), run.outage, change.capHeld)
		}
		drawableLive := 0
		for provider := range providers {
			if _, benched := run.bench.benchedIdTimes[testVerifyDeadHopId(provider)]; !benched && live(provider) {
				drawableLive += 1
			}
		}
		if drawableLive < 7 {
			t.Fatalf("%s in, a trail finds %d live providers, want at least 7", run.now.Sub(start), drawableLive)
		}
		if run.now.Equal(start.Add(20 * time.Hour)) {
			lastDead, lastLive = draws(false), draws(true)
		}
	}
	for provider := range providers {
		if live(provider) {
			if run.benches[provider] != 0 {
				t.Fatalf("live provider %d was benched", provider)
			}
			continue
		}
		if run.benches[provider] != 1 {
			t.Fatalf("dead provider %d was benched %d times in a day", provider, run.benches[provider])
		}
		if 21 < run.ordinaryDraws[provider] {
			t.Fatalf("dead provider %d took %d draws before its bench, want at most 21", provider, run.ordinaryDraws[provider])
		}
		if 1 < run.totalDraws[provider]-run.ordinaryDraws[provider] {
			t.Fatalf("dead provider %d took %d probes in the 8 hours left of the day", provider, run.totalDraws[provider]-run.ordinaryDraws[provider])
		}
	}
	// from the day's 20th hour on only probes go to dead providers
	dead, drawn := draws(false)-lastDead, draws(false)+draws(true)-lastDead-lastLive
	if drawn < 10*dead {
		t.Fatalf("in the day's last four hours %d of %d draws went to dead providers", dead, drawn)
	}
}

// The recorded 48 hours from an epoch's start, in which the rule before this one
// benched 48 providers in the first 24: 511 here, and nobody that confirmed over
// half of its draws in the day before and in the day after. The hour and three
// quarters without draws on the second day is an outage, and so is the first
// period, before anybody was known.
func TestVerifyDeadHopFixtureReplay(t *testing.T) {
	settings := DefaultVerifySettings()
	start := time.Date(2026, 6, 1, 18, 30, 0, 0, time.UTC)
	providers := map[server.Id][]verifyDeadHopCount{}
	for _, row := range testVerifyDeadHopFixture(t, start, settings) {
		providers[row.ClientId] = append(providers[row.ClientId], verifyDeadHopCount{
			clientId: row.ClientId, periodStart: row.PeriodStart, assignments: row.Assignments, confirmations: row.Confirmations,
		})
	}
	if len(providers) != 1500 {
		t.Fatalf("the fixture has %d providers, want 1,500", len(providers))
	}
	cohort := &verifyDeadHopCohort{size: len(providers), memberIds: map[server.Id]bool{}}
	for clientId := range providers {
		cohort.memberIds[clientId] = true
	}
	// whether a provider confirmed over half of at least five draws in a day
	worked := func(clientId server.Id, from time.Time) bool {
		var assignments, confirmations int64
		for _, count := range providers[clientId] {
			if !count.periodStart.Before(from) && count.periodStart.Before(from.Add(24*time.Hour)) {
				assignments += count.assignments
				confirmations += count.confirmations
			}
		}
		return 5 <= assignments && assignments < 2*confirmations
	}

	bench := &verifyDeadHopBench{benchedIdTimes: map[server.Id]time.Time{}, releasedIdTimes: map[server.Id]time.Time{}}
	benchedAfter := map[time.Duration]int{}
	outagePeriods := map[int]bool{}
	for period := 1; period <= 192; period += 1 {
		// the period that begins now has no row yet
		now := start.Add(time.Duration(period)*settings.StatsPeriod - time.Second)
		history := &verifyDeadHopHistory{confirmedIdTimes: map[server.Id]time.Time{}}
		historyStart := verifyDeadHopHistoryStart(now, settings)
		for clientId, counts := range providers {
			for _, count := range counts {
				switch {
				case now.Before(count.periodStart):
				case !count.periodStart.Before(historyStart):
					history.counts = append(history.counts, count)
				case 0 < count.confirmations && !count.periodStart.Before(historyStart.Add(-settings.DeadHopWindow)):
					history.confirmedIdTimes[clientId] = count.periodStart
				}
			}
		}
		verdict := judgeVerifyDeadHop(now, history, bench, settings)
		for unixSeconds := range verdict.outageUnixSeconds {
			if index := int(time.Unix(unixSeconds, 0).Sub(start) / settings.StatsPeriod); 0 <= index && !time.Unix(unixSeconds, 0).Before(start) {
				outagePeriods[index] = true
			}
		}
		change := changeVerifyDeadHop(now, bench, verdict, []*verifyDeadHopCohort{cohort}, settings)
		if 0 < change.capHeld {
			t.Fatalf("%s in: %d held by the cap", now.Sub(start), change.capHeld)
		}
		for _, clientId := range change.enteredIds {
			if worked(clientId, now.Add(-24*time.Hour)) && worked(clientId, now) {
				t.Errorf("%s in: a provider that confirms over half of its draws was benched", now.Sub(start))
			}
		}
		bench = change.bench
		benchedAfter[time.Duration(period)*settings.StatsPeriod] = len(bench.benchedIdTimes)
	}
	for after, want := range map[time.Duration]int{12 * time.Hour: 149, 24 * time.Hour: 511, 48 * time.Hour: 559} {
		if benchedAfter[after] != want {
			t.Errorf("%d are benched after %s, want %d", benchedAfter[after], after, want)
		}
	}
	want := map[int]bool{0: true}
	for index := 166; index < 173; index += 1 {
		want[index] = true
	}
	if !reflect.DeepEqual(outagePeriods, want) {
		t.Errorf("outage periods %v, want %v", outagePeriods, want)
	}
}

// Past the cap the fewest confirmations per assignment go first, then the most
// assignments, then the lowest id. A provider outside the cohort takes none of
// the cap, and one that leaves makes room for the next.
func TestVerifyDeadHopCapOrder(t *testing.T) {
	settings := DefaultVerifySettings()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	background := testVerifyDeadHopId(100)
	history := func(extra ...verifyDeadHopCount) *verifyDeadHopHistory {
		counts := append([]verifyDeadHopCount{}, extra...)
		for at := now.Add(-25 * time.Hour); at.Before(now); at = at.Add(settings.StatsPeriod) {
			counts = append(counts, verifyDeadHopCount{clientId: background, periodStart: at, assignments: 60, confirmations: 58})
		}
		return &verifyDeadHopHistory{counts: counts, confirmedIdTimes: map[server.Id]time.Time{background: now.Add(-26 * time.Hour)}}
	}
	count := func(provider int, assignments int64, confirmations int64) verifyDeadHopCount {
		return verifyDeadHopCount{clientId: testVerifyDeadHopId(provider), periodStart: now.Add(-time.Hour), assignments: assignments, confirmations: confirmations}
	}
	rows := func() []verifyDeadHopCount {
		return []verifyDeadHopCount{
			count(0, 100, 10), // 10%
			count(1, 30, 3),   // 10%, fewer draws
			count(2, 20, 0),   // 0%, the fewest draws
			count(3, 400, 1),  // 0.25%
			count(4, 25, 0),
			count(5, 25, 0), // as 4, a higher id
			count(6, 100, 11),
			count(7, 19, 0),
			count(50, 100, 9), // outside the cohort
		}
	}
	cohort := &verifyDeadHopCohort{size: 8, memberIds: map[server.Id]bool{}}
	for provider := range 8 {
		cohort.memberIds[testVerifyDeadHopId(provider)] = true
	}
	ids := func(providers ...int) (clientIds []server.Id) {
		for _, provider := range providers {
			clientIds = append(clientIds, testVerifyDeadHopId(provider))
		}
		return
	}

	bench := &verifyDeadHopBench{benchedIdTimes: map[server.Id]time.Time{}, releasedIdTimes: map[server.Id]time.Time{}}
	verdict := judgeVerifyDeadHop(now, history(rows()...), bench, settings)
	candidates := []server.Id{}
	for _, candidate := range verdict.candidates {
		candidates = append(candidates, candidate.clientId)
	}
	if want := ids(4, 5, 2, 3, 50, 0, 1); !slices.Equal(candidates, want) {
		t.Fatalf("candidates %v, want %v", candidates, want)
	}
	cohorts := []*verifyDeadHopCohort{cohort}
	change := changeVerifyDeadHop(now, bench, verdict, cohorts, settings)
	if want := ids(4, 5, 2, 3, 50); !slices.Equal(change.enteredIds, want) || cohort.limit != 4 || cohort.benched != 4 || change.capHeld != 2 {
		t.Fatalf("benched %v, %d of at most %d in the cohort, %d held, want %v, 4 of 4, 2", change.enteredIds, cohort.benched, cohort.limit, change.capHeld, want)
	}
	if len(bench.benchedIdTimes) != 0 {
		t.Fatal("a change altered the bench it was judged on")
	}

	// nothing changed: the same two are held
	verdict = judgeVerifyDeadHop(now, history(rows()...), change.bench, settings)
	again := changeVerifyDeadHop(now, change.bench, verdict, cohorts, settings)
	if len(again.enteredIds) != 0 || again.capHeld != 2 || !reflect.DeepEqual(again.bench.benchedIdTimes, change.bench.benchedIdTimes) {
		t.Fatalf("a second refresh benched %v and held %d", again.enteredIds, again.capHeld)
	}
	// one of them confirms, which leaves one place
	later := now.Add(10 * time.Minute)
	confirmed := verifyDeadHopCount{clientId: testVerifyDeadHopId(2), periodStart: now, assignments: 1, confirmations: 1}
	verdict = judgeVerifyDeadHop(later, history(append(rows(), confirmed)...), again.bench, settings)
	next := changeVerifyDeadHop(later, again.bench, verdict, cohorts, settings)
	if want := ids(0); !slices.Equal(next.enteredIds, want) || next.left != 1 || next.capHeld != 1 || cohort.benched != 4 {
		t.Fatalf("benched %v, %d left, %d held, want %v, 1, 1", next.enteredIds, next.left, next.capHeld, want)
	}
	// a smaller cohort, an epoch's first hour: the bench stands, over the cap
	cohort.size = 4
	verdict = judgeVerifyDeadHop(later, history(rows()...), next.bench, settings)
	over := changeVerifyDeadHop(later, next.bench, verdict, cohorts, settings)
	if len(over.enteredIds) != 0 || over.left != 0 || cohort.benched != 4 || cohort.limit != 2 {
		t.Fatalf("a smaller cohort: benched %v, %d left, %d of at most %d", over.enteredIds, over.left, cohort.benched, cohort.limit)
	}
}

// An epoch ends while the cap holds providers back. Its cohort starts empty, and
// until it has admitted them they count in last epoch's, so the end of an epoch
// benches none of them; admitted, they count in this one's.
func TestVerifyDeadHopCapOutlastsTheEpoch(t *testing.T) {
	settings := DefaultVerifySettings()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	verdict := &verifyDeadHopVerdict{}
	last := &verifyDeadHopCohort{size: 10, memberIds: map[server.Id]bool{}}
	bench := &verifyDeadHopBench{benchedIdTimes: map[server.Id]time.Time{}, releasedIdTimes: map[server.Id]time.Time{}}
	for provider := range 10 {
		clientId := testVerifyDeadHopId(provider)
		last.memberIds[clientId] = true
		if provider < 5 {
			bench.benchedIdTimes[clientId] = now.Add(-time.Hour)
		} else if provider < 8 {
			verdict.candidates = append(verdict.candidates, verifyDeadHopCandidate{clientId: clientId, assignments: 20})
		}
	}
	// a provider of neither cohort takes no cap
	verdict.candidates = append(verdict.candidates, verifyDeadHopCandidate{clientId: testVerifyDeadHopId(50), assignments: 20})
	this := &verifyDeadHopCohort{memberIds: map[server.Id]bool{}}
	change := changeVerifyDeadHop(now, bench, verdict, []*verifyDeadHopCohort{this, last}, settings)
	if want := []server.Id{testVerifyDeadHopId(50)}; !slices.Equal(change.enteredIds, want) || change.capHeld != 3 || this.benched != 0 || last.benched != 5 || last.limit != 5 {
		t.Fatalf("the epoch's end benched %v and held %d, want %v and 3", change.enteredIds, change.capHeld, want)
	}
	// this epoch has admitted four, two of them candidates
	this.size = 4
	for _, provider := range []int{5, 6, 8, 9} {
		this.memberIds[testVerifyDeadHopId(provider)] = true
	}
	change = changeVerifyDeadHop(now, bench, verdict, []*verifyDeadHopCohort{this, last}, settings)
	if want := []server.Id{testVerifyDeadHopId(5), testVerifyDeadHopId(6), testVerifyDeadHopId(50)}; !slices.Equal(change.enteredIds, want) || change.capHeld != 1 || this.benched != 2 || this.limit != 2 || last.benched != 7 {
		t.Fatalf("an epoch of four benched %v and held %d, %d of at most %d of its own, want %v and 1", change.enteredIds, change.capHeld, this.benched, this.limit, want)
	}
}

// A provider that went away leaves the bench a month after it was benched, not
// while it gets assignments, and not in a validator's pause of days. The time of
// a bench that ended is forgotten once the window has passed it.
func TestVerifyDeadHopAbsence(t *testing.T) {
	settings := DefaultVerifySettings()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	recent, old, probed, released, forgotten := testVerifyDeadHopId(0), testVerifyDeadHopId(1), testVerifyDeadHopId(2), testVerifyDeadHopId(3), testVerifyDeadHopId(4)
	bench := &verifyDeadHopBench{
		benchedIdTimes: map[server.Id]time.Time{
			recent: now.Add(-settings.DeadHopAbsence + time.Minute),
			old:    now.Add(-settings.DeadHopAbsence - time.Minute),
			probed: now.Add(-settings.DeadHopAbsence - time.Minute),
		},
		releasedIdTimes: map[server.Id]time.Time{
			released:  now.Add(-settings.DeadHopWindow + time.Minute),
			forgotten: now.Add(-settings.DeadHopWindow - time.Minute),
		},
	}
	history := &verifyDeadHopHistory{counts: []verifyDeadHopCount{{clientId: probed, periodStart: now.Add(-8 * time.Hour), assignments: 1}}}
	verdict := judgeVerifyDeadHop(now, history, bench, settings)
	change := changeVerifyDeadHop(now, bench, verdict, nil, settings)
	benched := []server.Id{}
	for clientId := range change.bench.benchedIdTimes {
		benched = append(benched, clientId)
	}
	slices.SortFunc(benched, server.Id.Cmp)
	if !slices.Equal(benched, []server.Id{recent, probed}) || change.left != 1 {
		t.Fatalf("benched %v, %d left, want %v and 1", benched, change.left, []server.Id{recent, probed})
	}
	if want := map[server.Id]time.Time{released: bench.releasedIdTimes[released]}; !reflect.DeepEqual(change.bench.releasedIdTimes, want) {
		t.Fatalf("release times %v, want %v", change.bench.releasedIdTimes, want)
	}
}
