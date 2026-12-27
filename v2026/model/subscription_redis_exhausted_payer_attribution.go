// Refusals for a payer's exhaustion, attributed to their payer within bounds.
//
// urnetwork_connect_contract_failures_total{cause="insufficient_balance"}
// counts refusals, not payers. From 2026-12-13 one free provider network,
// whose own open contracts' escrow held its whole daily grant, drew up to
// about 11,000 refusals a minute at the api, past the fleet alert's 4,000,
// and looked like a fleet problem: nothing in the series said that one payer
// made them. Payer ids cannot be metric labels, so each refusal is counted
// three bounded ways:
//   - urnetwork_contract_exhausted_payer_refusals_total{payer_bucket}: a fixed
//     hash of the payer network into 32 buckets, the same in every process
//     and release. A fleet's refusals spread over the buckets; one payer's
//     fill one, so the largest bucket's share tells them apart wherever the
//     series are summed. The alert discounts that share (warp
//     grafana/alerting/contract-failures.yml).
//   - urnetwork_contract_exhausted_payers: the distinct payers this process
//     refused in its last full window.
//   - one log line a window, when the window had refusals, with the payer
//     that had the most. The process's log scrubber hashes its network id
//     into a log id token (server.ProcessLogIdHasher); an operator matches
//     it to a network with `bringyourctl log-id-hash`.
//
// A refusal is counted where it notes its payer as exhausted
// (redisExhaustedPayers.note): every census refusal and every proven one, in
// escrow admission or before a control request's state query. The internal
// prober's refusals note nothing and are not counted. A refusal the
// degradation valve turns into a zero-escrow contract, and one whose recovery
// rerun is funded, are counted: these count admission's refusals, the payer's
// state, not the requests' outcomes.
package model

import (
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

type ExhaustedPayerAttributionSettings struct {
	// The window the distinct payers and the payer with the most refusals are
	// counted over, aligned to the clock, and how often the line is logged.
	// Non-positive counts no window: only the buckets.
	Window time.Duration
	// The most payers one window counts by id, about 40 bytes each. A payer
	// past it counts in the window's refusals and its bucket, not as a payer.
	MaxPayerCount int
}

func DefaultExhaustedPayerAttributionSettings() *ExhaustedPayerAttributionSettings {
	return &ExhaustedPayerAttributionSettings{
		Window:        1 * time.Minute,
		MaxPayerCount: 64 * 1024,
	}
}

// The payer_bucket label's values: a fixed function of the payer network id,
// so the label set and a payer's bucket never change.
const exhaustedPayerBucketCount = 32

var exhaustedPayerBucketLabels = func() []string {
	labels := make([]string, exhaustedPayerBucketCount)
	for index := range labels {
		labels[index] = fmt.Sprintf("%02d", index)
	}
	return labels
}()

var exhaustedPayerRefusalCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_contract_exhausted_payer_refusals_total",
	Help: "Escrow admission refusals for the payer's exhaustion, by payer_bucket, a fixed hash of the payer network into 32 buckets that is the same in every process: one payer's refusals fill one bucket, a fleet's spread over all. The internal prober's refusals are not counted; a refusal the degradation valve turns into a zero-escrow contract is.",
}, []string{"payer_bucket"})

func init() {
	for _, label := range exhaustedPayerBucketLabels {
		exhaustedPayerRefusalCounter.WithLabelValues(label)
	}
	prometheus.MustRegister(
		exhaustedPayerRefusalCounter,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "urnetwork_contract_exhausted_payers",
			Help: "Distinct payer networks this process refused for their exhaustion in its last full minute, at most 65,536.",
		}, func() float64 {
			return float64(processExhaustedPayerAttribution.last(time.Now()).payerCount)
		}),
	)
}

// The payer's bucket, as a label value.
func exhaustedPayerBucket(payerNetworkId server.Id) string {
	hash := fnv.New32a()
	hash.Write(payerNetworkId[:])
	return exhaustedPayerBucketLabels[hash.Sum32()%exhaustedPayerBucketCount]
}

// One window's refusals, summarized.
type exhaustedPayerWindowSummary struct {
	start        time.Time
	refusalCount int
	payerCount   int
	// the payer with the most refusals, the earliest counted on a tie
	topPayerId server.Id
	topCount   int
}

// The process's attribution of exhaustion refusals to their payers. Safe for
// concurrent use.
type exhaustedPayerAttribution struct {
	settings *ExhaustedPayerAttributionSettings

	stateLock    sync.Mutex
	start        time.Time
	refusalCount int
	payerCounts  map[server.Id]int
	topPayerId   server.Id
	topCount     int
	// the last full window's summary
	lastSummary exhaustedPayerWindowSummary
}

var processExhaustedPayerAttribution = newExhaustedPayerAttribution(DefaultExhaustedPayerAttributionSettings())

func newExhaustedPayerAttribution(settings *ExhaustedPayerAttributionSettings) *exhaustedPayerAttribution {
	return &exhaustedPayerAttribution{
		settings:    settings,
		payerCounts: map[server.Id]int{},
	}
}

// Counts one refusal for the payer at now, and logs the window it ended, if
// that window had refusals.
func (self *exhaustedPayerAttribution) refused(payerNetworkId server.Id, now time.Time) {
	exhaustedPayerRefusalCounter.WithLabelValues(exhaustedPayerBucket(payerNetworkId)).Inc()
	if self.settings.Window <= 0 {
		return
	}
	ended, ok := func() (exhaustedPayerWindowSummary, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		ended, ok := self.rollWithLock(now)
		self.refusalCount += 1
		count, counted := self.payerCounts[payerNetworkId]
		if counted || len(self.payerCounts) < self.settings.MaxPayerCount {
			count += 1
			self.payerCounts[payerNetworkId] = count
			if self.topCount < count {
				self.topPayerId, self.topCount = payerNetworkId, count
			}
		}
		return ended, ok
	}()
	if ok {
		// the network id is hashed into a log id by the process's log scrubber
		glog.Infof(
			"[contract]exhausted payers %s: %d refusals by %d payers, the most %d by %s (bucket %s)\n",
			ended.start.UTC().Format(time.RFC3339), ended.refusalCount, ended.payerCount,
			ended.topCount, ended.topPayerId, exhaustedPayerBucket(ended.topPayerId),
		)
	}
}

// The last full window's summary at now.
func (self *exhaustedPayerAttribution) last(now time.Time) exhaustedPayerWindowSummary {
	if self.settings.Window <= 0 {
		return exhaustedPayerWindowSummary{}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.rollWithLock(now)
	return self.lastSummary
}

// Starts the window now is in, if the running one has ended, and returns the
// summary of the one it ended when that had refusals.
func (self *exhaustedPayerAttribution) rollWithLock(now time.Time) (exhaustedPayerWindowSummary, bool) {
	start := now.Truncate(self.settings.Window)
	if !start.After(self.start) {
		return exhaustedPayerWindowSummary{}, false
	}
	ended := exhaustedPayerWindowSummary{
		start:        self.start,
		refusalCount: self.refusalCount,
		payerCount:   len(self.payerCounts),
		topPayerId:   self.topPayerId,
		topCount:     self.topCount,
	}
	if self.start.Add(self.settings.Window).Equal(start) {
		self.lastSummary = ended
	} else {
		// no refusal in the window before this one
		self.lastSummary = exhaustedPayerWindowSummary{start: start.Add(-self.settings.Window)}
	}
	self.start = start
	self.refusalCount = 0
	clear(self.payerCounts)
	self.topPayerId, self.topCount = server.Id{}, 0
	return ended, 0 < ended.refusalCount
}
