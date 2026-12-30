package proxy

// How the hosted devices that share one set of counters start, as connect
// counts it (connect.ColdStartStats): how long a device's first TCP SYN waits
// for the first answer any of its flows has, the devices that close without one,
// the exits they try, hold and add. cold_start_trial.go has one set for each way
// a device can start.
//
// The exit label says which exit gave the first answer: first, one the device's
// windows built anyway, or added, one connect's silent exit hedge built.
//
// The series carry no proxy, client or network id; the scrape adds the host and
// block.

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
)

// Reads one counters instance at scrape time.
type coldStartStatsCollector struct {
	counts func() connect.ColdStartCounts

	devicesDesc       *prometheus.Desc
	startsDesc        *prometheus.Desc
	unansweredDesc    *prometheus.Desc
	hedgeExitsDesc    *prometheus.Desc
	hedgesRefusedDesc *prometheus.Desc
	candidatesDesc    *prometheus.Desc
	heldExitsDesc     *prometheus.Desc
	answerDesc        *prometheus.Desc
}

func newColdStartStatsCollector(counts func() connect.ColdStartCounts, labels prometheus.Labels) *coldStartStatsCollector {
	return &coldStartStatsCollector{
		counts:            counts,
		devicesDesc:       prometheus.NewDesc("urnetwork_proxy_cold_start_device_windows_total", "Hosted devices whose windows opened; one that changes its location opens again", nil, labels),
		startsDesc:        prometheus.NewDesc("urnetwork_proxy_cold_start_connecting_total", "Hosted devices that sent a first TCP SYN", nil, labels),
		unansweredDesc:    prometheus.NewDesc("urnetwork_proxy_cold_start_unanswered_total", "Hosted devices that sent a first TCP SYN and closed with no answer to any flow", nil, labels),
		hedgeExitsDesc:    prometheus.NewDesc("urnetwork_proxy_cold_start_hedge_exits_total", "Exits added to hosted devices whose first connection had no answer", nil, labels),
		hedgesRefusedDesc: prometheus.NewDesc("urnetwork_proxy_cold_start_hedges_refused_total", "Times a hosted device asked to add an exit and the process's budget held none", nil, labels),
		candidatesDesc:    prometheus.NewDesc("urnetwork_proxy_cold_start_candidates_total", "Window clients hosted devices began to build, admitted or not", nil, labels),
		heldExitsDesc:     prometheus.NewDesc("urnetwork_proxy_cold_start_held_exits", "Window clients hosted devices hold", nil, labels),
		answerDesc:        prometheus.NewDesc("urnetwork_proxy_cold_start_answer_seconds", "Time from a hosted device's first TCP SYN to the first answer any of its flows had, by the exit that gave it (first, added)", []string{"exit"}, labels),
	}
}

func (self *coldStartStatsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- self.devicesDesc
	ch <- self.startsDesc
	ch <- self.unansweredDesc
	ch <- self.hedgeExitsDesc
	ch <- self.hedgesRefusedDesc
	ch <- self.candidatesDesc
	ch <- self.heldExitsDesc
	ch <- self.answerDesc
}

func (self *coldStartStatsCollector) Collect(ch chan<- prometheus.Metric) {
	counts := self.counts()
	counter := func(desc *prometheus.Desc, count uint64) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.CounterValue, float64(count))
	}
	counter(self.devicesDesc, counts.Devices)
	counter(self.startsDesc, counts.Starts)
	counter(self.unansweredDesc, counts.Unanswered)
	counter(self.hedgeExitsDesc, counts.HedgeExits)
	counter(self.hedgesRefusedDesc, counts.HedgesRefused)
	counter(self.candidatesDesc, counts.Candidates)
	ch <- prometheus.MustNewConstMetric(self.heldExitsDesc, prometheus.GaugeValue, float64(counts.HeldExits))
	answers := func(exit string, answers connect.ColdStartAnswers) {
		ch <- prometheus.MustNewConstHistogram(self.answerDesc, answers.Count, answers.SumSeconds, answers.CumulativeCounts, exit)
	}
	answers("first", counts.FirstExitAnswers)
	answers("added", counts.AddedExitAnswers)
}
