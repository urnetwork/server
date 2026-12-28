// The shadow of the latency split (subnet_latency_split.go): after a score
// export, the newest drained reliability block allocated by the latency split
// beside today's 1/k, and what that allocation would do to the draw weights of
// the export's providers. Metrics only: nothing here writes reliability,
// changes a score or reaches a request.
//
// The draw weights move with the reliability weight they multiply
// (network_client_score_rank.go). The shadow applies each provider's ratio of
// latency share to 1/k in the block to its weight in each pool: quality and
// speed by their ScaledWeights among their native members, online by the
// online fallback's key among the online members. A provider absent from the
// block keeps its weight.
//
// The fleet computes at most once per interval: the export that wins the due
// lease in Redis computes, and the process holding the newest computation
// publishes it, by a lease, as the score supply is
// (network_client_score_supply.go). The members the split flags as possibly
// providing through another provider are counted, and the first few logged;
// `bringyourctl provider subnet-latency-split` lists them all, read only.
package model

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// The tunables of the shadow.
type SubnetLatencyShadowSettings struct {
	Split *SubnetLatencySplitSettings
	// How often the fleet computes the shadow. An export computes it only when
	// it wins the due lease. Non-positive computes after every export.
	Interval time.Duration
	// The bound of the shadow's reads together.
	ReadTimeout time.Duration
	// The bound of the due lease's claim.
	DueTimeout time.Duration
	// How long a computation is published after it was made.
	MaxAge time.Duration
	// How long the publisher lease outlives its holder's last claim; holders
	// claim on every scrape.
	PublisherLeaseTtl time.Duration
	// How long one publisher claim decides this process's scrapes, shorter
	// than the scrape interval.
	PublisherClaimMaxAge time.Duration
	// The bound of one publisher claim.
	PublisherClaimTimeout time.Duration
	// The most flagged members one computation logs.
	RecursiveLogMaxCount int
}

// A new instance on every call.
func DefaultSubnetLatencyShadowSettings() *SubnetLatencyShadowSettings {
	return &SubnetLatencyShadowSettings{
		Split:                 DefaultSubnetLatencySplitSettings(),
		Interval:              10 * time.Minute,
		ReadTimeout:           30 * time.Second,
		DueTimeout:            time.Second,
		MaxAge:                time.Hour,
		PublisherLeaseTtl:     time.Minute,
		PublisherClaimMaxAge:  5 * time.Second,
		PublisherClaimTimeout: time.Second,
		RecursiveLogMaxCount:  20,
	}
}

// The split a figure describes, as the metrics label it.
const (
	subnetLatencySplitCurrent = "current"
	subnetLatencySplitShadow  = "shadow"
)

var subnetLatencySplits = []string{subnetLatencySplitCurrent, subnetLatencySplitShadow}

// The pools whose draw weights the shadow follows, as the metrics label them.
var subnetLatencyShadowModes = []string{RankModeQuality, RankModeSpeed, RankModeOnline}

// The buckets of the published histograms: shares of a subnet, latency over
// the subnet's lowest, and load over measured throughput.
var (
	subnetLatencyShareBounds        = []float64{0.01, 0.05, 0.1, 0.2, 0.3, 0.5, 0.7, 0.9, 0.99, 1}
	subnetLatencyLatencyRatioBounds = []float64{1.1, 1.25, 1.49, 1.5, 2, 3, 5, 10}
	subnetLatencyLoadRatioBounds    = []float64{0.1, 0.25, 0.5, 0.75, 1, 1.5, 2, 5}
)

// A fixed-bucket histogram the collector publishes whole.
type subnetLatencyHistogram struct {
	upperBounds []float64
	// per bucket, not cumulative
	counts []uint64
	sum    float64
	count  uint64
}

func newSubnetLatencyHistogram(upperBounds []float64) *subnetLatencyHistogram {
	return &subnetLatencyHistogram{
		upperBounds: upperBounds,
		counts:      make([]uint64, len(upperBounds)),
	}
}

func (self *subnetLatencyHistogram) observe(value float64) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return
	}
	self.count += 1
	self.sum += value
	for i, upperBound := range self.upperBounds {
		if value <= upperBound {
			self.counts[i] += 1
			return
		}
	}
}

// The cumulative buckets prometheus expects.
func (self *subnetLatencyHistogram) buckets() map[float64]uint64 {
	cumulative := map[float64]uint64{}
	running := uint64(0)
	for i, upperBound := range self.upperBounds {
		running += self.counts[i]
		cumulative[upperBound] = running
	}
	return cumulative
}

// A split and signal of a latency figure.
type subnetLatencySplitSignal struct {
	split  string
	signal string
}

// One pool's draw weights under today's reliability and the shadow's.
type subnetLatencyShadowDraw struct {
	currentWeight float64
	shadowWeight  float64
	// Σ of squared weights
	currentSquares float64
	shadowSquares  float64
	// half the absolute weight change
	movedWeight float64
	// members whose weight the shadow takes to zero
	zeroedMembers int
	members       int
}

// The draw weight of a pool's members, current or shadow, behaves like this
// many equal members.
func (self *subnetLatencyShadowDraw) effectiveMembers(split string) float64 {
	weight, squares := self.currentWeight, self.currentSquares
	if split == subnetLatencySplitShadow {
		weight, squares = self.shadowWeight, self.shadowSquares
	}
	if squares <= 0 {
		return 0
	}
	return weight * weight / squares
}

// One flagged member, for the log and the listing.
type SubnetLatencyRecursiveMember struct {
	ClientId  server.Id
	NetworkId server.Id
	// the signal the member is compared by, its latency and the subnet's
	// lowest of that signal
	Signal        string
	LatencyMillis float64
	LowestMillis  float64
	// the latency over the subnet's lowest, floored as the split floors it
	Ratio         float64
	SubnetMembers int
}

// One computation.
type subnetLatencyShadowSummary struct {
	measuredAt  time.Time
	blockNumber int64
	// providers with a URL latency
	urlLatencyProviders int
	// subnets of the block with two or more valid members, and with one
	sharedSubnets int
	singleSubnets int
	sharedMembers int
	signalSubnets map[string]int
	// Σ over shared subnets of 1 / Σ share²
	effectiveDevices map[string]float64
	// allocation-weighted latency sums and weights of the measured members of
	// shared subnets
	latencyWeightedSums map[subnetLatencySplitSignal]float64
	latencyWeights      map[subnetLatencySplitSignal]float64
	// Σ over shared subnets of half the absolute share change
	movedShare      float64
	cutoffMembers   int
	cutoffSubnets   int
	recursiveMember int
	recursiveSubnet int
	// the members by the signal each is compared by, the subnets by theirs
	signalCutoffMembers   map[string]int
	signalCutoffSubnets   map[string]int
	signalRecursiveMember map[string]int
	signalRecursiveSubnet map[string]int
	recursiveList         []SubnetLatencyRecursiveMember
	// members with no latency: cut where another member is measured, kept
	// at 1/k where none is
	unmeasuredCut  int
	unmeasuredKept int
	// members compared by the other signal than their subnet's, by that signal
	otherSignalMembers map[string]int
	cappedMembers      int
	saturated          int
	shares             map[string]*subnetLatencyHistogram
	latencyRatios      *subnetLatencyHistogram
	loadRatios         map[string]*subnetLatencyHistogram
	draws              map[string]*subnetLatencyShadowDraw
	// the A/B's arms as stored (subnet_latency_split_ab_metrics.go); nil
	// without them
	arms map[string]*subnetLatencyArm
}

// The latency split of a block's valid rows beside 1/k, and the draw weights
// of the export's providers under each.
func newSubnetLatencyShadowSummary(
	measuredAt time.Time,
	blockNumber int64,
	rows []subnetLatencyBlockRow,
	urlTcpMillis map[server.Id]float64,
	locationClientScores map[server.Id]map[server.Id]*ClientScore,
	settings *SubnetLatencyShadowSettings,
) *subnetLatencyShadowSummary {
	summary := &subnetLatencyShadowSummary{
		measuredAt:            measuredAt,
		blockNumber:           blockNumber,
		urlLatencyProviders:   len(urlTcpMillis),
		signalSubnets:         map[string]int{},
		signalCutoffMembers:   map[string]int{},
		signalCutoffSubnets:   map[string]int{},
		signalRecursiveMember: map[string]int{},
		signalRecursiveSubnet: map[string]int{},
		otherSignalMembers:    map[string]int{},
		effectiveDevices:      map[string]float64{},
		latencyWeightedSums:   map[subnetLatencySplitSignal]float64{},
		latencyWeights:        map[subnetLatencySplitSignal]float64{},
		recursiveList:         []SubnetLatencyRecursiveMember{},
		shares:                map[string]*subnetLatencyHistogram{},
		latencyRatios:         newSubnetLatencyHistogram(subnetLatencyLatencyRatioBounds),
		loadRatios:            map[string]*subnetLatencyHistogram{},
		draws:                 map[string]*subnetLatencyShadowDraw{},
	}
	for _, signal := range subnetLatencySignals {
		summary.signalSubnets[signal] = 0
		summary.signalCutoffMembers[signal] = 0
		summary.signalCutoffSubnets[signal] = 0
		summary.signalRecursiveMember[signal] = 0
		summary.signalRecursiveSubnet[signal] = 0
		summary.otherSignalMembers[signal] = 0
	}
	for _, split := range subnetLatencySplits {
		summary.effectiveDevices[split] = 0
		summary.shares[split] = newSubnetLatencyHistogram(subnetLatencyShareBounds)
		summary.loadRatios[split] = newSubnetLatencyHistogram(subnetLatencyLoadRatioBounds)
	}

	// each provider's reliability in the block, today's and the shadow's,
	// summed over its rows
	clientIdCurrent := map[server.Id]float64{}
	clientIdShadow := map[server.Id]float64{}
	keys, subnetRows := subnetLatencySubnetRows(rows)
	for _, key := range keys {
		keyRows := subnetRows[key]
		members := subnetLatencySplitMembers(keyRows, urlTcpMillis, ReliabilityBlockDuration)
		split := newSubnetLatencySplit(members, settings.Split)
		k := float64(len(members))
		for i, row := range keyRows {
			clientIdCurrent[row.clientId] += 1 / k
			clientIdShadow[row.clientId] += split.shares[i]
		}
		if len(members) < 2 {
			summary.singleSubnets += 1
			continue
		}
		summary.sharedSubnets += 1
		summary.sharedMembers += len(members)
		summary.signalSubnets[split.signal] += 1
		if split.signal == SubnetLatencySignalNone {
			summary.unmeasuredKept += split.unmeasuredCount
		} else {
			summary.unmeasuredCut += split.unmeasuredCount
		}
		summary.cappedMembers += split.cappedCount
		if split.saturated {
			summary.saturated += 1
		}

		demandBytesPerSecond := float64(0)
		for _, member := range members {
			demandBytesPerSecond += member.loadBytesPerSecond
		}
		shadowSquares := float64(0)
		cutoff := false
		recursive := false
		for i, member := range members {
			currentShare := 1 / k
			shadowShare := split.shares[i]
			shadowSquares += shadowShare * shadowShare
			summary.movedShare += math.Abs(shadowShare-currentShare) / 2
			summary.shares[subnetLatencySplitCurrent].observe(currentShare)
			summary.shares[subnetLatencySplitShadow].observe(shadowShare)
			if 0 < member.capacityBytesPerSecond {
				summary.loadRatios[subnetLatencySplitCurrent].observe(member.loadBytesPerSecond / member.capacityBytesPerSecond)
				summary.loadRatios[subnetLatencySplitShadow].observe(demandBytesPerSecond * shadowShare / member.capacityBytesPerSecond)
			}
			memberSignal := split.memberSignals[i]
			ratioBaseMillis := max(split.memberLowestMillis[i], settings.Split.LatencyFloorMillis)
			if memberSignal != "" && memberSignal != split.signal {
				summary.otherSignalMembers[memberSignal] += 1
			}
			if split.cutoff[i] {
				summary.cutoffMembers += 1
				summary.signalCutoffMembers[memberSignal] += 1
				cutoff = true
			}
			if split.recursive[i] {
				summary.recursiveMember += 1
				summary.signalRecursiveMember[memberSignal] += 1
				recursive = true
				if len(summary.recursiveList) < max(settings.RecursiveLogMaxCount, 0) {
					summary.recursiveList = append(summary.recursiveList, SubnetLatencyRecursiveMember{
						ClientId:      member.clientId,
						NetworkId:     keyRows[i].networkId,
						Signal:        memberSignal,
						LatencyMillis: split.latencyMillis[i],
						LowestMillis:  split.memberLowestMillis[i],
						Ratio:         split.latencyMillis[i] / ratioBaseMillis,
						SubnetMembers: len(members),
					})
				}
			}
			if latencyMillis := split.latencyMillis[i]; !math.IsNaN(latencyMillis) {
				summary.latencyRatios.observe(latencyMillis / ratioBaseMillis)
				for _, s := range subnetLatencySplits {
					share := currentShare
					if s == subnetLatencySplitShadow {
						share = shadowShare
					}
					key := subnetLatencySplitSignal{split: s, signal: memberSignal}
					summary.latencyWeightedSums[key] += share * latencyMillis
					summary.latencyWeights[key] += share
				}
			}
		}
		summary.effectiveDevices[subnetLatencySplitCurrent] += k
		if 0 < shadowSquares {
			summary.effectiveDevices[subnetLatencySplitShadow] += 1 / shadowSquares
		}
		if cutoff {
			summary.cutoffSubnets += 1
			summary.signalCutoffSubnets[split.signal] += 1
		}
		if recursive {
			summary.recursiveSubnet += 1
			summary.signalRecursiveSubnet[split.signal] += 1
		}
	}

	// the draw weights of the export's providers, each once
	for _, mode := range subnetLatencyShadowModes {
		summary.draws[mode] = &subnetLatencyShadowDraw{}
	}
	seenClientIds := map[server.Id]bool{}
	for _, clientScores := range locationClientScores {
		for clientId, clientScore := range clientScores {
			if clientScore == nil || seenClientIds[clientId] {
				continue
			}
			seenClientIds[clientId] = true
			ratio := float64(1)
			if current := clientIdCurrent[clientId]; 0 < current {
				ratio = clientIdShadow[clientId] / current
			}
			for _, mode := range subnetLatencyShadowModes {
				weight := float64(0)
				switch mode {
				case RankModeOnline:
					if clientScore.Online {
						weight = clientScore.ReliabilityWeight * onlineFallbackUrlWeight(clientScore)
					}
				default:
					if clientScore.PassesMinimums[mode] {
						weight = float64(clientScore.ScaledWeights[mode])
					}
				}
				if weight <= 0 {
					continue
				}
				shadowWeight := weight * ratio
				draw := summary.draws[mode]
				draw.members += 1
				draw.currentWeight += weight
				draw.shadowWeight += shadowWeight
				draw.currentSquares += weight * weight
				draw.shadowSquares += shadowWeight * shadowWeight
				draw.movedWeight += math.Abs(shadowWeight-weight) / 2
				if shadowWeight <= 0 {
					draw.zeroedMembers += 1
				}
			}
		}
	}
	return summary
}

// The allocation-weighted latency of the measured members of the shared
// subnets compared by a signal, NaN without any.
func (self *subnetLatencyShadowSummary) expectedLatencyMillis(split string, signal string) float64 {
	key := subnetLatencySplitSignal{split: split, signal: signal}
	if self.latencyWeights[key] <= 0 {
		return math.NaN()
	}
	return self.latencyWeightedSums[key] / self.latencyWeights[key]
}

// The share of the shared subnets' reliability the split moves between members.
func (self *subnetLatencyShadowSummary) movedFraction() float64 {
	if self.sharedSubnets == 0 {
		return 0
	}
	return self.movedShare / float64(self.sharedSubnets)
}

var (
	subnetLatencyShadowSubnetsDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_subnets",
		"Subnets of the newest drained reliability block the shadow read, by kind: shared (two or more valid providers on the connection address hash) and single; metrics only, no reliability or request reads the shadow",
		[]string{"kind"}, nil,
	)
	subnetLatencyShadowSignalSubnetsDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_signal_subnets",
		"Shared subnets by the latency their members are compared by: url_tcp (median of the newest successful URL probe tcp times), connect_rtt (connect latency) or none (no provider measured; 1/k as today)",
		[]string{"signal"}, nil,
	)
	subnetLatencyShadowEffectiveDevicesDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_effective_devices",
		"Effective providers holding the shared subnets' reliability (the sum over subnets of 1 / sum of squared shares): today's 1/k split (current) and the latency split (shadow)",
		[]string{"split"}, nil,
	)
	subnetLatencyShadowExpectedLatencyDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_expected_latency_ms",
		"Reliability-weighted latency of the measured providers of the shared subnets, in ms, by split and by the signal each is compared by",
		[]string{"split", "signal"}, nil,
	)
	subnetLatencyShadowMovedFractionDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_moved_fraction",
		"Share of the shared subnets' reliability the latency split would move between members; every subnet keeps its total",
		nil, nil,
	)
	subnetLatencyShadowCutoffMembersDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_cutoff_members",
		"Providers the latency split would give no reliability for latency: at or over 1.5 times their subnet's lowest of the signal they are compared by, by that signal; providers with no latency are counted apart (unmeasured_members)",
		[]string{"signal"}, nil,
	)
	subnetLatencyShadowCutoffSubnetsDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_cutoff_subnets",
		"Shared subnets with a provider at or over the 1.5 times cutoff, by the subnet's signal",
		[]string{"signal"}, nil,
	)
	subnetLatencyShadowRecursiveMembersDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_recursive_members",
		"Providers at or over 2 times their subnet's lowest latency of the signal they are compared by, which may provide through another provider, by that signal; flagged only, nothing acts on it (bringyourctl provider subnet-latency-split lists them)",
		[]string{"signal"}, nil,
	)
	subnetLatencyShadowRecursiveSubnetsDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_recursive_subnets",
		"Shared subnets with a provider at or over 2 times their lowest latency, by the subnet's signal",
		[]string{"signal"}, nil,
	)
	subnetLatencyShadowUnmeasuredMembersDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_unmeasured_members",
		"Providers of shared subnets with no latency measurement, neither a connect latency on the subnet nor a URL probe time, by outcome: cut (another provider of the subnet is measured, so they get no reliability) or kept (no provider of the subnet is measured: 1/k as today)",
		[]string{"outcome"}, nil,
	)
	subnetLatencyShadowOtherSignalMembersDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_other_signal_members",
		"Providers of shared subnets without their subnet's signal, compared by the other one with the subnet's lowest of it, by that signal; kept ones weigh as the slowest kept provider compared by the subnet's signal",
		[]string{"signal"}, nil,
	)
	subnetLatencyShadowCappedMembersDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_capped_members",
		"Providers whose latency share would project more of their subnet's load than half their measured throughput; the excess goes to the next fastest provider left",
		nil, nil,
	)
	subnetLatencyShadowSaturatedSubnetsDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_saturated_subnets",
		"Shared subnets whose providers left had no room under their caps for the subnet's load; the rest stays with them by throughput",
		nil, nil,
	)
	subnetLatencyShadowUrlLatencyProvidersDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_url_latency_providers",
		"Providers with a URL probe latency for the shadow: a successful run with a tcp time in the read window",
		nil, nil,
	)
	subnetLatencyShadowMeasuredDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_measured_timestamp_seconds",
		"Unix time of the score export after which the newest latency split shadow was computed",
		nil, nil,
	)
	subnetLatencyShadowShareDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_share",
		"Providers' shares of their shared subnet's reliability: 1/k today (current) and the latency split (shadow)",
		[]string{"split"}, nil,
	)
	subnetLatencyShadowLatencyRatioDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_latency_ratio",
		"Measured providers' latency over their shared subnet's lowest of the signal they are compared by (floored at 10 ms): the cutoff is 1.5, the recursive flag 2",
		nil, nil,
	)
	subnetLatencyShadowLoadRatioDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_load_ratio",
		"Providers' load over their measured throughput: today's from the block (current), and their subnet's load placed by the latency split (shadow)",
		[]string{"split"}, nil,
	)
	subnetLatencyShadowDrawWeightRatioDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_draw_weight_ratio",
		"A pool's total draw weight under the latency split over today's: below 1 where reliability moves to providers outside the pool or with lower other factors",
		[]string{"mode"}, nil,
	)
	subnetLatencyShadowDrawMovedFractionDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_draw_moved_fraction",
		"Share of a pool's draw weight the latency split would move between providers",
		[]string{"mode"}, nil,
	)
	subnetLatencyShadowDrawZeroedMembersDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_draw_zeroed_members",
		"Pool members the latency split would leave without draw weight: cut off on every subnet they hold",
		[]string{"mode"}, nil,
	)
	subnetLatencyShadowDrawEffectiveMembersDesc = prometheus.NewDesc(
		"urnetwork_subnet_latency_shadow_draw_effective_members",
		"Effective members of a pool's draw (squared total weight over the sum of squared weights), today (current) and under the latency split (shadow)",
		[]string{"mode", "split"}, nil,
	)
)

// The computations by outcome: computed, not_due (another export of the
// interval computed), failed.
var subnetLatencyShadowRuns = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_subnet_latency_shadow_runs_total",
	Help: "Latency split shadow computations attempted after a score export, by outcome: computed, not_due (another export of the interval computed it) and failed",
}, []string{"outcome"})

// Publishes this process's newest computation atomically, only while the
// process holds the newest one by the publisher lease, or cannot claim it.
type subnetLatencyShadowCollector struct {
	settings  *SubnetLatencyShadowSettings
	now       func() time.Time
	publisher string
	claim     func(ctx context.Context, lease string, measuredAt time.Time, settings *SubnetLatencyShadowSettings) (string, error)
	errorf    func(format string, args ...any)

	stateLock sync.Mutex
	summary   *subnetLatencyShadowSummary
	// the last claim, nil before the first
	claimed *subnetLatencyShadowClaim
	failing bool
}

type subnetLatencyShadowClaim struct {
	summary   *subnetLatencyShadowSummary
	claimTime time.Time
	publishes bool
}

// The lease on publishing the shadow, held by the process with the newest
// computation. One key, so its hash tag spreads nothing.
const subnetLatencyShadowPublisherKey = "{subnet_latency_shadow_publisher}"

// The lease an export claims to compute the shadow for the interval. One key.
const subnetLatencyShadowDueKey = "{subnet_latency_shadow_due}"

// Claims the publisher lease with the score supply's script, which compares
// measurement times and renews the holder's own claim.
func claimSubnetLatencyShadowPublisher(ctx context.Context, lease string, measuredAt time.Time, settings *SubnetLatencyShadowSettings) (holder string, returnErr error) {
	claimCtx, cancel := context.WithTimeout(ctx, settings.PublisherClaimTimeout)
	defer cancel()
	returnErr = server.RedisWithDeadline(claimCtx, func(r server.RedisClient) error {
		value, err := clientScoreSupplyPublisherClaimScript.Run(
			claimCtx,
			r,
			[]string{subnetLatencyShadowPublisherKey},
			lease,
			strconv.FormatInt(measuredAt.UnixMilli(), 10),
			settings.PublisherLeaseTtl.Milliseconds(),
		).Text()
		if err != nil {
			return err
		}
		holder = value
		return nil
	})
	return
}

var subnetLatencyShadowMetrics = &subnetLatencyShadowCollector{
	settings:  DefaultSubnetLatencyShadowSettings(),
	now:       server.NowUtc,
	publisher: ArindbCanaryPublisher(),
	claim:     claimSubnetLatencyShadowPublisher,
	errorf:    glog.Errorf,
}

func init() {
	prometheus.MustRegister(subnetLatencyShadowMetrics)
	for _, outcome := range []string{"computed", "not_due", "failed"} {
		subnetLatencyShadowRuns.WithLabelValues(outcome)
	}
	prometheus.MustRegister(subnetLatencyShadowRuns)
}

// Holds a computation and claims the lease for it at once.
func (self *subnetLatencyShadowCollector) publish(ctx context.Context, summary *subnetLatencyShadowSummary) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.summary = summary
	}()
	self.publication(ctx)
}

// The computation this process publishes now, else nil.
func (self *subnetLatencyShadowCollector) publication(ctx context.Context) *subnetLatencyShadowSummary {
	now := self.now()
	summary, claimed := func() (*subnetLatencyShadowSummary, *subnetLatencyShadowClaim) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.summary == nil || self.settings.MaxAge < now.Sub(self.summary.measuredAt) {
			return nil, nil
		}
		claimed := self.claimed
		if claimed == nil || claimed.summary != self.summary || self.settings.PublisherClaimMaxAge <= now.Sub(claimed.claimTime) {
			claimed = nil
		}
		return self.summary, claimed
	}()
	if summary == nil {
		return nil
	}
	if claimed == nil {
		lease := clientScoreSupplyLease(summary.measuredAt, self.publisher)
		holder, err := func() (holder string, err error) {
			defer func() {
				if recovered := recover(); recovered != nil {
					holder, err = "", fmt.Errorf("the claim failed: %v", recovered)
				}
			}()
			return self.claim(context.WithoutCancel(ctx), lease, summary.measuredAt, self.settings)
		}()
		// a failed claim publishes: a duplicate costs series, silence the
		// figures
		claimed = &subnetLatencyShadowClaim{
			summary:   summary,
			claimTime: now,
			publishes: err != nil || holder == lease,
		}
		failureStarted := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.summary == summary {
				self.claimed = claimed
			}
			started := err != nil && !self.failing
			self.failing = err != nil
			return started
		}()
		if failureStarted {
			self.errorf("[nclm]latency split shadow publisher lease: %s; this process publishes until a claim succeeds\n", err)
		}
	}
	if !claimed.publishes {
		return nil
	}
	return summary
}

func (self *subnetLatencyShadowCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- subnetLatencyShadowSubnetsDesc
	ch <- subnetLatencyShadowSignalSubnetsDesc
	ch <- subnetLatencyShadowEffectiveDevicesDesc
	ch <- subnetLatencyShadowExpectedLatencyDesc
	ch <- subnetLatencyShadowMovedFractionDesc
	ch <- subnetLatencyShadowCutoffMembersDesc
	ch <- subnetLatencyShadowCutoffSubnetsDesc
	ch <- subnetLatencyShadowRecursiveMembersDesc
	ch <- subnetLatencyShadowRecursiveSubnetsDesc
	ch <- subnetLatencyShadowUnmeasuredMembersDesc
	ch <- subnetLatencyShadowOtherSignalMembersDesc
	ch <- subnetLatencyShadowCappedMembersDesc
	ch <- subnetLatencyShadowSaturatedSubnetsDesc
	ch <- subnetLatencyShadowUrlLatencyProvidersDesc
	ch <- subnetLatencyShadowMeasuredDesc
	ch <- subnetLatencyShadowShareDesc
	ch <- subnetLatencyShadowLatencyRatioDesc
	ch <- subnetLatencyShadowLoadRatioDesc
	ch <- subnetLatencyShadowDrawWeightRatioDesc
	ch <- subnetLatencyShadowDrawMovedFractionDesc
	ch <- subnetLatencyShadowDrawZeroedMembersDesc
	ch <- subnetLatencyShadowDrawEffectiveMembersDesc
	describeSubnetLatencyArms(ch)
}

func (self *subnetLatencyShadowCollector) Collect(ch chan<- prometheus.Metric) {
	summary := self.publication(context.Background())
	if summary == nil {
		return
	}
	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return
		}
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	}
	histogram := func(desc *prometheus.Desc, h *subnetLatencyHistogram, labels ...string) {
		ch <- prometheus.MustNewConstHistogram(desc, h.count, h.sum, h.buckets(), labels...)
	}
	gauge(subnetLatencyShadowMeasuredDesc, float64(summary.measuredAt.UnixMilli())/1000)
	if summary.arms != nil {
		collectSubnetLatencyArms(ch, summary.arms)
	}
	gauge(subnetLatencyShadowUrlLatencyProvidersDesc, float64(summary.urlLatencyProviders))
	gauge(subnetLatencyShadowSubnetsDesc, float64(summary.sharedSubnets), "shared")
	gauge(subnetLatencyShadowSubnetsDesc, float64(summary.singleSubnets), "single")
	for _, signal := range subnetLatencySignals {
		gauge(subnetLatencyShadowSignalSubnetsDesc, float64(summary.signalSubnets[signal]), signal)
	}
	for _, split := range subnetLatencySplits {
		gauge(subnetLatencyShadowEffectiveDevicesDesc, summary.effectiveDevices[split], split)
		for _, signal := range []string{SubnetLatencySignalUrlTcp, SubnetLatencySignalConnectRtt} {
			gauge(subnetLatencyShadowExpectedLatencyDesc, summary.expectedLatencyMillis(split, signal), split, signal)
		}
		histogram(subnetLatencyShadowShareDesc, summary.shares[split], split)
		histogram(subnetLatencyShadowLoadRatioDesc, summary.loadRatios[split], split)
	}
	gauge(subnetLatencyShadowMovedFractionDesc, summary.movedFraction())
	for _, signal := range []string{SubnetLatencySignalUrlTcp, SubnetLatencySignalConnectRtt} {
		gauge(subnetLatencyShadowCutoffMembersDesc, float64(summary.signalCutoffMembers[signal]), signal)
		gauge(subnetLatencyShadowCutoffSubnetsDesc, float64(summary.signalCutoffSubnets[signal]), signal)
		gauge(subnetLatencyShadowRecursiveMembersDesc, float64(summary.signalRecursiveMember[signal]), signal)
		gauge(subnetLatencyShadowRecursiveSubnetsDesc, float64(summary.signalRecursiveSubnet[signal]), signal)
		gauge(subnetLatencyShadowOtherSignalMembersDesc, float64(summary.otherSignalMembers[signal]), signal)
	}
	gauge(subnetLatencyShadowUnmeasuredMembersDesc, float64(summary.unmeasuredCut), "cut")
	gauge(subnetLatencyShadowUnmeasuredMembersDesc, float64(summary.unmeasuredKept), "kept")
	gauge(subnetLatencyShadowCappedMembersDesc, float64(summary.cappedMembers))
	gauge(subnetLatencyShadowSaturatedSubnetsDesc, float64(summary.saturated))
	histogram(subnetLatencyShadowLatencyRatioDesc, summary.latencyRatios)
	for _, mode := range subnetLatencyShadowModes {
		draw := summary.draws[mode]
		if draw == nil {
			continue
		}
		if 0 < draw.currentWeight {
			gauge(subnetLatencyShadowDrawWeightRatioDesc, draw.shadowWeight/draw.currentWeight, mode)
			gauge(subnetLatencyShadowDrawMovedFractionDesc, draw.movedWeight/draw.currentWeight, mode)
		}
		gauge(subnetLatencyShadowDrawZeroedMembersDesc, float64(draw.zeroedMembers), mode)
		for _, split := range subnetLatencySplits {
			gauge(subnetLatencyShadowDrawEffectiveMembersDesc, draw.effectiveMembers(split), mode, split)
		}
	}
}

// Computes the shadow after an export whose pages are published, when it wins
// the interval's due lease, and publishes it. It never fails the export, and
// waits at most its read deadline: every failure is logged and counted.
func runSubnetLatencyShadow(ctx context.Context, locationClientScores map[server.Id]map[server.Id]*ClientScore, measuredAt time.Time) {
	settings := DefaultSubnetLatencyShadowSettings()
	failed := func(format string, args ...any) {
		subnetLatencyShadowRuns.WithLabelValues("failed").Inc()
		glog.Errorf(format, args...)
	}
	server.HandleError(func() {
		due, err := claimSubnetLatencyShadowDue(ctx, settings)
		if err != nil {
			failed("[nclm]latency split shadow due lease: %s\n", err)
			return
		}
		if !due {
			subnetLatencyShadowRuns.WithLabelValues("not_due").Inc()
			return
		}
		readCtx, cancel := context.WithTimeout(ctx, settings.ReadTimeout)
		defer cancel()
		blockNumber, ok, err := readSubnetLatencyDrainedBlock(readCtx)
		if err != nil {
			failed("[nclm]latency split shadow drained block read: %s\n", err)
			return
		}
		if !ok {
			failed("[nclm]latency split shadow: no block drained yet\n")
			return
		}
		rows, err := readSubnetLatencyBlockRows(readCtx, blockNumber)
		if err != nil {
			failed("[nclm]latency split shadow block read: %s\n", err)
			return
		}
		urlTcpMillis, err := readSubnetLatencyUrlTcpMillis(readCtx, measuredAt, settings.Split)
		if err != nil {
			failed("[nclm]latency split shadow url latency read: %s\n", err)
			return
		}
		okCounts, totalCounts, err := readSubnetLatencyUrlOutcomes(readCtx, measuredAt, settings.Split)
		if err != nil {
			failed("[nclm]latency split shadow url outcome read: %s\n", err)
			return
		}
		summary := newSubnetLatencyShadowSummary(measuredAt, blockNumber, rows, urlTcpMillis, locationClientScores, settings)
		summary.arms = newSubnetLatencyArms(blockNumber, rows, urlTcpMillis, okCounts, totalCounts, settings.Split)
		subnetLatencyShadowMetrics.publish(ctx, summary)
		subnetLatencyShadowRuns.WithLabelValues("computed").Inc()
		glog.Infof(
			"[nclm]latency split shadow block %d: %d shared subnets %v, effective providers %.0f -> %.0f, moved %.3f, cut off %d in %d subnets, recursive %d in %d subnets, unmeasured cut %d kept %d, by the other signal %v, capped %d\n",
			blockNumber,
			summary.sharedSubnets,
			summary.signalSubnets,
			summary.effectiveDevices[subnetLatencySplitCurrent],
			summary.effectiveDevices[subnetLatencySplitShadow],
			summary.movedFraction(),
			summary.cutoffMembers,
			summary.cutoffSubnets,
			summary.recursiveMember,
			summary.recursiveSubnet,
			summary.unmeasuredCut,
			summary.unmeasuredKept,
			summary.otherSignalMembers,
			summary.cappedMembers,
		)
		for _, member := range summary.recursiveList {
			glog.Infof(
				"[nclm]latency split shadow recursive candidate client %s network %s: %s %.0f ms, subnet lowest %.0f ms, %d providers on the subnet\n",
				member.ClientId,
				member.NetworkId,
				member.Signal,
				member.LatencyMillis,
				member.LowestMillis,
				member.SubnetMembers,
			)
		}
	}, func(err error) {
		failed("[nclm]latency split shadow: %s\n", err)
	})
}

// Claims the interval's due lease: true when this export computes. A
// non-positive interval computes after every export.
func claimSubnetLatencyShadowDue(ctx context.Context, settings *SubnetLatencyShadowSettings) (due bool, returnErr error) {
	if settings.Interval <= 0 {
		return true, nil
	}
	claimCtx, cancel := context.WithTimeout(ctx, settings.DueTimeout)
	defer cancel()
	returnErr = server.RedisWithDeadline(claimCtx, func(r server.RedisClient) error {
		set, err := r.SetNX(claimCtx, subnetLatencyShadowDueKey, server.NowUtc().UnixMilli(), settings.Interval).Result()
		if err != nil {
			return err
		}
		due = set
		return nil
	})
	return
}

// The members of the newest drained block's subnets at or over ratio times
// their subnet's lowest latency, read only, for `bringyourctl provider
// subnet-latency-split`: every one, ordered by ratio, highest first.
func ListSubnetLatencyRecursiveMembers(ctx context.Context, ratio float64) (blockNumber int64, members []SubnetLatencyRecursiveMember, returnErr error) {
	settings := DefaultSubnetLatencySplitSettings()
	settings.RecursiveRatio = ratio
	members = []SubnetLatencyRecursiveMember{}
	blockNumber, ok, err := readSubnetLatencyDrainedBlock(ctx)
	if err != nil || !ok {
		returnErr = err
		return
	}
	rows, err := readSubnetLatencyBlockRows(ctx, blockNumber)
	if err != nil {
		returnErr = err
		return
	}
	urlTcpMillis, err := readSubnetLatencyUrlTcpMillis(ctx, server.NowUtc(), settings)
	if err != nil {
		returnErr = err
		return
	}
	keys, subnetRows := subnetLatencySubnetRows(rows)
	for _, key := range keys {
		keyRows := subnetRows[key]
		split := newSubnetLatencySplit(subnetLatencySplitMembers(keyRows, urlTcpMillis, ReliabilityBlockDuration), settings)
		for i, row := range keyRows {
			if split.recursive[i] {
				members = append(members, SubnetLatencyRecursiveMember{
					ClientId:      row.clientId,
					NetworkId:     row.networkId,
					Signal:        split.memberSignals[i],
					LatencyMillis: split.latencyMillis[i],
					LowestMillis:  split.memberLowestMillis[i],
					Ratio:         split.latencyMillis[i] / max(split.memberLowestMillis[i], settings.LatencyFloorMillis),
					SubnetMembers: len(keyRows),
				})
			}
		}
	}
	slices.SortStableFunc(members, func(a SubnetLatencyRecursiveMember, b SubnetLatencyRecursiveMember) int {
		switch {
		case b.Ratio < a.Ratio:
			return -1
		case a.Ratio < b.Ratio:
			return 1
		}
		return a.ClientId.Cmp(b.ClientId)
	})
	return
}
