package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The make-up's journal reads back the kinds asked for, from an epoch on, oldest
// first, with amounts exactly as written; other kinds and deployments are not
// read.
func TestStDemandEventsOfKinds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		stDemandDbSetup(ctx)
		key, other := StDeploymentKey("mainnet-makeup-test"), StDeploymentKey("another-makeup-deployment")
		at := time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC)
		AddStDemandEvent(ctx, key, at, 16, "makeup_needs_owner", map[string]any{"missed_epoch": "13"})
		AddStDemandEvent(ctx, key, at.Add(time.Minute), 17, "makeup_started", map[string]any{"missed_epoch": "15", "amount_rao": "3000000000000", "transfer_rao": "3000000000017"})
		AddStDemandEvent(ctx, key, at.Add(2*time.Minute), 17, "makeup_topped_up", map[string]any{"missed_epoch": "15", "minimum_rao": "3000000000017", "tx": "0xabc"})
		AddStDemandEvent(ctx, key, at.Add(3*time.Minute), 17, "swapped", map[string]any{"usdc_micro": 5})
		AddStDemandEvent(ctx, key, at.Add(4*time.Minute), 11, "makeup_topped_up", map[string]any{"missed_epoch": "9", "minimum_rao": "1"})
		AddStDemandEvent(ctx, other, at, 17, "makeup_topped_up", map[string]any{"missed_epoch": "15", "minimum_rao": "9"})
		events := GetStDemandEventsOfKinds(ctx, key, []string{"makeup_needs_owner", "makeup_started", "makeup_topped_up"}, 12)
		if len(events) != 3 {
			t.Fatalf("%d events", len(events))
		}
		if events[0].Kind != "makeup_needs_owner" || events[0].Epoch != 16 || events[1].Kind != "makeup_started" || events[2].Kind != "makeup_topped_up" ||
			events[2].Data["minimum_rao"] != "3000000000017" || events[2].Data["tx"] != "0xabc" || !events[2].EventTime.Equal(at.Add(2*time.Minute)) {
			t.Fatalf("%+v %+v %+v", events[0], events[1], events[2])
		}
		if events := GetStDemandEventsOfKinds(ctx, key, nil, 0); len(events) != 0 {
			t.Fatal(events)
		}
	})
}
