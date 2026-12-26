package model

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// How far the operator block traffic rollup has read, which is the as-of of the
// open block's bytes on GET /account/epochs. Each run sets it to where it
// starts, before its first statement, and again to what it wrote, so a process
// whose runs all fail still shows where the rollup stands. A vector without
// labels, so a process that has not run the rollup exports nothing, not zero.
var operatorBlockTrafficReadThroughGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "operator_block_traffic",
	Name:      "read_through_timestamp_seconds",
	Help:      "Unix time of the sweep time the operator block traffic rollup is read through, as of this process's last run; the newest over all processes is where the rollup stands.",
}, nil)

func init() {
	prometheus.MustRegister(operatorBlockTrafficReadThroughGauge)
}

func observeOperatorBlockTrafficReadThrough(readThrough time.Time) {
	operatorBlockTrafficReadThroughGauge.WithLabelValues().Set(float64(readThrough.Unix()))
}
