// Verify registration and actual metric increments through actions and draws.
package model

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Distinct requests, departures and admission paths are counted exactly once.
func TestEarlyAccessMetrics(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program, now, _ := earlyAccessDrawFixture(t, EarlyAccessModeOn, 2, 5000, 5, 2)
		metric := func(m prometheus.Metric) *dto.Metric {
			t.Helper()
			result := &dto.Metric{}
			if err := m.Write(result); err != nil {
				t.Fatal(err)
			}
			return result
		}
		id, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, id, "participant", userId)
		client := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: id, UserId: userId})
		args := &EarlyAccessArgs{Program: program}
		for range 2 {
			if result, err := RequestEarlyAccess(args, client); err != nil || result.Error != nil {
				t.Fatalf("request: %+v, %v", result, err)
			}
		}
		if metric(earlyAccessRequests.WithLabelValues(program)).GetCounter().GetValue() != 1 || metric(earlyAccessWaiting.WithLabelValues(program)).GetGauge().GetValue() != 3 || metric(earlyAccessObserved.WithLabelValues(program)).GetGauge().GetValue() == 0 {
			t.Fatal("request counters or waiting size")
		}
		leave := func(from string) {
			t.Helper()
			if result, err := LeaveEarlyAccess(args, client); err != nil || result.Error != nil {
				t.Fatalf("leave: %+v, %v", result, err)
			}
			if metric(earlyAccessLeaves.WithLabelValues(program, from)).GetCounter().GetValue() != 1 {
				t.Fatalf("%s leave missing", from)
			}
		}
		leave("waitlist")
		op := EarlyAccessOperation{Action: "admit", Program: program, NetworkId: &id, Reason: "staff"}
		preview, err := DecideEarlyAccess(ctx, op, now, true, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecideEarlyAccess(ctx, op, now, false, preview.Digest); err != nil {
			t.Fatal(err)
		}
		leave("beta")
		// A manual count survives departure and an otherwise untouched
		// draw keeps its entire daily quota.
		planned, err := ReviewEarlyAccessDay(ctx, program, now, "")
		if err != nil || planned.Manual != 1 || planned.Finished || planned.Fifo != 1 || planned.Random != 1 {
			t.Fatalf("separate manual count and quota: %+v %v", planned, err)
		}
		for range 2 {
			if _, err := AdmitEarlyAccessDay(ctx, program, now.Add(24*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		for _, path := range []string{EarlyAccessAdmitPathDailyFifo, EarlyAccessAdmitPathDailyRandom, EarlyAccessAdmitPathManual} {
			if metric(earlyAccessAdmissions.WithLabelValues(program, path)).GetCounter().GetValue() != 1 {
				t.Errorf("wrong count for %s", path)
			}
			observation := metric(earlyAccessDays.WithLabelValues(program, path).(prometheus.Metric)).GetHistogram()
			if path == EarlyAccessAdmitPathManual {
				if observation.GetSampleCount() != 0 {
					t.Fatal("manual admission with no request changed latency")
				}
			} else if observation.GetSampleCount() != 1 || observation.GetSampleSum() < 1 {
				t.Errorf("wrong latency for %s", path)
			}
		}
		if metric(earlyAccessWaiting.WithLabelValues(program)).GetGauge().GetValue() != 0 {
			t.Fatal("stale waitlist size")
		}
	})
}
