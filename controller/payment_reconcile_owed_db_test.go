//go:build sidecar_pending

package controller

// A compute tier's or a Team's store purchase whose notice was lost, found by the payment reconciliation and settled
// after it (payment_reconcile_owed.go; DESIGN.md 20.9, DESIGN-COMPUTE.md 9.12; PAY-6), on Postgres with MG6 and MG-C1,
// against the fake App Store of payment_reconcile_apple_history_db_test.go and the fake Android Publisher API. Under
// -tags sidecar_pending, since the ledger's tables are MG-C1's.

import (
	"context"
	"maps"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const testOwedDay = 24 * time.Hour

// The compute ledger, the process's App Store paths over it, and the App Store's own record.
type testOwedCompute struct {
	*testComputeStoreEnv
	apple   *ComputeAppleStore
	history *appleHistoryTestEnv
	now     time.Time
}

func newTestOwedCompute(t testing.TB) *testOwedCompute {
	t.Helper()
	setProCycleTestData(t, reconcileTestProByteCount)
	self := &testOwedCompute{testComputeStoreEnv: newTestComputeStoreEnv(t), now: server.NowUtc().Truncate(time.Second)}
	self.apple, _ = newTestComputeAppleStore(self.testComputeStoreEnv)
	self.history = newAppleHistoryTestEnv(t)
	previous := computeAppleStoreProcess
	computeAppleStoreProcess = func() *ComputeAppleStore { return self.apple }
	t.Cleanup(func() { computeAppleStoreProcess = previous })
	return self
}

// A network that stands for the ledger and for Pro.
func (self *testOwedCompute) named(name string) server.Id {
	networkId := self.network()
	model.Testing_CreateNetwork(self.ctx, networkId, name, server.NewId())
	return networkId
}

// One run over store. No run may fail.
func testOwedRun(t testing.TB, ctx context.Context, store string, dryRun bool) *PaymentReconcileRunResult {
	t.Helper()
	result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx), &PaymentReconcileRunOptions{Stores: []string{store}, DryRun: dryRun})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, result.Errors, 0)
	return result
}

// How often each of actions is on file for the store's payment, dry runs left out.
func testOwedEvents(ctx context.Context, store string, evidence string, actions ...string) []int {
	counts := make([]int, len(actions))
	server.Db(ctx, func(conn server.PgConn) {
		for i, action := range actions {
			server.Raise(conn.QueryRow(ctx, `
				SELECT count(*) FROM payment_reconciliation_event
				WHERE store = $1 AND action = $2 AND evidence = $3 AND NOT dry_run
			`, store, action, evidence).Scan(&counts[i]))
		}
	})
	return counts
}

// The claims of a refunded transaction.
func testOwedRefunded(claims map[string]any, revocation time.Time) map[string]any {
	refunded := maps.Clone(claims)
	refunded["revocationDate"] = float64(revocation.UnixMilli())
	return refunded
}

// A tier's month the App Store refunded with its notice lost: a run finds it in the App Store's list, and once the run
// is over its lot is reversed and its tier ended, once. A dry run says so and changes nothing, and a refund the App
// Store took back since ends nothing.
func TestPaymentOwedComputeRefundIsReconciled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer disableAllReconcileStores(t)()
		self := newTestOwedCompute(t)
		store := model.SubscriptionMarketApple
		start := self.now.Add(-3 * testOwedDay)
		bought := func(name string, transactionId string) (server.Id, map[string]any) {
			networkId := self.named(name)
			claims := (&testAppleTransaction{transactionId: transactionId, productId: testComputePro, networkId: &networkId, purchase: start}).claims()
			processed, err := self.apple.Notification(self.ctx, testAppleNotification("SUBSCRIBED", "INITIAL_BUY", claims))
			if err != nil || !processed {
				t.Fatalf("%s: the purchase's notice: %t %v", name, processed, err)
			}
			self.history.add(t, "SUBSCRIBED", start, claims)
			self.history.add(t, "REFUND", self.now.Add(-2*testOwedDay), testOwedRefunded(claims, self.now.Add(-2*testOwedDay)))
			return networkId, claims
		}
		const refundedId, reversedId = "9100000000000001", "9100000000000002"
		networkId, _ := bought("owed-compute-refund", refundedId)
		keptNetworkId, kept := bought("owed-compute-refund-reversed", reversedId)
		self.history.setCurrent(reversedId, kept)

		connect.AssertEqual(t, testOwedRun(t, self.ctx, store, true).Ended, 1)
		if lot := self.lot(sidecarmodel.ComputeMarketAppStore, refundedId); lot == nil || lot.ReversedTime != nil {
			t.Fatalf("a dry run changed the lot: %+v", lot)
		}
		for range 2 {
			testOwedRun(t, self.ctx, store, false)
			if lot := self.lot(sidecarmodel.ComputeMarketAppStore, refundedId); lot == nil || lot.ReversedTime == nil {
				t.Fatalf("the refunded month's lot stands: %+v", lot)
			}
			if tier := self.tier(networkId); tier == nil || tier.State != sidecarmodel.ComputeTierStateEnded {
				t.Fatalf("the refunded month's tier: %+v", tier)
			}
			connect.AssertEqual(t, model.IsProNetwork(self.ctx, networkId), false)
			if lot := self.lot(sidecarmodel.ComputeMarketAppStore, reversedId); lot == nil || lot.ReversedTime != nil {
				t.Fatalf("the lot of a refund Apple took back: %+v", lot)
			}
			connect.AssertEqual(t, model.IsProNetwork(self.ctx, keptNetworkId), true)
			actions := []string{model.PaymentReconcileActionRefundOwed, model.PaymentReconcileActionEnded, model.PaymentReconcileActionRefundMoot, model.PaymentReconcileActionError}
			connect.AssertEqual(t, testOwedEvents(self.ctx, store, refundedId, actions...), []int{1, 1, 0, 0})
			connect.AssertEqual(t, testOwedEvents(self.ctx, store, reversedId, actions...), []int{1, 0, 1, 0})
		}
	})
}

// A tier's renewal whose notice was lost is credited its month once, however the App Store's first answer fails, and
// auto-renew then says what the App Store says now, a plan cancelled since. A month whose notice arrived is left alone,
// and is no error of the run's.
func TestPaymentOwedComputeRenewalIsReconciled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer disableAllReconcileStores(t)()
		self := newTestOwedCompute(t)
		store := model.SubscriptionMarketApple
		networkId := self.named("owed-compute-renewal")
		const firstId, renewalId = "9200000000000001", "9200000000000002"
		renewalStart := self.now.Add(-5 * testOwedDay)
		first := (&testAppleTransaction{transactionId: firstId, productId: testComputeMini, networkId: &networkId, purchase: renewalStart.AddDate(0, -1, 0)}).claims()
		renewal := (&testAppleTransaction{
			transactionId: renewalId, originalId: firstId, productId: testComputeMini, networkId: &networkId, purchase: renewalStart, reason: computeAppleReasonRenewal,
		}).claims()
		if processed, err := self.apple.Notification(self.ctx, testAppleRenewalNotification("SUBSCRIBED", "INITIAL_BUY", first, 1, testComputeMini)); err != nil || !processed {
			t.Fatalf("the first month: %t %v", processed, err)
		}
		connect.AssertEqual(t, self.plan(networkId).On, true)
		self.history.add(t, "SUBSCRIBED", renewalStart.AddDate(0, -1, 0), first)
		self.history.add(t, "DID_RENEW", renewalStart, renewal)
		self.history.setStatuses(renewalId, &appleSubscriptionStatusesResponse{Data: []*appleSubscriptionGroup{{LastTransactions: []*appleLastTransaction{{
			Status: 1, OriginalTransactionId: firstId, SignedTransactionInfo: appleTestJws(t, renewal),
			SignedRenewalInfo: appleTestJws(t, map[string]any{"originalTransactionId": firstId, "autoRenewStatus": 0, "autoRenewProductId": testComputeMini}),
		}}}}})

		month := testComputeTierGrantCredits(sidecar.ComputeTierMini, testComputeCpu1HourNanoUsd)
		actions := []string{model.PaymentReconcileActionSaleOwed, model.PaymentReconcileActionCredited, model.PaymentReconcileActionError}
		self.history.setInfoDown(true)
		testOwedRun(t, self.ctx, store, false)
		if !testComputeCreditedIs(self.credited(networkId), month) {
			t.Fatalf("credited %v while the App Store did not answer", self.credited(networkId))
		}
		connect.AssertEqual(t, testOwedEvents(self.ctx, store, renewalId, actions...), []int{1, 0, 1})
		self.history.setInfoDown(false)
		for range 2 {
			testOwedRun(t, self.ctx, store, false)
			if !testComputeCreditedIs(self.credited(networkId), 2*month) {
				t.Fatalf("credited %v, want two months of %v", self.credited(networkId), month)
			}
			connect.AssertEqual(t, testOwedEvents(self.ctx, store, renewalId, actions...), []int{1, 1, 1})
			connect.AssertEqual(t, testOwedEvents(self.ctx, store, firstId, actions...), []int{0, 0, 0})
			connect.AssertEqual(t, self.plan(networkId).On, false)
			if tier := self.tier(networkId); tier == nil || tier.State != sidecarmodel.ComputeTierStateEnding || !tier.PeriodEnd.Equal(renewalStart.AddDate(0, 1, 0)) {
				t.Fatalf("the renewed tier: %+v", tier)
			}
		}
	})
}

// A month that can't be credited however often it is tried goes to support once its time is over, and is left there.
func TestPaymentOwedSaleGoesToSupport(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer disableAllReconcileStores(t)()
		previous := paymentOwedSettings
		paymentOwedSettings = &PaymentOwedSettings{SweepBatchCount: 1, SaleMaxAge: 0}
		defer func() { paymentOwedSettings = previous }()
		self := newTestOwedCompute(t)
		store := model.SubscriptionMarketApple
		networkId := self.named("owed-compute-support")
		const transactionId = "9300000000000001"
		start := self.now.Add(-testOwedDay)
		self.history.add(t, "SUBSCRIBED", start, (&testAppleTransaction{transactionId: transactionId, productId: testComputeMini, networkId: &networkId, purchase: start}).claims())
		self.history.setInfoDown(true)
		for range 2 {
			testOwedRun(t, self.ctx, store, false)
			connect.AssertEqual(t, testOwedEvents(self.ctx, store, transactionId,
				model.PaymentReconcileActionSaleOwed, model.PaymentReconcileActionCreditUnfulfillable, model.PaymentReconcileActionCredited), []int{1, 1, 0})
			self.history.setInfoDown(false)
		}
		if !testComputeCreditedIs(self.credited(networkId), 0) {
			t.Fatalf("credited %v after support was told", self.credited(networkId))
		}
	})
}

// An order of a tier that Google Play voided with its notice lost: a run finds it in Play's list, and once the run is
// over its lot is reversed, once.
func TestPaymentOwedPlayComputeVoidIsReconciled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		store := newTestComputeStoreEnv(t)
		fake := newTestComputePlayFake(t)
		play := newTestComputePlayStore(store, fake)
		networkId := store.network()
		model.Testing_CreateNetwork(store.ctx, networkId, "owed-compute-void", server.NewId())
		start := server.NowUtc()
		const token, orderId = "token_synthetic_owed", "GPA.4444-4444-4444-44444"
		fake.subscription(token, testComputeUltra, orderId, start, start.AddDate(0, 1, 0), networkId.String(), "")
		if result := testPlayReport(store.ctx, play, networkId, testComputeUltra, token); result.Status != VerifyPurchaseStatusCredited {
			t.Fatalf("the report: %s", result.Status)
		}

		defer disableAllReconcileStores(t)()
		playEnv := newPlayWebhookTestEnv(t, playRevokeTestSupporterSkus())
		previousHasCredentials, previousStore := playReconcileHasCredentials, computePlayStoreProcess
		playReconcileHasCredentials = func() bool { return true }
		computePlayStoreProcess = func() *ComputePlayStore { return play }
		defer func() { playReconcileHasCredentials, computePlayStoreProcess = previousHasCredentials, previousStore }()
		playEnv.voidedPurchases = []map[string]any{{
			"purchaseToken": token, "orderId": orderId, "voidedTimeMillis": strconv.FormatInt(start.UnixMilli(), 10),
		}}
		market := model.SubscriptionMarketGoogle
		connect.AssertEqual(t, testOwedRun(t, store.ctx, market, true).Ended, 1)
		if lot := store.lot(sidecarmodel.ComputeMarketGooglePlay, orderId); lot == nil || lot.ReversedTime != nil {
			t.Fatalf("a dry run changed the lot: %+v", lot)
		}
		for range 2 {
			testOwedRun(t, store.ctx, market, false)
			if lot := store.lot(sidecarmodel.ComputeMarketGooglePlay, orderId); lot == nil || lot.ReversedTime == nil {
				t.Fatalf("the voided order's lot stands: %+v", lot)
			}
			connect.AssertEqual(t, testOwedEvents(store.ctx, market, orderId, model.PaymentReconcileActionRefundOwed, model.PaymentReconcileActionEnded, model.PaymentReconcileActionError), []int{1, 1, 0})
		}
	})
}

// A Team's month in the App Store with every notice lost: support hears of it while its network is no Team, the next
// month is credited once and holds the seats, and its refund ends them.
func TestPaymentOwedTeamMonthIsReconciled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		defer disableAllReconcileStores(t)()
		history := newAppleHistoryTestEnv(t)
		store := model.SubscriptionMarketApple
		actions := []string{
			model.PaymentReconcileActionSaleOwed, model.PaymentReconcileActionCredited, model.PaymentReconcileActionCreditUnfulfillable,
			model.PaymentReconcileActionRefundOwed, model.PaymentReconcileActionEnded, model.PaymentReconcileActionError,
		}

		early := self.apple("team-early", self.now.Add(-3*time.Hour))
		history.add(t, "SUBSCRIBED", self.now.Add(-3*time.Hour), early)
		for range 2 {
			testOwedRun(t, ctx, store, false)
			connect.AssertEqual(t, testOwedEvents(ctx, store, "team-early", actions...), []int{1, 0, 1, 0, 0, 0})
		}
		self.convert(t, ctx)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})

		claims := self.apple("team-owed", self.now.Add(-2*time.Hour))
		history.add(t, "DID_RENEW", self.now.Add(-2*time.Hour), claims)
		connect.AssertEqual(t, testOwedRun(t, ctx, store, true).Credited, 1)
		connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})
		for range 2 {
			testOwedRun(t, ctx, store, false)
			connect.AssertEqual(t, self.paid(ctx), []int64{5, 0})
			connect.AssertEqual(t, testOwedEvents(ctx, store, "team-owed", actions...), []int{1, 1, 0, 0, 0, 0})
		}

		history.add(t, "REFUND", self.now.Add(-time.Hour), testOwedRefunded(claims, self.now.Add(-time.Hour)))
		for range 2 {
			testOwedRun(t, ctx, store, false)
			connect.AssertEqual(t, self.paid(ctx), []int64{0, 0})
			connect.AssertEqual(t, testOwedEvents(ctx, store, "team-owed", actions...), []int{1, 1, 0, 1, 1, 0})
		}
	})
}
