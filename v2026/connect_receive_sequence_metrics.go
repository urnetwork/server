package server

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
)

// receiveSequenceCollector exposes connect's counts of what stops or slows a
// receive sequence (connect transfer_receive_sequence_counts.go) in every
// server executable that embeds the connect library. The proxy's hosted
// devices run without their logs, so for them these counts are the only
// record. One snapshot per scrape.
type receiveSequenceCollector struct {
	gapTimeouts      *prometheus.Desc
	immediateInOrder *prometheus.Desc
}

func newReceiveSequenceCollector() *receiveSequenceCollector {
	return &receiveSequenceCollector{
		gapTimeouts: prometheus.NewDesc(
			"urnetwork_connect_receive_gap_timeouts_total",
			"Receive sequences ended because a missing Pack did not arrive within the gap timeout; everything the sequence carried stood still until then",
			nil,
			nil,
		),
		immediateInOrder: prometheus.NewDesc(
			"urnetwork_connect_receive_immediate_in_order_total",
			"Packs sent for early delivery that found no room for it, their sequence's receipt ranges full most often, and were received in order",
			nil,
			nil,
		),
	}
}

func (self *receiveSequenceCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- self.gapTimeouts
	ch <- self.immediateInOrder
}

func (self *receiveSequenceCollector) Collect(ch chan<- prometheus.Metric) {
	counts := connect.GetReceiveSequenceCounts()
	ch <- prometheus.MustNewConstMetric(self.gapTimeouts, prometheus.CounterValue, float64(counts.GapTimeoutCount))
	ch <- prometheus.MustNewConstMetric(self.immediateInOrder, prometheus.CounterValue, float64(counts.ImmediateInOrderCount))
}

func init() {
	prometheus.MustRegister(newReceiveSequenceCollector())
}
