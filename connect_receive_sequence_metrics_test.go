package server

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// The collector reports both of connect's counts, without a label, and passes a
// pedantic registry.
func TestReceiveSequenceCollectorReportsConnectCounts(t *testing.T) {
	registry := prometheus.NewPedanticRegistry()
	if err := registry.Register(newReceiveSequenceCollector()); err != nil {
		t.Fatal(err)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, family := range families {
		names[family.GetName()] = true
		if metrics := family.GetMetric(); len(metrics) != 1 || len(metrics[0].GetLabel()) != 0 || metrics[0].GetCounter() == nil {
			t.Errorf("%s = %v, want one counter without a label", family.GetName(), metrics)
		}
	}
	for _, name := range []string{
		"urnetwork_connect_receive_gap_timeouts_total",
		"urnetwork_connect_receive_immediate_in_order_total",
	} {
		if !names[name] {
			t.Errorf("%s is not reported: %v", name, names)
		}
	}
	if len(names) != 2 {
		t.Errorf("families = %v, want 2", names)
	}
}
