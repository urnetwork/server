//go:build sidecar_pending

package controller

// The voided orders of the compute tiers in the Google Play refund leg (payment_reconcile_play_voided.go;
// DESIGN-COMPUTE.md 9.12), on Postgres with MG-C1, against the fake Android Publisher API. disableAllReconcileStores
// fails a test whose run takes a second database session while it holds its lock.

import (
	"strconv"
	"testing"

	"github.com/urnetwork/connect"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A tier's order that Google Play voided with its notice lost: the hourly run finds it in Play's list, reverses its lot
// and ends the Pro it gave, once. The network's other order stands, and a dry run says what it would do and changes
// nothing.
func TestPaymentReconcilePlayVoidedReversesAComputeOrder(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		store := newTestComputeStoreEnv(t)
		fake := newTestComputePlayFake(t)
		play := newTestComputePlayStore(store, fake)
		setProCycleTestData(t, reconcileTestProByteCount)
		start := server.NowUtc()
		const voidedOrderId, keptOrderId = "GPA.4444-4444-4444-44444", "GPA.5555-5555-5555-55555"
		bought := func(name string, token string, orderId string) server.Id {
			networkId := store.network()
			model.Testing_CreateNetwork(store.ctx, networkId, name, server.NewId())
			fake.subscription(token, testComputeUltra, orderId, start, start.AddDate(0, 1, 0), networkId.String(), "")
			if result := testPlayReport(store.ctx, play, networkId, testComputeUltra, token); result.Status != VerifyPurchaseStatusCredited {
				t.Fatalf("%s: the report: %s", name, result.Status)
			}
			connect.AssertEqual(t, model.IsProNetwork(store.ctx, networkId), true)
			return networkId
		}
		voidedNetworkId := bought("synthetic-play-voided", "token_synthetic_voided", voidedOrderId)
		keptNetworkId := bought("synthetic-play-kept", "token_synthetic_kept", keptOrderId)

		defer disableAllReconcileStores(t)()
		env := newPlayWebhookTestEnv(t, playRevokeTestSupporterSkus())
		previousHasCredentials, previousStore := playReconcileHasCredentials, computePlayStoreProcess
		playReconcileHasCredentials = func() bool { return true }
		computePlayStoreProcess = func() *ComputePlayStore { return play }
		defer func() { playReconcileHasCredentials, computePlayStoreProcess = previousHasCredentials, previousStore }()
		env.voidedPurchases = []map[string]any{{
			"purchaseToken": "token_synthetic_voided", "orderId": voidedOrderId, "voidedTimeMillis": strconv.FormatInt(start.UnixMilli(), 10),
		}}
		// the run's events of the voided order, by action
		run := func(dryRun bool) map[string]int {
			t.Helper()
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, store.ctx),
				&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketGoogle}, DryRun: dryRun})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Errors, 0)
			actions := map[string]int{}
			for _, event := range model.GetPaymentReconciliationEvents(store.ctx, result.RunId) {
				if event.Evidence == voidedOrderId {
					actions[event.Action] += 1
				}
			}
			return actions
		}
		connect.AssertEqual(t, run(true), map[string]int{model.PaymentReconcileActionWouldEnd: 1})
		if lot := store.lot(sidecarmodel.ComputeMarketGooglePlay, voidedOrderId); lot == nil || lot.ReversedTime != nil {
			t.Fatalf("a dry run changed the lot: %+v", lot)
		}
		connect.AssertEqual(t, run(false), map[string]int{model.PaymentReconcileActionEnded: 1})
		if lot := store.lot(sidecarmodel.ComputeMarketGooglePlay, voidedOrderId); lot == nil || lot.ReversedTime == nil {
			t.Fatalf("the voided order's lot stands: %+v", lot)
		}
		connect.AssertEqual(t, model.IsProNetwork(store.ctx, voidedNetworkId), false)
		connect.AssertEqual(t, run(false), map[string]int{})
		if lot := store.lot(sidecarmodel.ComputeMarketGooglePlay, keptOrderId); lot == nil || lot.ReversedTime != nil {
			t.Fatalf("the other order's lot: %+v", lot)
		}
		connect.AssertEqual(t, model.IsProNetwork(store.ctx, keptNetworkId), true)
	})
}

// A voided order that the compute ledger takes no refund of now is not settled: the run records an error, never an end,
// and the next run settles it, since its lot still stands.
func TestPaymentReconcilePlayVoidedComputeOrderWaitsForTheLedger(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		store := newTestComputeStoreEnv(t)
		fake := newTestComputePlayFake(t)
		play := newTestComputePlayStore(store, fake)
		setProCycleTestData(t, reconcileTestProByteCount)
		start := server.NowUtc()
		const orderId = "GPA.6666-6666-6666-66666"
		networkId := store.network()
		model.Testing_CreateNetwork(store.ctx, networkId, "synthetic-play-waits", server.NewId())
		fake.subscription("token_synthetic_waits", testComputeUltra, orderId, start, start.AddDate(0, 1, 0), networkId.String(), "")
		if result := testPlayReport(store.ctx, play, networkId, testComputeUltra, "token_synthetic_waits"); result.Status != VerifyPurchaseStatusCredited {
			t.Fatalf("the report: %s", result.Status)
		}
		previousStore := computePlayStoreProcess
		computePlayStoreProcess = func() *ComputePlayStore { return play }
		defer func() { computePlayStoreProcess = previousStore }()
		takes := false
		play.deps.Active = func() bool { return takes }
		// what a run records of the order that it found voided
		settle := func() map[string]int {
			runId := server.NewId()
			playVoidedComputeSettle(store.ctx, runId, []*playVoidedComputeOrder{{orderId: orderId, networkId: &networkId}})
			actions := map[string]int{}
			for _, event := range model.GetPaymentReconciliationEvents(store.ctx, runId) {
				actions[event.Action] += 1
			}
			return actions
		}
		connect.AssertEqual(t, settle(), map[string]int{model.PaymentReconcileActionError: 1})
		if lot := store.lot(sidecarmodel.ComputeMarketGooglePlay, orderId); lot == nil || lot.ReversedTime != nil {
			t.Fatalf("the ledger took no refund, and the lot is %+v", lot)
		}
		takes = true
		connect.AssertEqual(t, settle(), map[string]int{model.PaymentReconcileActionEnded: 1})
		if lot := store.lot(sidecarmodel.ComputeMarketGooglePlay, orderId); lot == nil || lot.ReversedTime == nil {
			t.Fatalf("the voided order's lot stands: %+v", lot)
		}
	})
}
