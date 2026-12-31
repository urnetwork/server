package proxy

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
)

// The collector exports connect's counts as they are, with the answer times
// apart by the exit that gave the answer.
func TestColdStartMetricsExportConnectsCounts(t *testing.T) {
	collector := newColdStartStatsCollector(func() connect.ColdStartCounts {
		return connect.ColdStartCounts{
			Devices:       9,
			Starts:        8,
			Unanswered:    1,
			HedgeExits:    3,
			HedgesRefused: 2,
			Candidates:    20,
			HeldExits:     7,
			FirstExitAnswers: connect.ColdStartAnswers{
				Count: 5, SumSeconds: 2.5, CumulativeCounts: map[float64]uint64{1: 4, 5: 5},
			},
			AddedExitAnswers: connect.ColdStartAnswers{
				Count: 2, SumSeconds: 11, CumulativeCounts: map[float64]uint64{1: 0, 5: 1},
			},
		}
	}, nil)
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(collector)
	expected := `
# HELP urnetwork_proxy_cold_start_hedge_exits_total Exits added to hosted devices whose first connection had no answer
# TYPE urnetwork_proxy_cold_start_hedge_exits_total counter
urnetwork_proxy_cold_start_hedge_exits_total 3
# HELP urnetwork_proxy_cold_start_held_exits Window clients hosted devices hold
# TYPE urnetwork_proxy_cold_start_held_exits gauge
urnetwork_proxy_cold_start_held_exits 7
# HELP urnetwork_proxy_cold_start_answer_seconds Time from a hosted device's first TCP SYN to the first answer any of its flows had, by the exit that gave it (first, added)
# TYPE urnetwork_proxy_cold_start_answer_seconds histogram
urnetwork_proxy_cold_start_answer_seconds_bucket{exit="added",le="1"} 0
urnetwork_proxy_cold_start_answer_seconds_bucket{exit="added",le="5"} 1
urnetwork_proxy_cold_start_answer_seconds_bucket{exit="added",le="+Inf"} 2
urnetwork_proxy_cold_start_answer_seconds_sum{exit="added"} 11
urnetwork_proxy_cold_start_answer_seconds_count{exit="added"} 2
urnetwork_proxy_cold_start_answer_seconds_bucket{exit="first",le="1"} 4
urnetwork_proxy_cold_start_answer_seconds_bucket{exit="first",le="5"} 5
urnetwork_proxy_cold_start_answer_seconds_bucket{exit="first",le="+Inf"} 5
urnetwork_proxy_cold_start_answer_seconds_sum{exit="first"} 2.5
urnetwork_proxy_cold_start_answer_seconds_count{exit="first"} 5
`
	if err := testutil.GatherAndCompare(registry, strings.NewReader(expected),
		"urnetwork_proxy_cold_start_hedge_exits_total", "urnetwork_proxy_cold_start_held_exits", "urnetwork_proxy_cold_start_answer_seconds"); err != nil {
		t.Error(err)
	}
	if count := testutil.CollectAndCount(collector); count != 9 {
		t.Errorf("the collector exports %d metrics, want 9", count)
	}
}
