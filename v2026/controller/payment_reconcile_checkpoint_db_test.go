package controller

// The paged legs' checkpoints (payment_reconcile_budget.go): what a run leaves
// for the next, and what it counts. Needs the test database and redis
// (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The open-renewal leg's cycle over more renewals than its budget: each run
// leaves a checkpoint with what is left, the next continues after it, a
// completed cycle starts over, and the runs count as exhausted until the one
// that completes the cycle.
func TestPaymentReconcileStripeRenewalCycleCheckpoint(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		stripeEnv := newStripeReconcileTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)
		const budget = 4

		windows := paymentReconcileStarveTestPaidMonths(t, ctx, stripeEnv, now, "cycle", 10)
		exhaustedRuns := func() float64 {
			return testutil.ToFloat64(paymentReconcileLegRuns.WithLabelValues(model.SubscriptionMarketStripe, paymentReconcileLegRenewals, paymentReconcileBudgetExhausted))
		}
		withinRuns := func() float64 {
			return testutil.ToFloat64(paymentReconcileLegRuns.WithLabelValues(model.SubscriptionMarketStripe, paymentReconcileLegRenewals, paymentReconcileBudgetWithin))
		}
		exhaustedBefore := exhaustedRuns()
		withinBefore := withinRuns()

		var cycleStart *time.Time
		for i, wantBacklog := range []int{6, 2, 0} {
			readsBefore := stripeEnv.statusRequests.Load()
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), paymentReconcileStarveTestOptions(t, budget))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Errors, 0)
			wantReads := min(budget, 10-4*i)
			connect.AssertEqual(t, stripeEnv.statusRequests.Load()-readsBefore, int64(wantReads))

			checkpoint := &stripeRenewalsCheckpoint{}
			run := &paymentReconcileRun{clientSession: reconcileTestSession(t, ctx)}
			connect.AssertEqual(t, run.readCheckpoint(model.SubscriptionMarketStripe, paymentReconcileLegRenewals, checkpoint), true)
			connect.AssertEqual(t, checkpoint.Examined, wantReads)
			connect.AssertEqual(t, checkpoint.Backlog, wantBacklog)
			connect.AssertEqual(t, checkpoint.Complete, wantBacklog == 0)
			connect.AssertEqual(t, testutil.ToFloat64(paymentReconcileLegBacklog.WithLabelValues(model.SubscriptionMarketStripe, paymentReconcileLegRenewals)), float64(wantBacklog))
			if wantBacklog == 0 {
				connect.AssertEqual(t, checkpoint.CycleStart == nil, true)
			} else {
				// the cycle keeps the start of its first run
				connect.AssertNotEqual(t, checkpoint.CycleStart, nil)
				if cycleStart == nil {
					cycleStart = checkpoint.CycleStart
				}
				connect.AssertEqual(t, checkpoint.CycleStart.Equal(*cycleStart), true)
			}
		}
		for _, window := range windows {
			connect.AssertEqual(t, stripeEnv.invoiceReadCount(window.invoiceId), 1)
		}
		connect.AssertEqual(t, exhaustedRuns()-exhaustedBefore, float64(2))
		connect.AssertEqual(t, withinRuns()-withinBefore, float64(1))

		// a new cycle starts at the first renewal again
		_, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), paymentReconcileStarveTestOptions(t, budget))
		connect.AssertEqual(t, err, nil)
		read := 0
		for _, window := range windows {
			if stripeEnv.invoiceReadCount(window.invoiceId) == 2 {
				read += 1
			}
		}
		connect.AssertEqual(t, read, budget)
	})
}
