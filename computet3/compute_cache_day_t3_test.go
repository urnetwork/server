//go:build sidecar_pending

// Verify that the fleet alarm uses closed model days across networks.
package computet3

import (
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
)

// The query returns one model-day across unrelated networks. The monitor
// reads one alarm per affected model, only after the day closed.
func TestComputeCacheFleetAlertReadsModelSums(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		day := time.Date(2026, time.December, 10, 0, 0, 0, 0, time.UTC)
		rollup := newComputeT3Rollup(t3, day)
		add := func(name string, offset int, input, cached int64) {
			t3.mustExec(`INSERT INTO compute_charge_day (network_id,day,kind,sidecar_id,catalog_id,provider,input_tokens,output_tokens,cached_tokens,seconds,egress_bytes,searches,amount_nano_usd,refunded_nano_usd,count)
				VALUES ($1,$2::date,1,$3,$4,1,$5,0,$6,0,0,0,0,0,1)`, server.NewId(), day.AddDate(0, 0, offset).Format(time.DateOnly), server.NewId(), name, input, cached)
		}
		for i := 1; i <= 7; i++ {
			add("test-code-high", -i, 100, 91)
		}
		add("test-code-high", 0, 100, 60)
		add("test-code-high", 0, 100, 98)
		add("test-research-medium", 0, 100, 79)
		rows, err := model.ComputeCacheDays(rollup.env, t3.ctx, day, day.AddDate(0, 0, 1))
		if err != nil || len(rows) != 2 || rows[0].InputTokens != 200 || rows[0].CachedTokens != 158 {
			t.Fatalf("model totals %v %v", rows, err)
		}
		settings := controller.DefaultComputeCacheAlertSettings()
		if err := controller.ComputeCacheAlertDay(rollup.env, t3.ctx, settings, day); err == nil {
			t.Fatal("read an open day")
		}
		rollup.clock.Advance(24 * time.Hour)
		for range 2 {
			if err := controller.ComputeCacheAlertDay(rollup.env, t3.ctx, settings, day); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range []string{"test-code", "test-research"} {
			if value := rollup.metrics.Value("urnetwork_compute_cache_day_page", name); value != 1 {
				t.Fatalf("model %s alarm %v", name, value)
			}
		}
	})
}
