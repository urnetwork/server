package main

import (
	"testing"

	"github.com/urnetwork/server/v2026/internal/statspushlabels"
)

// No metric of this process has a label that the stats push adds itself.
func TestMetricLabelsLeaveTheStatsPushItsOwn(t *testing.T) {
	statspushlabels.RequireNoneReserved(t)
}
