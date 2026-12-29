package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026/model"
)

// The listed and unlisted seal-proven providers, and the share they make, are
// published each refresh so the share can be watched as it climbs; counts that
// could not read the listings publish nothing new.
func TestStatsPublishProviderPostQuantumIdentityShare(t *testing.T) {
	counts := statsProviderEgressTestCounts()
	counts.PostQuantumIdentityCounts = map[string]int64{
		model.ProviderPostQuantumIdentityListed:   58_542,
		model.ProviderPostQuantumIdentityUnlisted: 14_635,
	}
	statsPublishProviderEgressCounts(counts)
	if got := testutil.ToFloat64(statsProviderPostQuantumIdentityGauge.gauge.WithLabelValues(model.ProviderPostQuantumIdentityListed)); got != 58_542 {
		t.Errorf("listed %v", got)
	}
	if got := testutil.ToFloat64(statsProviderPostQuantumIdentityGauge.gauge.WithLabelValues(model.ProviderPostQuantumIdentityUnlisted)); got != 14_635 {
		t.Errorf("unlisted %v", got)
	}
	share := testutil.ToFloat64(statsProviderPostQuantumIdentityShareGauge.gauge)
	if share < 0.8 || 0.80001 < share {
		t.Errorf("share %v", share)
	}

	counts.PostQuantumIdentityCounts = nil
	statsPublishProviderEgressCounts(counts)
	if got := testutil.ToFloat64(statsProviderPostQuantumIdentityShareGauge.gauge); got != share {
		t.Errorf("an unread listing replaced the share with %v", got)
	}

	statsPublishPostQuantumIdentityStrict(true)
	if got := testutil.ToFloat64(statsProviderPostQuantumIdentityStrictGauge.gauge); got != 1 {
		t.Errorf("strict %v", got)
	}
}

// Strict post-quantum identity starts at the refresh whose counts meet 80% of
// the seal-proven providers (owner decision D8), and not one provider before;
// counts without listings start nothing, and a failed start is only logged.
func TestStatsStartPostQuantumIdentityStrictAtTheThreshold(t *testing.T) {
	settings := model.DefaultPostQuantumIdentitySettings()
	cases := []struct {
		listed   int64
		unlisted int64
		starts   bool
	}{
		{listed: 7_999, unlisted: 2_001, starts: false},
		{listed: 8_000, unlisted: 2_000, starts: true},
		{listed: 0, unlisted: 73_177, starts: false},
		{listed: 0, unlisted: 0, starts: false},
	}
	for _, c := range cases {
		counts := statsProviderEgressTestCounts()
		counts.PostQuantumIdentityCounts = map[string]int64{
			model.ProviderPostQuantumIdentityListed:   c.listed,
			model.ProviderPostQuantumIdentityUnlisted: c.unlisted,
		}
		starts := 0
		statsStartPostQuantumIdentityStrict(context.Background(), counts, settings, func(context.Context, time.Time) (bool, error) {
			starts += 1
			return true, nil
		})
		if (starts == 1) != c.starts || 1 < starts {
			t.Errorf("%d listed, %d unlisted: %d starts", c.listed, c.unlisted, starts)
		}
	}

	unread := statsProviderEgressTestCounts()
	statsStartPostQuantumIdentityStrict(context.Background(), unread, settings, func(context.Context, time.Time) (bool, error) {
		t.Error("counts without listings started strict")
		return true, nil
	})
	statsStartPostQuantumIdentityStrict(context.Background(), nil, settings, func(context.Context, time.Time) (bool, error) {
		t.Error("no counts started strict")
		return true, nil
	})
	met := statsProviderEgressTestCounts()
	met.PostQuantumIdentityCounts = map[string]int64{model.ProviderPostQuantumIdentityListed: 1}
	statsStartPostQuantumIdentityStrict(context.Background(), met, settings, func(context.Context, time.Time) (bool, error) {
		return false, errors.New("redis unavailable")
	})
}
