package statspushlabels

import (
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// Each reserved name is found as a variable, a constrained and a constant
// label, and beside a help text that looks like labels; other names are not.
func TestReservedLabelNames(t *testing.T) {
	registry := prometheus.NewRegistry()
	help := `like "variableLabels: {host}}" and constLabels: {env="x"}`
	registry.MustRegister(
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "none_total", Help: help, ConstLabels: prometheus.Labels{"kind": `host="a",env="b"}`}}, []string{"site_host", "upstream_block"}),
		prometheus.NewGauge(prometheus.GaugeOpts{Name: "bare", Help: help}),
	)
	for _, desc := range registeredDescs(registry) {
		if reserved := reservedLabelNames(desc); len(reserved) != 0 {
			t.Errorf("%v in %s", reserved, desc)
		}
	}
	if err := pushOneSeriesEach(registeredDescs(registry)); err != nil {
		t.Errorf("the others do not push: %s", err)
	}
	for _, labelName := range server.StatsPushReservedLabelNames() {
		registry := prometheus.NewRegistry()
		registry.MustRegister(
			prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "variable", Help: help}, []string{"outcome", labelName}),
			prometheus.NewCounter(prometheus.CounterOpts{Name: "constant_total", Help: help, ConstLabels: prometheus.Labels{"kind": "a", labelName: "b"}}),
			prometheus.V2.NewGaugeVec(prometheus.GaugeVecOpts{
				GaugeOpts:      prometheus.GaugeOpts{Name: "constrained", Help: help},
				VariableLabels: prometheus.ConstrainedLabels{{Name: labelName, Constraint: func(value string) string { return value }}},
			}),
		)
		descs := registeredDescs(registry)
		if len(descs) != 3 {
			t.Fatalf("%d descriptions, want 3", len(descs))
		}
		for _, desc := range descs {
			if reserved := reservedLabelNames(desc); !slices.Equal(reserved, []string{labelName}) {
				t.Errorf("%v, want %s in %s", reserved, labelName, desc)
			}
			if err := pushOneSeriesEach([]*prometheus.Desc{desc}); err == nil {
				t.Errorf("pushed: %s", desc)
			}
		}
	}
}
