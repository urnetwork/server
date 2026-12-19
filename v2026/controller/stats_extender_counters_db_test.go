package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The per-extender counters on the real lease scripts and the real hour query:
// eight taskworkers come to a closed hour at once, one of them reads it and adds
// the whole of it, and none of them counts a ping of the hour still running.
// Until 2026-12-03 the hour counted was the running one, minutes into it, and
// every taskworker counted it.
func TestStatsExtenderSourceNativeCountsTheClosedHourOnce(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: true}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		hour := server.NowUtc().Truncate(time.Hour)
		busy := server.NewId()
		quiet := server.NewId()
		storedBefore := server.NewId()
		evidence := func(count int64) *int64 { return &count }
		server.Tx(ctx, func(tx server.PgTx) {
			for _, row := range []struct {
				hour               time.Time
				extenderId         server.Id
				pingerKind         int
				pings              int64
				rejections         int64
				evidenceRejections *int64
			}{
				{hour, busy, model.NetworkPingPingerKindProvider, 10, 3, evidence(2)},
				{hour, busy, model.NetworkPingPingerKindExtender, 40, 30, evidence(1)},
				{hour, quiet, model.NetworkPingPingerKindProvider, 7, 0, evidence(0)},
				// a row a release from before the evidence count stored
				{hour, storedBefore, model.NetworkPingPingerKindProvider, 20, 5, nil},
				// the next hour
				{hour.Add(time.Hour), busy, model.NetworkPingPingerKindProvider, 1000, 1000, evidence(1000)},
			} {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
					INSERT INTO network_ping_target_hour_tally (
						hour, target_extender_id, pinger_kind, ping_count, rejection_count, evidence_rejection_count
					) VALUES ($1, $2, $3, $4, $5, $6)
					`,
					row.hour,
					row.extenderId,
					row.pingerKind,
					row.pings,
					row.rejections,
					row.evidenceRejections,
				))
			}
		})

		// a process of the fleet, over its own counters
		type process struct {
			source   *statsExtenderSource
			counters map[*statsCounterVec]*statsCounterVec
			reads    int
		}
		name := "native-" + server.NewId().String()
		processes := []*process{}
		for range 8 {
			p := &process{counters: map[*statsCounterVec]*statsCounterVec{
				statsExtenderPingsCounter:                  newTestStatsCounterVec("extender_pings_total", "extender_id", "pinger_kind"),
				statsExtenderPingRejectionsCounter:         newTestStatsCounterVec("extender_ping_rejections_total", "extender_id"),
				statsExtenderPingEvidenceRejectionsCounter: newTestStatsCounterVec("extender_ping_evidence_rejections_total", "extender_id"),
				statsExtenderPingEvidencePingsCounter:      newTestStatsCounterVec("extender_ping_evidence_pings_total", "extender_id"),
			}}
			counters := []*statsCounterVec{}
			for _, counter := range p.counters {
				counters = append(counters, counter)
			}
			p.source = newStatsExtenderSource(name, func(ctx context.Context, hour time.Time) []statsExtenderCount {
				p.reads += 1
				counts := statsExtenderPingCounts(model.CountExtenderPingsByHour(ctx, hour))
				for i := range counts {
					counts[i].counter = p.counters[counts[i].counter]
				}
				return counts
			}, counters...)
			processes = append(processes, p)
		}
		refreshAll := func(now time.Time) {
			var workers sync.WaitGroup
			for _, p := range processes {
				workers.Add(1)
				go func() {
					defer workers.Done()
					p.source.refresh(ctx, now)
				}()
			}
			workers.Wait()
		}
		fleetSeries := func() map[string]float64 {
			totals := map[string]float64{}
			for _, p := range processes {
				counters := []*statsCounterVec{}
				for _, counter := range p.counters {
					counters = append(counters, counter)
				}
				for series, value := range testStatsCounterSeries(t, counters...) {
					totals[series] += value
				}
			}
			return totals
		}

		// the hour runs, then closes and settles
		refreshAll(hour.Add(10 * time.Minute))
		refreshAll(hour.Add(59 * time.Minute))
		refreshAll(hour.Add(time.Hour + defaultStatsExtenderCounterSettings().HourSettleTimeout - time.Second))
		for _, p := range processes {
			connect.AssertEqual(t, p.reads, 0)
		}
		now := hour.Add(time.Hour + 2*time.Minute)
		refreshAll(now)
		for range 3 {
			now = now.Add(time.Minute)
			refreshAll(now)
		}

		reads := 0
		for _, p := range processes {
			reads += p.reads
			if !p.source.hour.Equal(hour) || p.source.pending != nil {
				t.Errorf("a process is at hour %s, pending %v, want %s", p.source.hour, p.source.pending, hour)
			}
		}
		connect.AssertEqual(t, reads, 1)
		for series, want := range map[string]float64{
			"urnetwork_stats_extender_pings_total " + busy.String() + " provider":         10,
			"urnetwork_stats_extender_pings_total " + busy.String() + " extender":         40,
			"urnetwork_stats_extender_pings_total " + quiet.String() + " provider":        7,
			"urnetwork_stats_extender_pings_total " + storedBefore.String() + " provider": 20,
			"urnetwork_stats_extender_ping_rejections_total " + busy.String():             33,
			"urnetwork_stats_extender_ping_rejections_total " + quiet.String():            0,
			"urnetwork_stats_extender_ping_rejections_total " + storedBefore.String():     5,
			"urnetwork_stats_extender_ping_evidence_rejections_total " + busy.String():    3,
			"urnetwork_stats_extender_ping_evidence_rejections_total " + quiet.String():   0,
			"urnetwork_stats_extender_ping_evidence_pings_total " + busy.String():         50,
			"urnetwork_stats_extender_ping_evidence_pings_total " + quiet.String():        7,
		} {
			totals := fleetSeries()
			if got, ok := totals[series]; !ok || got != want {
				t.Errorf("%s = %v, %t, want %v", series, got, ok, want)
			}
		}
		// the row without an evidence count is in neither evidence counter
		for series := range fleetSeries() {
			for _, counter := range []string{"ping_evidence_rejections_total", "ping_evidence_pings_total"} {
				if series == "urnetwork_stats_extender_"+counter+" "+storedBefore.String() {
					t.Errorf("an unknown evidence count has %s", series)
				}
			}
		}

		// redis remembers the hour for longer than a process looks back, and no
		// lease is left
		keys := processes[0].source.hourKeys(hour)
		var markTtl time.Duration
		server.Redis(ctx, func(client server.RedisClient) { markTtl = client.PTTL(ctx, keys.value).Val() })
		if markTtl <= defaultStatsExtenderCounterSettings().MaxCatchup || defaultStatsExtenderCounterSettings().AddedTimeout < markTtl {
			t.Errorf("the hour's mark lives %s", markTtl)
		}
		if _, exists, err := processes[0].source.store.get(ctx, keys.fill); err != nil || exists {
			t.Errorf("the hour's lease is left: %t, %v", exists, err)
		}

		// the next hour closes, and one process adds it
		now = hour.Add(2*time.Hour + 2*time.Minute)
		for range 4 {
			refreshAll(now)
			now = now.Add(time.Minute)
		}
		reads = 0
		for _, p := range processes {
			reads += p.reads
		}
		connect.AssertEqual(t, reads, 2)
		connect.AssertEqual(t, fleetSeries()["urnetwork_stats_extender_pings_total "+busy.String()+" provider"], float64(1010))
	})
}
