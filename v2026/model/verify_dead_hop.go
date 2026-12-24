package model

// verify_dead_hop.go — the dead-hop bench of the verify next-hop draw (owner
// decisions 2026-11-04, option (a) of the 11-03 validator dead-hop root cause,
// and 2026-12-02, the rule below, on the numbers of its replay).
//
// Why: an assignment the provider never confirms ends the validator's trail at
// that hop, and some providers confirm next to nothing. Admission checks a
// candidate's identity, live egress and provide mode, never its outcomes, so
// the cohort re-admits the same carried members every epoch
// (verify_cohort_model.go), and every 8-hop trail that draws one of them fails.
// Per-provider outcomes are close to all or nothing, and they last: in the
// public /verify/stats index for 2026-11-28 to 12-02, 90% of the providers that
// confirmed nothing on a day confirmed nothing on the next, and 98.9% of those
// that confirmed over half stayed there.
//
// The rule, over the 15-minute rows of verify_provider_stats:
//   - In: at least DeadHopAssignments (20) assignments in the trailing
//     DeadHopWindow (24 h), and at most DeadHopConfirmedPercent (10%) of them
//     confirmed.
//   - On the bench: every draw skips the provider, except that it may be drawn
//     once per DeadHopProbeInterval (8 h), the first time one interval after it
//     was benched, so that one that comes back can confirm again.
//   - Out: its first confirmation in a period that began after it was benched.
//     Its count starts afresh: only periods that began after its release count
//     toward another bench. A provider with no assignment in the window that
//     was benched over DeadHopAbsence (30 days) ago leaves too.
//   - Outages: the draws of providers that confirmed in the day before say
//     whether trails work at all. Two adjacent periods with fewer than
//     DeadHopOutageDraws (50) such draws, or with under DeadHopOutagePercent
//     (50%) of them confirmed, are an outage and leave every provider's count.
//     While the last two complete periods are one, nobody goes on the bench and
//     no probe is drawn. A probe sent in one is given back, as is a draw that
//     took a probe and recorded no assignment (a poisoned trail's, §9): the
//     provider's next probe is due at once.
//   - Cap: at most DeadHopCohortPercent (50%) of this epoch's cohort, or of the
//     eligible set without one, goes on the bench, the members with the fewest
//     confirmations per assignment first. The others stay in the draw. Members
//     that this epoch has not admitted yet count in last epoch's cohort, under
//     the same cap, so an epoch's end benches nobody the cap held back. The cap
//     ends no bench.
//
// Why these values, on a replay of the draws of the epoch that began on
// 2026-11-27. It refilled its cohort with 1,500 members of which about 45%
// confirmed nothing. 1.6% of the trails completed on its first full day, and
// 25% on its fourth, once the rule before this one (no confirmation of 50, then
// a probe every 4 h) had caught up. Under this rule 34% and 43% would have.
//   - 20 assignments: 30 loses half of the first day's gain, and 10 adds to
//     that day only, with twice the benches of providers that work at times.
//   - 10%: 20% adds 1 to 2 points and about doubles the benches of providers
//     that work in the next day. Neither benched a provider that confirmed over
//     half of its draws in the 24 h before and in the 24 h after.
//   - 8 h: probes every 4 h are 2.9% of the draws and cost about 11 points, and
//     every 8 h they are 1.5%. The bench of a provider that works again lasts
//     8.2 h (p50).
//   - The outage guard: a total outage of 26 h benches 84 to 86% of the working
//     providers without it and 1% with it. Stopping the benches alone, with the
//     outage's draws still counted, benches 73% once it ends.
//   - The cap: 43% of that cohort was dead, so half has room for all of them.
//     It bounds a fault that the guard does not see.
//
// Payout and Wilson inputs: the counts are the verify_provider_stats rollup,
// the rows that feed the Wilson reliability of the audit rollups and of the
// release payout artifact (GetStEpochClientReliability, protocol.ReliabilityPPM
// with ReliabilityAMin). The bench only reads them. A skipped draw is not an
// assignment and is not recorded as a miss: that would be a payout-policy
// change, which the owner did not take. With no confirmation a provider's
// reliability is 0 at any exposure, so one with no confirmation in the payout
// epoch earns nothing with or without the skipped draws, and one that confirmed
// keeps the reliability of the assignments it actually got. Pool pay from
// settlement v2 on is by verified usage alone and reads none of this.
//
// The bench is in Redis: the set every draw reads, and beside it, in the same
// cluster slot, when each provider was benched or released. One api process at
// a time recomputes it from Postgres when the shared refresh marker lapses,
// every DeadHopRefreshInterval, and replaces it in one script, which refuses a
// refresh that read an older bench. A refresh that fails keeps the last bench
// and never fails the draw. A bench nobody refreshes lapses after two windows,
// and an empty set is the draw as it was before the bench. The outages are a
// function of the rows, so they survive anything Redis loses. When Redis loses
// the bench, the next refresh benches every provider whose rows still qualify.
// The long benched, whose last day holds only probes, earn it again, and one
// released in about the last half hour can be benched again on its rows from
// before, until its next probe.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The providers on the bench: client ids, replaced by each refresh.
const verifyDeadHopKey = "verify_dead_hop"

// The rest of the bench. The hash tag is the set's whole key, so all four keys
// share one cluster slot and one script replaces them.
const (
	// client id -> unix ms it was benched
	verifyDeadHopBenchedKey = "{verify_dead_hop}benched"
	// client id -> unix ms its bench ended, kept for one window
	verifyDeadHopReleasedKey = "{verify_dead_hop}released"
	// the last refresh: its generation and verifyDeadHopStateFields
	verifyDeadHopStateKey = "{verify_dead_hop}state"
)

// What a refresh leaves for the draws and the gauges: the outage guard (1 while
// it holds), the providers on the bench, those of them in the cohort, the most
// the cohort may have there, and the providers the cap left in the draw.
func verifyDeadHopStateFields() []string {
	return []string{"outage", "benched", "cohort_benched", "cohort_limit", "cap_held"}
}

// Held for one refresh interval by the process that refreshes.
const verifyDeadHopRefreshKey = "verify_dead_hop_refresh"

// A benched provider's probe slot, held for one probe interval from its bench
// and from each probe. Its value is the probe's unix ms, or
// verifyDeadHopProbeSettled when no probe waits for its outcome.
func verifyDeadHopProbeKey(clientId string) string {
	return fmt.Sprintf("{vdhp_%s}", clientId)
}

const verifyDeadHopProbeSettled = "0"

// What became of a probe, as a metric label.
const (
	verifyDeadHopProbeConfirmed = "confirmed"
	verifyDeadHopProbeMissed    = "missed"
	verifyDeadHopProbeReturned  = "returned"
)

var (
	verifyDeadHopProbes = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "verify_dead_hop", Name: "probes_total",
		Help: "Verify next hops assigned to a provider on the dead-hop bench (at most 10% confirmed of at least 20 assignments in 24 h): at most one per provider every probe interval, so a provider that comes back can confirm again.",
	})
	verifyDeadHopProbeOutcomes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "verify_dead_hop", Name: "probe_outcomes_total",
		Help: "Probes of benched providers by outcome: confirmed (the provider left the bench and its count starts afresh), missed, or returned (sent in an outage, or never recorded as an assignment, so the next one is due at once). Counted by the refresh that learns the outcome.",
	}, []string{"outcome"})
	verifyDeadHopRefreshes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "verify_dead_hop", Name: "refreshes_total",
		Help: "Dead-hop bench refreshes from verify_provider_stats, by result (ok, failed). A failed refresh keeps the last bench.",
	}, []string{"result"})
	verifyDeadHopBenched = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "verify_dead_hop", Name: "benched",
		Help: "Providers on the dead-hop bench after the last refresh, in this epoch's cohort or not.",
	})
	verifyDeadHopCohortBenched = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "verify_dead_hop", Name: "cohort_benched",
		Help: "Members of this epoch's cohort (of the eligible set without one) on the dead-hop bench after the last refresh.",
	})
	verifyDeadHopCohortLimit = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "verify_dead_hop", Name: "cohort_limit",
		Help: "The most members of this epoch's cohort the dead-hop bench takes: half of it.",
	})
	verifyDeadHopCapReached = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "verify_dead_hop", Name: "cap_reached",
		Help: "1 while the cap keeps in the draw a provider that the dead-hop rule would bench: half of the cohort is on the bench.",
	})
	verifyDeadHopCapHeld = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "verify_dead_hop", Name: "cap_held_total",
		Help: "Providers the cap kept in the draw, counted at each refresh: those with the most confirmations per assignment.",
	})
	verifyDeadHopOutage = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "verify_dead_hop", Name: "outage_guard_active",
		Help: "1 while the last two complete stats periods are an outage (fewer than 50 draws of providers that confirmed in the day before, or under half of those confirmed): nobody goes on the dead-hop bench, no probe is drawn, and those periods leave every provider's count.",
	})
)

func init() {
	for _, outcome := range []string{verifyDeadHopProbeConfirmed, verifyDeadHopProbeMissed, verifyDeadHopProbeReturned} {
		verifyDeadHopProbeOutcomes.WithLabelValues(outcome)
	}
	prometheus.MustRegister(
		verifyDeadHopProbes, verifyDeadHopProbeOutcomes, verifyDeadHopRefreshes,
		verifyDeadHopBenched, verifyDeadHopCohortBenched, verifyDeadHopCohortLimit,
		verifyDeadHopCapReached, verifyDeadHopCapHeld, verifyDeadHopOutage,
	)
}

func verifyDeadHopEnabled(settings *VerifySettings) bool {
	return 0 < settings.DeadHopAssignments && 0 < settings.DeadHopWindow && 0 < settings.DeadHopRefreshInterval
}

// A bench that no refresh replaces lapses after this: two windows, so that a day
// without draws leaves it standing.
func verifyDeadHopTtl(settings *VerifySettings) time.Duration {
	return 2 * settings.DeadHopWindow
}

// Refreshes the bench when the shared marker has lapsed, and sets this process's
// gauges to the last refresh, whichever process ran it. One process takes the
// marker per interval and refreshes inline: each /verify step already writes to
// Postgres, and this read is smaller. A failed refresh is counted and logged,
// and the draw goes on with the last bench.
func refreshVerifyDeadHopIfDue(ctx context.Context, settings *VerifySettings) {
	if !verifyDeadHopEnabled(settings) {
		return
	}
	due := false
	server.Redis(ctx, func(r server.RedisClient) {
		var dueCmd *redis.BoolCmd
		var stateCmd *redis.SliceCmd
		_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			dueCmd = pipe.SetNX(ctx, verifyDeadHopRefreshKey, server.NowUtc().UnixMilli(), settings.DeadHopRefreshInterval)
			stateCmd = pipe.HMGet(ctx, verifyDeadHopStateKey, verifyDeadHopStateFields()...)
			return nil
		})
		server.Raise(err)
		due = dueCmd.Val()
		observeVerifyDeadHop(stateCmd.Val())
	})
	if !due {
		return
	}
	// a caller that goes away does not leave the bench stale for an interval
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settings.DeadHopRefreshTimeout)
	defer cancel()
	server.HandleError(func() {
		refreshVerifyDeadHop(refreshCtx, server.NowUtc(), settings)
		verifyDeadHopRefreshes.WithLabelValues("ok").Inc()
	}, func(err error) {
		verifyDeadHopRefreshes.WithLabelValues("failed").Inc()
		glog.Infof("[verify]dead-hop bench refresh failed; draws keep the last bench: %s\n", err)
	})
}

// Sets the gauges from the values of verifyDeadHopStateFields. A value that is
// absent or malformed reads zero.
func observeVerifyDeadHop(values []any) {
	number := func(i int) float64 {
		if len(values) <= i {
			return 0
		}
		text, _ := values[i].(string)
		value, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return 0
		}
		return float64(value)
	}
	verifyDeadHopOutage.Set(number(0))
	verifyDeadHopBenched.Set(number(1))
	verifyDeadHopCohortBenched.Set(number(2))
	verifyDeadHopCohortLimit.Set(number(3))
	verifyDeadHopCapReached.Set(min(1, number(4)))
}

// One provider's row of the rollup.
type verifyDeadHopCount struct {
	clientId      server.Id
	periodStart   time.Time
	assignments   int64
	confirmations int64
}

// The rows one refresh judges.
type verifyDeadHopHistory struct {
	// the rows of the window and of the period before it
	counts []verifyDeadHopCount
	// each provider's last period with a confirmation in the window before
	// those rows
	confirmedIdTimes map[server.Id]time.Time
}

// The first period a refresh at now reads: the one before the window's first,
// which the outage guard pairs with it.
func verifyDeadHopHistoryStart(now time.Time, settings *VerifySettings) time.Time {
	return VerifyStatsPeriodStart(now.Add(-settings.DeadHopWindow-settings.StatsPeriod), settings)
}

// Two indexed reads of the rollup: about 40,000 rows, and one aggregate over
// the window before them.
func readVerifyDeadHopHistory(ctx context.Context, now time.Time, settings *VerifySettings) *verifyDeadHopHistory {
	var history *verifyDeadHopHistory
	start := verifyDeadHopHistoryStart(now, settings)
	server.Db(ctx, func(conn server.PgConn) {
		history = &verifyDeadHopHistory{confirmedIdTimes: map[server.Id]time.Time{}}
		result, err := conn.Query(
			ctx,
			`
			SELECT
				client_id,
				period_start,
				assignments,
				confirmations
			FROM verify_provider_stats
			WHERE $1 <= period_start AND period_start <= $2
			`,
			start,
			now.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var count verifyDeadHopCount
				server.Raise(result.Scan(&count.clientId, &count.periodStart, &count.assignments, &count.confirmations))
				history.counts = append(history.counts, count)
			}
		})
		result, err = conn.Query(
			ctx,
			`
			SELECT
				client_id,
				MAX(period_start)
			FROM verify_provider_stats
			WHERE $1 <= period_start AND period_start < $2 AND 0 < confirmations
			GROUP BY client_id
			`,
			start.Add(-settings.DeadHopWindow),
			start,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				var periodStart time.Time
				server.Raise(result.Scan(&clientId, &periodStart))
				history.confirmedIdTimes[clientId] = periodStart
			}
		})
	})
	return history
}

// Who is on the bench, and who left it in the last window.
type verifyDeadHopBench struct {
	// advances with every refresh
	generation int64
	// when each benched provider was benched
	benchedIdTimes map[server.Id]time.Time
	// when the last bench of each other one ended
	releasedIdTimes map[server.Id]time.Time
}

// Reads the bench a refresh starts from. A member of the set with no bench time
// was put there by a release from before these times, whose rule was no
// confirmation in the window. It counts as benched one window ago, so a
// confirmation in the window ends its bench, as it did then.
func readVerifyDeadHopBench(ctx context.Context, r server.RedisClient, now time.Time, settings *VerifySettings) *verifyDeadHopBench {
	var membersCmd *redis.StringSliceCmd
	var benchedCmd, releasedCmd *redis.MapStringStringCmd
	var generationCmd *redis.SliceCmd
	_, err := r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		membersCmd = pipe.SMembers(ctx, verifyDeadHopKey)
		benchedCmd = pipe.HGetAll(ctx, verifyDeadHopBenchedKey)
		releasedCmd = pipe.HGetAll(ctx, verifyDeadHopReleasedKey)
		generationCmd = pipe.HMGet(ctx, verifyDeadHopStateKey, "generation")
		return nil
	})
	server.Raise(err)

	parseIdTimes := func(values map[string]string) map[server.Id]time.Time {
		idTimes := map[server.Id]time.Time{}
		for member, value := range values {
			clientId, idErr := server.ParseId(member)
			unixMillis, timeErr := strconv.ParseInt(value, 10, 64)
			if idErr == nil && timeErr == nil {
				idTimes[clientId] = time.UnixMilli(unixMillis).UTC()
			}
		}
		return idTimes
	}
	bench := &verifyDeadHopBench{
		benchedIdTimes:  parseIdTimes(benchedCmd.Val()),
		releasedIdTimes: parseIdTimes(releasedCmd.Val()),
	}
	if generation, ok := generationCmd.Val()[0].(string); ok {
		bench.generation, err = strconv.ParseInt(generation, 10, 64)
		server.Raise(err)
	}
	for _, member := range membersCmd.Val() {
		clientId, err := server.ParseId(member)
		if err != nil {
			continue
		}
		if _, ok := bench.benchedIdTimes[clientId]; !ok {
			bench.benchedIdTimes[clientId] = now.Add(-settings.DeadHopWindow)
		}
	}
	return bench
}

// A provider the rule benches, with the draws it counted.
type verifyDeadHopCandidate struct {
	clientId      server.Id
	assignments   int64
	confirmations int64
}

// One provider's stats period.
type verifyDeadHopPeriod struct {
	clientId    server.Id
	unixSeconds int64
}

// What one refresh decides, before the cap.
type verifyDeadHopVerdict struct {
	// the last two complete periods are an outage
	outage bool
	// the starts of the outage periods, in unix seconds
	outageUnixSeconds map[int64]bool
	// the window's periods in which a benched provider got an assignment
	assignedPeriods map[verifyDeadHopPeriod]bool
	// benched providers that confirmed
	releasedIds []server.Id
	// benched providers that went away
	absentIds []server.Id
	// the fewest confirmations per assignment first
	candidates []verifyDeadHopCandidate
}

// Applies the rule to the rows at now. Orders the rows by provider and period.
func judgeVerifyDeadHop(now time.Time, history *verifyDeadHopHistory, bench *verifyDeadHopBench, settings *VerifySettings) *verifyDeadHopVerdict {
	slices.SortFunc(history.counts, func(a verifyDeadHopCount, b verifyDeadHopCount) int {
		return cmp.Or(a.clientId.Cmp(b.clientId), a.periodStart.Compare(b.periodStart))
	})
	verdict := &verifyDeadHopVerdict{assignedPeriods: map[verifyDeadHopPeriod]bool{}}
	verdict.outage, verdict.outageUnixSeconds = findVerifyDeadHopOutages(now, history, bench, settings)

	windowStart := now.Add(-settings.DeadHopWindow)
	idCandidates := map[server.Id]*verifyDeadHopCandidate{}
	confirmedIds, assignedIds := map[server.Id]bool{}, map[server.Id]bool{}
	for _, count := range history.counts {
		if count.periodStart.Before(windowStart) || now.Before(count.periodStart) {
			continue
		}
		if benchedTime, ok := bench.benchedIdTimes[count.clientId]; ok {
			// a confirmation counts in an outage too
			if 0 < count.confirmations && !count.periodStart.Before(benchedTime) {
				confirmedIds[count.clientId] = true
			}
			if 0 < count.assignments {
				assignedIds[count.clientId] = true
				verdict.assignedPeriods[verifyDeadHopPeriod{clientId: count.clientId, unixSeconds: count.periodStart.Unix()}] = true
			}
			continue
		}
		if verdict.outageUnixSeconds[count.periodStart.Unix()] || count.periodStart.Before(bench.releasedIdTimes[count.clientId]) {
			continue
		}
		candidate, ok := idCandidates[count.clientId]
		if !ok {
			candidate = &verifyDeadHopCandidate{clientId: count.clientId}
			idCandidates[count.clientId] = candidate
		}
		candidate.assignments += count.assignments
		candidate.confirmations += count.confirmations
	}

	for clientId, benchedTime := range bench.benchedIdTimes {
		if confirmedIds[clientId] {
			verdict.releasedIds = append(verdict.releasedIds, clientId)
		} else if 0 < settings.DeadHopAbsence && !assignedIds[clientId] && benchedTime.Before(now.Add(-settings.DeadHopAbsence)) {
			verdict.absentIds = append(verdict.absentIds, clientId)
		}
	}
	if !verdict.outage {
		for _, candidate := range idCandidates {
			if settings.DeadHopAssignments <= candidate.assignments &&
				100*candidate.confirmations <= settings.DeadHopConfirmedPercent*candidate.assignments {
				verdict.candidates = append(verdict.candidates, *candidate)
			}
		}
	}
	slices.SortFunc(verdict.candidates, func(a verifyDeadHopCandidate, b verifyDeadHopCandidate) int {
		return cmp.Or(
			cmp.Compare(a.confirmations*b.assignments, b.confirmations*a.assignments),
			cmp.Compare(b.assignments, a.assignments),
			a.clientId.Cmp(b.clientId),
		)
	})
	return verdict
}

// Judges every pair of adjacent complete periods of the history, whose rows are
// ordered by provider and period. A provider's draws in a period say whether
// trails work when it confirmed in the window before that period. A benched
// provider's draws are its probes and say nothing. Returns whether the last pair
// is an outage, and the periods of each pair that is.
func findVerifyDeadHopOutages(now time.Time, history *verifyDeadHopHistory, bench *verifyDeadHopBench, settings *VerifySettings) (outage bool, outageUnixSeconds map[int64]bool) {
	start := verifyDeadHopHistoryStart(now, settings)
	// the running period is not complete
	end := VerifyStatsPeriodStart(now, settings)
	type draws struct {
		assignments   int64
		confirmations int64
	}
	periodDraws := make([]draws, int(end.Sub(start)/settings.StatsPeriod))

	var clientId server.Id
	var confirmedTime time.Time
	for i, count := range history.counts {
		if i == 0 || count.clientId != clientId {
			clientId = count.clientId
			confirmedTime = history.confirmedIdTimes[clientId]
		}
		established := !confirmedTime.IsZero() && !confirmedTime.Before(count.periodStart.Add(-settings.DeadHopWindow))
		benchedTime, benched := bench.benchedIdTimes[clientId]
		probe := benched && !count.periodStart.Before(benchedTime)
		period := int(count.periodStart.Sub(start) / settings.StatsPeriod)
		if established && !probe && 0 <= period && period < len(periodDraws) {
			periodDraws[period].assignments += count.assignments
			periodDraws[period].confirmations += count.confirmations
		}
		if 0 < count.confirmations {
			confirmedTime = count.periodStart
		}
	}

	outageUnixSeconds = map[int64]bool{}
	for period := 1; period < len(periodDraws); period += 1 {
		assignments := periodDraws[period-1].assignments + periodDraws[period].assignments
		confirmations := periodDraws[period-1].confirmations + periodDraws[period].confirmations
		outage = assignments < settings.DeadHopOutageDraws || 100*confirmations < settings.DeadHopOutagePercent*assignments
		if outage {
			periodStart := start.Add(time.Duration(period) * settings.StatsPeriod)
			outageUnixSeconds[periodStart.Unix()] = true
			outageUnixSeconds[periodStart.Add(-settings.StatsPeriod).Unix()] = true
		}
	}
	return
}

// Providers the cap counts together.
type verifyDeadHopCohort struct {
	size int
	// which of the benched providers and the candidates are members
	memberIds map[server.Id]bool
	// the members on the bench, and the most there may be
	benched int
	limit   int
}

// The bench one refresh leaves.
type verifyDeadHopChange struct {
	bench *verifyDeadHopBench
	// providers this refresh benched
	enteredIds []server.Id
	left       int
	// candidates the cap keeps in the draw
	capHeld int
}

// Applies a verdict, within the cap, to the bench it was judged on. A candidate
// counts in the first cohort it is a member of; one in none takes no cap. Sets
// the cohorts' benched members and limits.
func changeVerifyDeadHop(now time.Time, bench *verifyDeadHopBench, verdict *verifyDeadHopVerdict, cohorts []*verifyDeadHopCohort, settings *VerifySettings) *verifyDeadHopChange {
	next := &verifyDeadHopBench{
		generation:      bench.generation + 1,
		benchedIdTimes:  maps.Clone(bench.benchedIdTimes),
		releasedIdTimes: map[server.Id]time.Time{},
	}
	change := &verifyDeadHopChange{
		bench: next,
		left:  len(verdict.releasedIds) + len(verdict.absentIds),
	}
	for clientId, releasedTime := range bench.releasedIdTimes {
		if now.Add(-settings.DeadHopWindow).Before(releasedTime) {
			next.releasedIdTimes[clientId] = releasedTime
		}
	}
	for _, clientId := range verdict.releasedIds {
		delete(next.benchedIdTimes, clientId)
		next.releasedIdTimes[clientId] = now
	}
	for _, clientId := range verdict.absentIds {
		delete(next.benchedIdTimes, clientId)
	}
	for _, cohort := range cohorts {
		cohort.limit = cohort.size * settings.DeadHopCohortPercent / 100
		cohort.benched = 0
		for clientId := range next.benchedIdTimes {
			if cohort.memberIds[clientId] {
				cohort.benched += 1
			}
		}
	}
	for _, candidate := range verdict.candidates {
		i := slices.IndexFunc(cohorts, func(cohort *verifyDeadHopCohort) bool {
			return cohort.memberIds[candidate.clientId]
		})
		if 0 <= i && cohorts[i].limit <= cohorts[i].benched {
			change.capHeld += 1
			continue
		}
		for _, cohort := range cohorts {
			if cohort.memberIds[candidate.clientId] {
				cohort.benched += 1
			}
		}
		next.benchedIdTimes[candidate.clientId] = now
		delete(next.releasedIdTimes, candidate.clientId)
		change.enteredIds = append(change.enteredIds, candidate.clientId)
	}
	return change
}

// Replaces the bench, unless another refresh replaced the one it was judged on.
// The generation is read before the first write.
//
//	KEYS[1] the set, KEYS[2] bench times, KEYS[3] release times, KEYS[4] state
//	ARGV[1] the generation judged, ARGV[2] the new one, ARGV[3] ttl ms,
//	ARGV[4] how many bench times and ARGV[5] how many release times follow the
//	state, each an id and its unix ms, ARGV[6..10] verifyDeadHopStateFields
const verifyDeadHopCommitScript = `
if (redis.call('HGET', KEYS[4], 'generation') or '0') ~= ARGV[1] then
  return 0
end
redis.call('DEL', KEYS[1], KEYS[2], KEYS[3])
local i = 11
for _ = 1, tonumber(ARGV[4]) do
  redis.call('SADD', KEYS[1], ARGV[i])
  redis.call('HSET', KEYS[2], ARGV[i], ARGV[i + 1])
  i = i + 2
end
for _ = 1, tonumber(ARGV[5]) do
  redis.call('HSET', KEYS[3], ARGV[i], ARGV[i + 1])
  i = i + 2
end
redis.call('HSET', KEYS[4], 'generation', ARGV[2], 'outage', ARGV[6], 'benched', ARGV[7], 'cohort_benched', ARGV[8], 'cohort_limit', ARGV[9], 'cap_held', ARGV[10])
for k = 1, 4 do
  redis.call('PEXPIRE', KEYS[k], ARGV[3])
end
return 1
`

// Replaces the bench of the given generation, with the state of the cohort this
// epoch draws. False when another refresh replaced it first, and that one's
// bench stands.
func commitVerifyDeadHop(ctx context.Context, r server.RedisClient, generation int64, change *verifyDeadHopChange, cohort *verifyDeadHopCohort, outage bool, settings *VerifySettings) bool {
	outageFlag := 0
	if outage {
		outageFlag = 1
	}
	args := []any{
		generation,
		change.bench.generation,
		verifyDeadHopTtl(settings).Milliseconds(),
		len(change.bench.benchedIdTimes),
		len(change.bench.releasedIdTimes),
		outageFlag,
		len(change.bench.benchedIdTimes),
		cohort.benched,
		cohort.limit,
		change.capHeld,
	}
	for clientId, benchedTime := range change.bench.benchedIdTimes {
		args = append(args, clientId.String(), benchedTime.UnixMilli())
	}
	for clientId, releasedTime := range change.bench.releasedIdTimes {
		args = append(args, clientId.String(), releasedTime.UnixMilli())
	}
	keys := []string{verifyDeadHopKey, verifyDeadHopBenchedKey, verifyDeadHopReleasedKey, verifyDeadHopStateKey}
	committed, err := r.Eval(ctx, verifyDeadHopCommitScript, keys, args...).Int()
	server.Raise(err)
	return committed == 1
}

// Records a probe's outcome in its slot: the slot is given back, or keeps its
// time with no probe waiting. A slot another probe has taken since is left.
//
//	KEYS[1] probe slot
//	ARGV[1] the probe's unix ms, ARGV[2] '1' to give the slot back,
//	ARGV[3] the value of a slot with no probe waiting
const verifyDeadHopSettleScript = `
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
  return 0
end
if ARGV[2] == '1' then
  redis.call('DEL', KEYS[1])
else
  redis.call('SET', KEYS[1], ARGV[3], 'KEEPTTL')
end
return 1
`

// Settles the probes of the given benched providers whose outcome is known. A
// probe's period and the one after it have to be complete: then its assignment
// and its confirmation would be in the rows, and the outage guard has judged its
// period. One sent in an outage is given back, and so is one without an
// assignment in its period or, for a request that straddled two, in the one
// before; any other missed. A time from before the rows is a slot that an
// earlier release took, without times, and lapses on its own.
func settleVerifyDeadHopProbes(ctx context.Context, r server.RedisClient, now time.Time, clientIds []server.Id, verdict *verifyDeadHopVerdict, settings *VerifySettings) (missed int, returned int) {
	if len(clientIds) == 0 {
		return
	}
	slotCmds := make([]*redis.StringCmd, len(clientIds))
	_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for i, clientId := range clientIds {
			slotCmds[i] = pipe.Get(ctx, verifyDeadHopProbeKey(clientId.String()))
		}
		return nil
	})
	if err != nil && !errors.Is(err, redis.Nil) {
		server.Raise(err)
	}
	end := VerifyStatsPeriodStart(now, settings)
	for i, clientId := range clientIds {
		slot, err := slotCmds[i].Result()
		if errors.Is(err, redis.Nil) {
			continue
		}
		server.Raise(err)
		unixMillis, err := strconv.ParseInt(slot, 10, 64)
		if err != nil || slot == verifyDeadHopProbeSettled {
			continue
		}
		periodStart := VerifyStatsPeriodStart(time.UnixMilli(unixMillis), settings)
		if end.Before(periodStart.Add(2*settings.StatsPeriod)) || periodStart.Before(verifyDeadHopHistoryStart(now, settings)) {
			continue
		}
		assigned := verdict.assignedPeriods[verifyDeadHopPeriod{clientId: clientId, unixSeconds: periodStart.Unix()}] ||
			verdict.assignedPeriods[verifyDeadHopPeriod{clientId: clientId, unixSeconds: periodStart.Add(-settings.StatsPeriod).Unix()}]
		giveBack := 0
		if !assigned || verdict.outageUnixSeconds[periodStart.Unix()] {
			giveBack = 1
		}
		settled, err := r.Eval(
			ctx,
			verifyDeadHopSettleScript,
			[]string{verifyDeadHopProbeKey(clientId.String())},
			slot, giveBack, verifyDeadHopProbeSettled,
		).Int()
		server.Raise(err)
		if settled == 1 {
			if giveBack == 1 {
				returned += 1
			} else {
				missed += 1
			}
		}
	}
	return
}

// Applies the rule at now to the verify_provider_stats rows and replaces the
// bench. Returns how many providers are on it, and how many entered and left.
func refreshVerifyDeadHop(ctx context.Context, now time.Time, settings *VerifySettings) (benched int, entered int, left int) {
	history := readVerifyDeadHopHistory(ctx, now, settings)
	// the providers a draw takes: every eligible one, or with a cohort this
	// epoch's and, until it has admitted them, last epoch's
	cohortKeys := []string{verifyEligibleKey}
	epochKnown := true
	if 0 < settings.CohortSize {
		var epoch uint64
		epoch, epochKnown = verifyCohortEpoch(ctx, settings.CohortDeploymentKey)
		cohortKeys = []string{newVerifyCohortKeys(settings.CohortDeploymentKey, epoch).epoch}
		if 0 < epoch {
			cohortKeys = append(cohortKeys, newVerifyCohortKeys(settings.CohortDeploymentKey, epoch-1).epoch)
		}
	}

	var verdict *verifyDeadHopVerdict
	var cohorts []*verifyDeadHopCohort
	var change *verifyDeadHopChange
	var missed, returned int
	committed := false
	server.Redis(ctx, func(r server.RedisClient) {
		bench := readVerifyDeadHopBench(ctx, r, now, settings)
		verdict = judgeVerifyDeadHop(now, history, bench, settings)
		if !epochKnown {
			// no draw assigns anyone, and nobody is benched
			verdict.candidates = nil
		}
		clientIds := slices.Collect(maps.Keys(bench.benchedIdTimes))
		for _, candidate := range verdict.candidates {
			clientIds = append(clientIds, candidate.clientId)
		}
		args := make([]any, len(clientIds))
		for i, clientId := range clientIds {
			args[i] = clientId.String()
		}
		cohorts = nil
		for _, cohortKey := range cohortKeys {
			cohort := &verifyDeadHopCohort{memberIds: map[server.Id]bool{}}
			size, err := r.SCard(ctx, cohortKey).Result()
			server.Raise(err)
			cohort.size = int(size)
			if 0 < len(clientIds) {
				in, err := r.SMIsMember(ctx, cohortKey, args...).Result()
				server.Raise(err)
				for i, clientId := range clientIds {
					cohort.memberIds[clientId] = in[i]
				}
			}
			cohorts = append(cohorts, cohort)
		}
		change = changeVerifyDeadHop(now, bench, verdict, cohorts, settings)

		// a provider's first probe comes one interval after its bench: its slot
		// is held before a draw can see it on the bench
		if 0 < settings.DeadHopProbeInterval && 0 < len(change.enteredIds) {
			_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for _, clientId := range change.enteredIds {
					pipe.Set(ctx, verifyDeadHopProbeKey(clientId.String()), verifyDeadHopProbeSettled, settings.DeadHopProbeInterval)
				}
				return nil
			})
			server.Raise(err)
		}
		committed = commitVerifyDeadHop(ctx, r, bench.generation, change, cohorts[0], verdict.outage, settings)
		if committed {
			missed, returned = settleVerifyDeadHopProbes(ctx, r, now, slices.Collect(maps.Keys(change.bench.benchedIdTimes)), verdict, settings)
		}
	})
	benched = len(change.bench.benchedIdTimes)
	if !committed {
		// another refresh replaced the bench since this one read it
		return benched, 0, 0
	}
	entered, left = len(change.enteredIds), change.left
	verifyDeadHopProbeOutcomes.WithLabelValues(verifyDeadHopProbeConfirmed).Add(float64(len(verdict.releasedIds)))
	verifyDeadHopProbeOutcomes.WithLabelValues(verifyDeadHopProbeMissed).Add(float64(missed))
	verifyDeadHopProbeOutcomes.WithLabelValues(verifyDeadHopProbeReturned).Add(float64(returned))
	verifyDeadHopCapHeld.Add(float64(change.capHeld))
	glog.Infof(
		"[verify]dead-hop bench: %d providers (%d in, %d out), %d of at most %d in the cohort, %d held by the cap, outage=%t\n",
		benched, entered, left, cohorts[0].benched, cohorts[0].limit, change.capHeld, verdict.outage,
	)
	return
}

// Returns the candidates a draw may pick: every candidate not on the bench, and
// each one on it whose probe slot is free, unless the outage guard holds. probes
// marks the latter; a draw that assigns one claims its slot first
// (claimVerifyDeadHopProbe). Redis errors panic like every other verify state
// read.
func filterVerifyDeadHop(ctx context.Context, r server.RedisClient, candidates []string, settings *VerifySettings) (kept []string, probes map[string]bool) {
	if !verifyDeadHopEnabled(settings) || len(candidates) == 0 {
		return candidates, nil
	}
	args := make([]any, len(candidates))
	for i, candidate := range candidates {
		args[i] = candidate
	}
	var onBenchCmd *redis.BoolSliceCmd
	var outageCmd *redis.SliceCmd
	_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		onBenchCmd = pipe.SMIsMember(ctx, verifyDeadHopKey, args...)
		outageCmd = pipe.HMGet(ctx, verifyDeadHopStateKey, "outage")
		return nil
	})
	server.Raise(err)
	onBench := onBenchCmd.Val()
	benched := []string{}
	for i, candidate := range candidates {
		if onBench[i] {
			benched = append(benched, candidate)
		}
	}
	if len(benched) == 0 {
		return candidates, nil
	}
	probes = map[string]bool{}
	if 0 < settings.DeadHopProbeInterval && outageCmd.Val()[0] != "1" {
		held := make([]*redis.IntCmd, len(benched))
		_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for i, candidate := range benched {
				held[i] = pipe.Exists(ctx, verifyDeadHopProbeKey(candidate))
			}
			return nil
		})
		server.Raise(err)
		for i, candidate := range benched {
			if held[i].Val() == 0 {
				probes[candidate] = true
			}
		}
	}
	kept = []string{}
	for i, candidate := range candidates {
		if !onBench[i] || probes[candidate] {
			kept = append(kept, candidate)
		}
	}
	return kept, probes
}

// Takes a provider's probe slot for one probe interval. False when another draw
// holds it.
func claimVerifyDeadHopProbe(ctx context.Context, r server.RedisClient, candidate string, settings *VerifySettings) bool {
	if settings.DeadHopProbeInterval <= 0 {
		return false
	}
	claimed, err := r.SetNX(ctx, verifyDeadHopProbeKey(candidate), server.NowUtc().UnixMilli(), settings.DeadHopProbeInterval).Result()
	server.Raise(err)
	if claimed {
		verifyDeadHopProbes.Inc()
	}
	return claimed
}
