package controller

// the per-extender counters (connect/EXTENDER.md M3, connect/GEOMAP.md §2.7):
// the contracts each extender carried and the pings each took, read only by
// grafana/dashboards/extenders.json.
//
//	urnetwork_stats_extender_contracts_total                 {extender_id}
//	urnetwork_stats_extender_pings_total                     {extender_id, pinger_kind}
//	urnetwork_stats_extender_ping_rejections_total           {extender_id}
//	urnetwork_stats_extender_ping_evidence_rejections_total  {extender_id}
//	urnetwork_stats_extender_ping_evidence_pings_total       {extender_id}
//
// they are counters and not windowed gauges on purpose. Prometheus already
// stores history, so a monotonic total gives every past window for free: the
// leaderboard is topk(20, sum by (extender_id) (increase(...[24h]))), and it
// can be asked again over any range without a new metric. They are fed from
// closed hour buckets, one grouped query per hour.
//
// they are the only stats that name extenders, and the extender population is
// open and turns over: on 2026-12-02, 13,170 extenders took a ping, 2,200 to
// 3,200 of them in any one hour. A series per extender for the life of a
// process is therefore unbounded. By 2026-12-03 these were 40,466 of the 49,447
// series of a taskworker 22 hours old, in each of ten taskworkers; the push of
// the registry passed the front's limit, and the taskworkers had no metrics at
// all. So their series are bounded, in three ways:
//
//   - an hour is counted by one process. Every process sees an hour close, the
//     one that takes the hour's lease in redis reads and adds it, and the
//     others see it added (statsExtenderSource). The processes' counters are
//     parts of one total, so a reader sums them: sum by (extender_id)
//     (increase(...)), never max. The other stats are one value that every
//     process publishes, and a reader takes their max.
//   - an extender has series in a process only for ActivityWindow after the
//     process counted an hour of it. Its samples stay in the store.
//   - at most MaxExtenders extenders of a source have series of their own. The
//     least active of an hour over that count under statsExtenderOther, so a
//     sum over the extenders is whole.
//
// a process that counted the last hour has about 13,500 to 16,000 of these
// series (1.2 MiB of its push), at most 30,000 (MaxExtenders of each source,
// five series an extender for the pings and one for the contracts), and every
// other process has none. The rest of a taskworker's registry is about 9,000.
//
// a series starts at zero and is pushed at zero for BaselineTimeout before
// anything is added to it, so increase() has a sample to count from and counts
// all of it. (Before, a series appeared at its first hour's count, which
// increase() cannot see: an extender counted in one hour of a process's life
// never showed.) A series also returns to zero, which is a counter reset and
// nothing else to increase() and rate(): at a process restart, and when an
// extender is counted again after its series were dropped.

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The bounds of the per-extender counters and the times of their hours.
type statsExtenderCounterSettings struct {
	// How long an extender keeps its series after the process counted an hour
	// of it. Over an hour, so an extender the process counts every hour keeps
	// them, and under two, so a process holds at most two hours' extenders.
	ActivityWindow time.Duration
	// The extenders of one source with series of their own at once. Over the
	// most seen: 3,206 in an hour and 4,617 in two, on 2026-12-02.
	MaxExtenders int
	// How long an hour's series are exported before the hour is added to them.
	// Three pushes (server.StatsPushSettings), so one that is refused does not
	// cost the sample increase() counts from.
	BaselineTimeout time.Duration
	// The deadline of reading an hour.
	ReadTimeout time.Duration
	// How long an hour must have been over before it is counted. An insert
	// whose transaction opened before the hour turned commits with a
	// create_time inside it, so counting the instant the hour ends can miss it,
	// and a miss is permanent: the hour is never counted again.
	HourSettleTimeout time.Duration
	// How far back one refresh walks. A fleet that was down for longer loses
	// the hours before, and a counter's gap reads as a flat line rather than a
	// false spike.
	MaxCatchup time.Duration
	// How long a process may hold an hour it has not added. The collector adds
	// it at its next tick, which a slow database can hold back by minutes; a
	// process that stops in between leaves the hour to the others after this.
	LeaseTimeout time.Duration
	// How long an added hour is remembered. Over MaxCatchup, so no process can
	// come to an hour that is forgotten.
	AddedTimeout time.Duration
}

func defaultStatsExtenderCounterSettings() *statsExtenderCounterSettings {
	return &statsExtenderCounterSettings{
		ActivityWindow:    90 * time.Minute,
		MaxExtenders:      5000,
		BaselineTimeout:   45 * time.Second,
		ReadTimeout:       2 * time.Minute,
		HourSettleTimeout: 1 * time.Minute,
		MaxCatchup:        24 * time.Hour,
		LeaseTimeout:      15 * time.Minute,
		AddedTimeout:      48 * time.Hour,
	}
}

// closedHour is the newest hour that has closed and settled by now, named by
// its start as the hour queries name it: the hour before the one now is in.
// (Until 2026-12-03 it was the hour now is in: each hour was counted minutes
// after it began and never again, and the counters of 2026-12-02 held 23% of
// the day's pings.)
func (self *statsExtenderCounterSettings) closedHour(now time.Time) time.Time {
	currentHour := now.UTC().Truncate(time.Hour)
	if now.UTC().Sub(currentHour) < self.HourSettleTimeout {
		// the hour that just ended has not settled; the one before it has
		return currentHour.Add(-2 * time.Hour)
	}
	return currentHour.Add(-time.Hour)
}

// closedHoursSince lists the hours after last that have closed and settled by
// now, oldest first, at most MaxCatchup of them.
func (self *statsExtenderCounterSettings) closedHoursSince(last time.Time, now time.Time) []time.Time {
	closedHour := self.closedHour(now)
	if oldest := closedHour.Add(-self.MaxCatchup); last.Before(oldest) {
		last = oldest
	}
	hours := []time.Time{}
	for hour := last.Add(time.Hour); !hour.After(closedHour); hour = hour.Add(time.Hour) {
		hours = append(hours, hour)
	}
	return hours
}

// The extender_id of the extenders of an hour that have no series of their own
// (MaxExtenders). A ranking leaves it out, a sum over extenders counts it.
const statsExtenderOther = "other"

var statsExtenderContractsCounter = newStatsCounterVec(
	"extender_contracts_total",
	"Contracts carried by each extender, added once per closed hour by the process that counted it; sum over processes",
	"extender_id",
)

// The pings the operator stored (connect/GEOMAP.md §2.5-§2.7). A ping is a ping
// here: providers and extenders both ping, every verdict counts, and a ping
// relayed through an NLayer chain counts (§2.9). The pinger kind is what shows
// the extender to extender traffic per hour.
var statsExtenderPingsCounter = newStatsCounterVec(
	"extender_pings_total",
	"Pings stored for each target extender, per pinger kind, added once per closed hour by the process that counted it; sum over processes",
	"extender_id",
	"pinger_kind",
)
var statsExtenderPingRejectionsCounter = newStatsCounterVec(
	"extender_ping_rejections_total",
	"Refused pings stored for each target extender, added once per closed hour by the process that counted it; sum over processes",
	"extender_id",
)

// The refusals that are evidence against each target, and the pings they are a
// share of, for the ranking of refusing targets. The rejections counter above
// counts every reason: from 2026-11-07 stale directories refused most extender
// pingers as unknown, and a ranking by it listed extenders whose only fault was
// that. These read the per-target tally's evidence count
// (model.NetworkPingRefusalCountsAgainstTarget), which leaves out unknown
// pingers and rate limits. A closed hour whose tally row a release from before
// the count stored has no evidence count, and adds to neither: the share over a
// range is then over the hours that count it, never an unknown hour read as no
// refusals.
var statsExtenderPingEvidenceRejectionsCounter = newStatsCounterVec(
	"extender_ping_evidence_rejections_total",
	"Refused pings stored for each target extender that are evidence against it: every refusal reason but unknown_pinger and rate_limited, a refusal with no reason (an acceptance whose co-signature did not verify) included. "+
		"Added once per closed hour that counts them, by the process that counted it; a bucket stored before the count adds nothing; sum over processes",
	"extender_id",
)
var statsExtenderPingEvidencePingsCounter = newStatsCounterVec(
	"extender_ping_evidence_pings_total",
	"Pings stored for each target extender in the closed hours that count its evidence refusals, the denominator of extender_ping_evidence_rejections_total: a bucket stored before the count adds to neither; sum over processes",
	"extender_id",
)

// statsCounterVec is a labeled monotonic counter with the same lazy
// registration as the gauges. Its first label is an extender id, and the series
// of an extender are dropped together. Set only from the collector goroutine.
type statsCounterVec struct {
	counter    *prometheus.CounterVec
	registered sync.Once
	// the label values of each extender's series, keyed by their joined values
	extenderIdSeries map[string]map[string][]string
}

func newStatsCounterVec(name string, help string, labelNames ...string) *statsCounterVec {
	return &statsCounterVec{
		counter: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork",
			Subsystem: "stats",
			Name:      name,
			Help:      help,
		}, labelNames),
		extenderIdSeries: map[string]map[string][]string{},
	}
}

// touch exports a series, at zero when it is new.
func (self *statsCounterVec) touch(labelValues ...string) prometheus.Counter {
	self.registered.Do(func() {
		prometheus.MustRegister(self.counter)
	})
	extenderId := labelValues[0]
	seriesLabelValues := self.extenderIdSeries[extenderId]
	if seriesLabelValues == nil {
		seriesLabelValues = map[string][]string{}
		self.extenderIdSeries[extenderId] = seriesLabelValues
	}
	seriesLabelValues[statsLabelKey(labelValues)] = labelValues
	return self.counter.WithLabelValues(labelValues...)
}

func (self *statsCounterVec) add(value float64, labelValues ...string) {
	if value < 0 {
		// a counter cannot go down, and a negative here would mean the source
		// query changed shape rather than that work was undone
		return
	}
	self.touch(labelValues...).Add(value)
}

// drop stops exporting an extender's series. One that is exported again starts
// at zero.
func (self *statsCounterVec) drop(extenderId string) {
	for _, labelValues := range self.extenderIdSeries[extenderId] {
		self.counter.DeleteLabelValues(labelValues...)
	}
	delete(self.extenderIdSeries, extenderId)
}

// statsExtenderCount is what one series counts of one closed hour.
type statsExtenderCount struct {
	counter    *statsCounterVec
	extenderId string
	// the labels after the extender id
	otherLabelValues []string
	value            float64
}

func (self statsExtenderCount) labelValues() []string {
	return append([]string{self.extenderId}, self.otherLabelValues...)
}

// The contract counts of one closed hour.
func statsExtenderContractCounts(hourCounts []model.ExtenderHourContractCount) []statsExtenderCount {
	counts := []statsExtenderCount{}
	for _, hourCount := range hourCounts {
		counts = append(counts, statsExtenderCount{
			counter:    statsExtenderContractsCounter,
			extenderId: hourCount.ExtenderId.String(),
			value:      float64(hourCount.Contracts),
		})
	}
	return counts
}

// The ping counts of one closed hour, per target: the pings per pinger kind,
// the refusals of every reason, and, when the hour's tally row counts them, the
// refusals that are evidence against the target with the pings they are a share
// of. A row a release from before the evidence count stored counts in neither
// evidence counter, so the hour drops out of the evidence share instead of
// reading as one with no refusals.
//
// A target's rejections and evidence count in every hour they are known, zero
// included, so each series is there for the refusals that come. The same series
// is counted once per pinger kind.
func statsExtenderPingCounts(hourCounts []model.ExtenderHourPingCount) []statsExtenderCount {
	counts := []statsExtenderCount{}
	for _, hourCount := range hourCounts {
		pingerKind, ok := statsPingerKindNames[hourCount.PingerKind]
		if !ok {
			continue
		}
		extenderId := hourCount.ExtenderId.String()
		counts = append(
			counts,
			statsExtenderCount{
				counter:          statsExtenderPingsCounter,
				extenderId:       extenderId,
				otherLabelValues: []string{pingerKind},
				value:            float64(hourCount.Pings),
			},
			statsExtenderCount{
				counter:    statsExtenderPingRejectionsCounter,
				extenderId: extenderId,
				value:      float64(hourCount.Rejections),
			},
		)
		if hourCount.EvidenceKnown {
			counts = append(
				counts,
				statsExtenderCount{
					counter:    statsExtenderPingEvidenceRejectionsCounter,
					extenderId: extenderId,
					value:      float64(hourCount.EvidenceRejections),
				},
				statsExtenderCount{
					counter:    statsExtenderPingEvidencePingsCounter,
					extenderId: extenderId,
					value:      float64(hourCount.Pings),
				},
			)
		}
	}
	return counts
}

// The counts with at most maxExtenders extenders named: those that count the
// most, and the others added up as statsExtenderOther.
func statsExtenderBoundedCounts(counts []statsExtenderCount, maxExtenders int) []statsExtenderCount {
	extenderIdValues := map[string]float64{}
	for _, count := range counts {
		extenderIdValues[count.extenderId] += count.value
	}
	if len(extenderIdValues) <= maxExtenders {
		return counts
	}
	extenderIds := slices.SortedFunc(maps.Keys(extenderIdValues), func(a string, b string) int {
		return cmp.Or(
			cmp.Compare(extenderIdValues[b], extenderIdValues[a]),
			cmp.Compare(a, b),
		)
	})
	namedExtenderIds := map[string]bool{}
	for _, extenderId := range extenderIds[:maxExtenders] {
		namedExtenderIds[extenderId] = true
	}

	type otherKey struct {
		counter     *statsCounterVec
		labelValues string
	}
	boundedCounts := []statsExtenderCount{}
	keyIndexes := map[otherKey]int{}
	for _, count := range counts {
		if namedExtenderIds[count.extenderId] {
			boundedCounts = append(boundedCounts, count)
			continue
		}
		key := otherKey{counter: count.counter, labelValues: statsLabelKey(count.otherLabelValues)}
		if index, ok := keyIndexes[key]; ok {
			boundedCounts[index].value += count.value
			continue
		}
		keyIndexes[key] = len(boundedCounts)
		count.extenderId = statsExtenderOther
		boundedCounts = append(boundedCounts, count)
	}
	return boundedCounts
}

// An hour a process leased and read, until it is added.
type statsExtenderPendingHour struct {
	hour  time.Time
	keys  statsProviderEgressCacheKeys
	token string
	// when the hour's series were first exported
	baselineTime time.Time
	counts       []statsExtenderCount
}

// statsExtenderSource adds one source's closed hours to its counters, each hour
// in one process of the fleet.
//
// A refresh takes the first hour this process has not seen added. The process
// whose token holds the hour's lease in redis reads it and exports its series
// at what they were; a later refresh, BaselineTimeout on, marks the hour added,
// fenced by the lease, and only then adds the counts. So an hour is added by
// the process whose token its mark holds and by no other, whatever replies are
// lost: one that stops before it marks leaves the hour to the others once the
// lease lapses, and one that cannot reach redis adds nothing. An hour can be
// lost, when the process that marked it stops within the push interval after,
// and never added twice.
//
// The walk is bounded by MaxCatchup. A process starts at the newest closed hour
// without adding it: the hour is another process's, or fell in a time no process
// ran, and a counter's gap reads as a flat line.
//
// Set only from the collector goroutine.
type statsExtenderSource struct {
	settings *statsExtenderCounterSettings
	// names the source in its redis keys
	name     string
	counters []*statsCounterVec
	// the counts of the hour that begins at hour
	read     func(ctx context.Context, hour time.Time) []statsExtenderCount
	store    statsProviderEgressCacheStore
	newToken func() string

	// the newest hour this process added or saw added. Zero until the first
	// refresh
	hour    time.Time
	pending *statsExtenderPendingHour
	// when each extender with series was last counted
	extenderIdActiveTimes map[string]time.Time
}

func newStatsExtenderSource(
	name string,
	read func(ctx context.Context, hour time.Time) []statsExtenderCount,
	counters ...*statsCounterVec,
) *statsExtenderSource {
	return &statsExtenderSource{
		settings:              defaultStatsExtenderCounterSettings(),
		name:                  name,
		counters:              counters,
		read:                  read,
		store:                 redisStatsProviderEgressCacheStore{},
		newToken:              func() string { return server.NewId().String() },
		extenderIdActiveTimes: map[string]time.Time{},
	}
}

// The contracts and the pings are kept apart, so each seeds and resumes by
// itself. The ping counters are one source: one query per hour counts them.
var statsExtenderSources = []*statsExtenderSource{
	newStatsExtenderSource(
		"contracts",
		func(ctx context.Context, hour time.Time) []statsExtenderCount {
			return statsExtenderContractCounts(model.CountExtenderContractsByHour(ctx, hour))
		},
		statsExtenderContractsCounter,
	),
	newStatsExtenderSource(
		"pings",
		func(ctx context.Context, hour time.Time) []statsExtenderCount {
			return statsExtenderPingCounts(model.CountExtenderPingsByHour(ctx, hour))
		},
		statsExtenderPingsCounter,
		statsExtenderPingRejectionsCounter,
		statsExtenderPingEvidenceRejectionsCounter,
		statsExtenderPingEvidencePingsCounter,
	),
}

// statsRefreshExtenderCounters runs every tick: an hour takes two, and a tick
// with no new hour reads neither redis nor the database. Each source is
// isolated, so a read that fails costs only its own hour until the next tick.
func statsRefreshExtenderCounters(ctx context.Context, now time.Time) {
	for _, source := range statsExtenderSources {
		server.HandleError(func() {
			source.refresh(ctx, now)
		})
	}
}

// The keys of one hour of the source: the mark of an added hour, and the lease
// of the process counting it, in one slot.
func (self *statsExtenderSource) hourKeys(hour time.Time) statsProviderEgressCacheKeys {
	prefix := fmt.Sprintf("stats_extender_hour:v1:{%s:%d}", self.name, hour.Unix())
	return statsProviderEgressCacheKeys{value: prefix + ":added", fill: prefix + ":lease"}
}

func (self *statsExtenderSource) refresh(ctx context.Context, now time.Time) {
	self.dropIdle(now)
	if self.hour.IsZero() {
		// seed without backfilling
		self.hour = self.settings.closedHour(now)
		return
	}
	if self.pending != nil && !self.addPending(ctx, now) {
		return
	}
	for _, hour := range self.settings.closedHoursSince(self.hour, now) {
		keys := self.hourKeys(hour)
		_, added, err := self.store.get(ctx, keys.value)
		if err != nil {
			return
		}
		if !added {
			token := self.newToken()
			if !self.acquire(ctx, keys, token) {
				// another process is counting it, or redis does not answer
				return
			}
			// one may have added it between the read and the lease
			if _, added, err = self.store.get(ctx, keys.value); err != nil || added {
				self.release(ctx, keys, token)
				if err != nil {
					return
				}
			} else {
				self.startPending(ctx, hour, keys, token, now)
				return
			}
		}
		self.hour = hour
	}
}

// acquire takes the lease of an hour. A lost reply is settled by who holds it.
func (self *statsExtenderSource) acquire(ctx context.Context, keys statsProviderEgressCacheKeys, token string) bool {
	acquired, err := self.store.acquire(ctx, keys.fill, token, self.settings.LeaseTimeout)
	if err == nil {
		return acquired
	}
	owner, exists, err := self.store.get(ctx, keys.fill)
	return err == nil && exists && owner == token
}

func (self *statsExtenderSource) release(ctx context.Context, keys statsProviderEgressCacheKeys, token string) {
	if err := self.store.release(ctx, keys.fill, token); err != nil {
		glog.Infof("[stats]extender %s hour lease not released (%s)\n", self.name, err)
	}
}

// startPending reads a leased hour and exports its series, at zero or at what
// they were. A read that fails gives the hour back at once: one process at a
// time holds the lease, so the retries of a failing database do not add up.
func (self *statsExtenderSource) startPending(ctx context.Context, hour time.Time, keys statsProviderEgressCacheKeys, token string, now time.Time) {
	read := false
	defer func() {
		if !read {
			self.release(ctx, keys, token)
		}
	}()
	readCtx, readCancel := context.WithTimeout(ctx, self.settings.ReadTimeout)
	defer readCancel()
	counts := statsExtenderBoundedCounts(self.read(readCtx, hour), self.settings.MaxExtenders)
	if readCtx.Err() != nil {
		return
	}
	read = true

	self.makeRoom(counts)
	for _, count := range counts {
		count.counter.touch(count.labelValues()...)
		self.extenderIdActiveTimes[count.extenderId] = now
	}
	self.pending = &statsExtenderPendingHour{
		hour:         hour,
		keys:         keys,
		token:        token,
		baselineTime: now,
		counts:       counts,
	}
}

// addPending marks the pending hour added and adds its counts, once its series
// have been pushed. It returns false to be tried again.
func (self *statsExtenderSource) addPending(ctx context.Context, now time.Time) bool {
	pending := self.pending
	if now.Sub(pending.baselineTime) < self.settings.BaselineTimeout {
		return false
	}
	owned, err := self.store.publish(ctx, pending.keys, pending.token, pending.token, self.settings.AddedTimeout)
	if err != nil || !owned {
		// a lost reply, or a lease that lapsed: the mark says whose the hour is
		owner, added, getErr := self.store.get(ctx, pending.keys.value)
		switch {
		case getErr != nil:
			return false
		case added:
			owned = owner == pending.token
		case err != nil:
			// not marked, and the lease may still be this process's
			return false
		default:
			// no process marked it: it is taken again
			self.pending = nil
			return true
		}
	}
	self.pending = nil
	self.hour = pending.hour
	if !owned {
		return true
	}
	for _, count := range pending.counts {
		count.counter.add(count.value, count.labelValues()...)
		self.extenderIdActiveTimes[count.extenderId] = now
	}
	return true
}

// dropIdle drops the series of the extenders counted ActivityWindow ago.
func (self *statsExtenderSource) dropIdle(now time.Time) {
	for extenderId, activeTime := range self.extenderIdActiveTimes {
		if self.settings.ActivityWindow <= now.Sub(activeTime) {
			self.drop(extenderId)
		}
	}
}

// makeRoom drops the series of the extenders counted longest ago, when those of
// the hour need their place.
func (self *statsExtenderSource) makeRoom(counts []statsExtenderCount) {
	hourExtenderIds := map[string]bool{}
	for _, count := range counts {
		hourExtenderIds[count.extenderId] = true
	}
	idleExtenderIds := []string{}
	for extenderId := range self.extenderIdActiveTimes {
		if !hourExtenderIds[extenderId] && extenderId != statsExtenderOther {
			idleExtenderIds = append(idleExtenderIds, extenderId)
		}
	}
	delete(hourExtenderIds, statsExtenderOther)
	excess := len(idleExtenderIds) + len(hourExtenderIds) - self.settings.MaxExtenders
	if excess <= 0 {
		return
	}
	slices.SortFunc(idleExtenderIds, func(a string, b string) int {
		return cmp.Or(
			self.extenderIdActiveTimes[a].Compare(self.extenderIdActiveTimes[b]),
			strings.Compare(a, b),
		)
	})
	for _, extenderId := range idleExtenderIds[:min(excess, len(idleExtenderIds))] {
		self.drop(extenderId)
	}
}

func (self *statsExtenderSource) drop(extenderId string) {
	for _, counter := range self.counters {
		counter.drop(extenderId)
	}
	delete(self.extenderIdActiveTimes, extenderId)
}
