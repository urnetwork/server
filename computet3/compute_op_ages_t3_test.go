//go:build sidecar_pending

package computet3

// The ledger's gauges on the private stack's PostgreSQL (DESIGN-COMPUTE §14.7): the settlement lag, which monitor
// reads as the ledger family's liveness, and the operation rows by state and age, published with none of them, with
// rows standing, and again once they are booked.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/operator-core/coretest"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
)

func TestComputeOpAgesPublishTheSettlementLag(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		now := time.Now().UTC().Truncate(time.Second)
		rollup := newComputeT3Rollup(t3, now)
		publish := func() {
			t3.t.Helper()
			if err := controller.ComputeOpAgesPublish(rollup.env, t3.ctx); err != nil {
				t3.t.Fatal(err)
			}
		}
		check := func(lag float64, open float64, openCount float64, settledCount float64) {
			t3.t.Helper()
			for _, gauge := range []struct {
				name   string
				labels []string
				value  float64
			}{
				{"urnetwork_compute_settlement_lag_seconds", nil, lag},
				{"urnetwork_compute_op_oldest_seconds", []string{"settled"}, lag},
				{"urnetwork_compute_op_oldest_seconds", []string{"open"}, open},
				{"urnetwork_compute_ops", []string{"open"}, openCount},
				{"urnetwork_compute_ops", []string{"settled"}, settledCount},
			} {
				if value := rollup.metrics.Value(gauge.name, gauge.labels...); value != gauge.value {
					t3.t.Fatalf("%s %v is %v, want %v", gauge.name, gauge.labels, value, gauge.value)
				}
			}
		}
		publish()
		check(0, 0, 0, 0)

		ledger := newComputeT3Ledger(t3)
		ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(20), now.Add(-72*time.Hour), nil)
		insert := func(state model.ComputeOpState, start time.Time, settled time.Time) {
			t3.t.Helper()
			op := &model.ComputeOp{
				OpKey: server.NewId(), NetworkId: ledger.networkId, State: state, Kind: model.ComputeChargeKindInference,
				SubjectRef: server.NewId(), SidecarId: ledger.sidecarId, Provider: 1, StartTime: start,
				HoldNanoUsd: 1000, ReserveNanoUsd: 1000,
			}
			insertRow := model.ComputeOpInsertOpen
			if state == model.ComputeOpStateSettled {
				op.Outcome = &model.ComputeOpOutcome{Units: model.ComputeUnits{InputTokens: 10}, AmountNanoUsd: 1000,
					CostNanoUsd: 900, EndTime: settled, SettleTime: settled}
				insertRow = model.ComputeOpInsertSettled
			}
			if inserted, _, err := insertRow(rollup.env, t3.ctx, rollup.settings, op); err != nil || !inserted {
				t3.t.Fatalf("a %s row: %v %v", state, inserted, err)
			}
		}
		// the lag runs from the settlement, not from the call's start
		insert(model.ComputeOpStateSettled, now.Add(-time.Hour), now.Add(-90*time.Second))
		insert(model.ComputeOpStateSettled, now.Add(-2*time.Hour), now.Add(-30*time.Second))
		insert(model.ComputeOpStateOpen, now.Add(-5*time.Minute), time.Time{})
		publish()
		check(90, 300, 1, 2)

		if result := ledger.book(); result.BookedCount != 2 {
			t3.t.Fatalf("the booking: %+v", result)
		}
		publish()
		check(0, 300, 1, 0)
	})
}

// A process whose ledger answers from a script: the ages it is given, and no row for any other question. It holds no
// database, so what the minute's job asks and publishes is all there is to see.
type opAgesEnv struct {
	operator.Env
	clock   operator.Clock
	metrics operator.Metrics
	ages    []model.ComputeOpAge
}

func (self *opAgesEnv) Clock() (operator.Clock, error) { return self.clock, nil }

func (self *opAgesEnv) Metrics() (operator.Metrics, error) { return self.metrics, nil }

func (self *opAgesEnv) Db() (operator.Db, error) { return opAgesDb{env: self}, nil }

type opAgesDb struct {
	env *opAgesEnv
}

func (self opAgesDb) Db(ctx context.Context, callback func(conn operator.DbConn) error, options ...operator.DbOption) error {
	return callback(opAgesConn{env: self.env})
}

func (self opAgesDb) Tx(ctx context.Context, callback func(tx operator.DbTx) error, options ...operator.DbOption) error {
	return errors.New("a run without a row to recover has nothing to write")
}

type opAgesConn struct {
	operator.DbConn
	env *opAgesEnv
}

func (self opAgesConn) Query(ctx context.Context, sql string, args ...any) (operator.DbRows, error) {
	if strings.Contains(sql, "GROUP BY state") {
		return &opAgesRows{ages: self.env.ages}, nil
	}
	return &opAgesRows{}, nil
}

type opAgesRows struct {
	ages    []model.ComputeOpAge
	readRow int
}

func (self *opAgesRows) Next() bool {
	self.readRow += 1
	return self.readRow <= len(self.ages)
}

func (self *opAgesRows) Scan(dest ...any) error {
	age := self.ages[self.readRow-1]
	*dest[0].(*int16), *dest[1].(*int64), *dest[2].(*time.Time) = int16(age.State), age.Count, age.OldestTime
	return nil
}

func (self *opAgesRows) Err() error { return nil }

func (self *opAgesRows) Close() {}

// The minute's job publishes the ages over the process's own Env, with every loop of compute_settle stopped: a figure
// that only booking published would not say that booking stands still.
func TestComputeOpRecoverPublishesTheSettlementLag(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	metrics := sidecartest.NewFakeMetrics(nil)
	coretest.SetGlobalEnv(t, &opAgesEnv{
		clock: sidecartest.NewFakeClock(now), metrics: metrics,
		ages: []model.ComputeOpAge{
			{State: model.ComputeOpStateOpen, Count: 1, OldestTime: now.Add(-5 * time.Minute)},
			{State: model.ComputeOpStateSettled, Count: 2, OldestTime: now.Add(-90 * time.Second)},
		},
	})
	job := work.RegisteredJob(work.ComputeJobOpRecover)
	if job == nil {
		t.Fatal("compute_op_recover is not bound")
	}
	if _, err := job.Run(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	for _, gauge := range []struct {
		name   string
		labels []string
		value  float64
	}{
		{"urnetwork_compute_settlement_lag_seconds", nil, 90},
		{"urnetwork_compute_op_oldest_seconds", []string{"settled"}, 90},
		{"urnetwork_compute_op_oldest_seconds", []string{"open"}, 300},
		{"urnetwork_compute_ops", []string{"open"}, 1},
		{"urnetwork_compute_ops", []string{"settled"}, 2},
	} {
		if value := metrics.Value(gauge.name, gauge.labels...); value != gauge.value {
			t.Errorf("after the minute's job %s %v is %v, want %v", gauge.name, gauge.labels, value, gauge.value)
		}
	}
}
