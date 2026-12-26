package controller

import (
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// The light-speed gauge's series are the pairs a run named, in its order, a
// pair named twice added up; a run before the check names none. Pure.
func TestStatsDeriveLightBoundValues(t *testing.T) {
	connect.AssertEqual(t, len(statsDeriveLightBoundValues(nil)), 0)
	values := statsDeriveLightBoundValues([]model.DeriveLightBoundCount{
		{Listed: "bd", Closest: "us", Count: 12},
		{Listed: "ae", Closest: "fr", Count: 3},
		{Listed: "bd", Closest: "us", Count: 1},
		{Listed: model.DeriveLightBoundOtherLabel, Closest: model.DeriveLightBoundOtherLabel, Count: 2},
	})
	connect.AssertEqual(t, values, []statsLabeledValue{
		{labelValues: []string{"bd", "us"}, value: 13},
		{labelValues: []string{"ae", "fr"}, value: 3},
		{labelValues: []string{"other", "other"}, value: 2},
	})
}
