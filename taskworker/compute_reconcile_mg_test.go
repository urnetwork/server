//go:build sidecar_pending

package taskworker

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/operator-core/coretest"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecarhost"
)

// The levels each gauge was last set to, by provider.
type testReconcileMetrics struct {
	sidecar.Metrics

	stateLock sync.Mutex
	levels    map[string]map[string]float64
}

type testReconcileGauge struct {
	metrics *testReconcileMetrics
	name    string
}

func (self *testReconcileMetrics) Gauge(name string, help string, labelNames ...string) sidecar.MetricsGauge {
	return &testReconcileGauge{metrics: self, name: name}
}

func (self *testReconcileGauge) Set(value float64, labelValues ...string) {
	self.metrics.stateLock.Lock()
	defer self.metrics.stateLock.Unlock()
	if self.metrics.levels[self.name] == nil {
		self.metrics.levels[self.name] = map[string]float64{}
	}
	self.metrics.levels[self.name][labelValues[0]] = value
}

// The compute jobs as the taskworker starts them compare the day before: Chutes took ten dollars from its balance where
// we charged nine at cost, so one review opens, however often the job runs, and the gauge the monitor pages on says the
// gap. Cathedral, which shows no bill, is charged for and opens none, and its gauge says nothing.
func TestTheTaskworkerComparesTheProvidersBills(t *testing.T) {
	if !server.SidecarMgC1Linked() || !server.SidecarMgC2Linked() {
		t.Fatal("this binary links no compute tables: build it under sidecar_pending")
	}
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		env, err := core.NewEnv(&sidecar.ServiceHost{Redis: sidecarhost.NewRedis(nil)}, &core.Grants{Db: true})
		if err != nil {
			tb.Fatal(err)
		}
		coretest.SetGlobalEnv(tb, env)
		db, err := env.Db()
		if err != nil {
			tb.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(tb.Context(), 60*time.Second)
		var lifetime sync.WaitGroup
		defer func() {
			cancel()
			lifetime.Wait()
		}()
		const usd int64 = 1_000_000_000
		settings := work.DefaultComputeJobSettings()
		chutes, cathedral := int16(computeservice.ComputeProviderCodeChutes), int16(computeservice.ComputeProviderCodeCathedral)
		day := model.ComputeReconcileDayDue(time.Now(), settings.ReconcileTimeOfDay)
		if err := model.ComputeChargePartitionsEnsure(env, ctx, []time.Time{day}); err != nil {
			tb.Fatal(err)
		}
		for _, charge := range []struct {
			provider int16
			kind     model.ComputeChargeKind
			costUsd  int64
		}{{provider: chutes, kind: model.ComputeChargeKindInference, costUsd: 9}, {provider: cathedral, kind: model.ComputeChargeKindEnclaveRun, costUsd: 2}} {
			at := day.Add(12 * time.Hour)
			if err := db.Tx(ctx, func(tx operator.DbTx) error {
				_, err := tx.Exec(ctx, `
					INSERT INTO compute_charge (charge_id, network_id, kind, subject_ref, sidecar_id, provider, units,
						amount_nano_usd, cost_nano_usd, absorbed_nano_usd, start_time, end_time, settle_time)
					VALUES ($1, $2, $3, $4, $5, $6, '{}'::jsonb, $7, $7, 0, $8, $8, $8)
				`, server.NewId(), server.NewId(), int16(charge.kind), server.NewId(), server.NewId(), charge.provider, charge.costUsd*usd, at)
				return err
			}); err != nil {
				tb.Fatal(err)
			}
		}
		// fifty dollars half an hour before the day, and forty half an hour after it: read on the hour's half, as the
		// compute hosts read them
		for i := range 26 {
			at := day.Add(time.Duration(i)*time.Hour - 30*time.Minute)
			if _, err := model.ComputeProviderLedgerAppend(env, ctx, &model.ComputeProviderLedgerEntry{
				EntryId: sidecar.NewId(), Provider: chutes, Kind: model.ComputeProviderLedgerBalance, EntryTime: at,
				AmountNanoUsd: 50*usd - 10*usd*int64(min(max(i-1, 0), 20))/20,
			}, 1024); err != nil {
				tb.Fatal(err)
			}
		}

		startComputeJobsFromProcess(ctx, &lifetime)
		job := work.RegisteredJob(work.ComputeJobReconcile)
		if job == nil {
			tb.Fatal("compute_reconcile has no logic")
		}
		for range 2 {
			if _, err := job.Run(ctx, nil); err != nil {
				tb.Fatal(err)
			}
		}
		for provider, want := range map[int16]int{chutes: 1, cathedral: 0} {
			entries, err := model.ComputeProviderLedgerOf(env, ctx, provider, day.AddDate(0, 0, -1), 100)
			if err != nil {
				tb.Fatal(err)
			}
			reviews := []*model.ComputeProviderLedgerEntry{}
			for _, entry := range entries {
				if entry.Kind == model.ComputeProviderLedgerReview {
					reviews = append(reviews, entry)
				}
			}
			if len(reviews) != want || want == 1 && (reviews[0].AmountNanoUsd != 1*usd || !reviews[0].Day.Equal(day)) {
				tb.Fatalf("provider %d has %d reviews, want %d: %+v", provider, len(reviews), want, reviews)
			}
		}

		metrics := &testReconcileMetrics{levels: map[string]map[string]float64{}}
		run, err := newComputeReconcileRun(env, settings, metrics)
		if err != nil {
			tb.Fatal(err)
		}
		if err := run.Publish(ctx); err != nil {
			tb.Fatal(err)
		}
		gaps := metrics.levels[computeservice.ComputeReconcileGapMetric]
		if gap := gaps[string(computeservice.ComputeProviderIdChutes)]; math.Abs(gap-1.0/9) > 1e-9 {
			tb.Fatalf("Chutes' gap reads %v", gap)
		}
		if gap, set := gaps[string(computeservice.ComputeProviderIdCathedral)]; !set || !math.IsNaN(gap) {
			tb.Fatalf("Cathedral's gap reads %v, set %t", gap, set)
		}
	})
}
