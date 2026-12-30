//go:build sidecar_pending

package controller

// The App Store's notification history for what is no Pro (payment_reconcile_apple_products.go): a Team's months and
// the compute tiers, whose notices our webhook lost, against the fake App Store of
// payment_reconcile_apple_history_db_test.go. disableAllReconcileStores fails a test whose run takes a second database
// session while it holds its lock.

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The transaction as the App Store answers it once its money went back.
func testAppleRefunded(claims map[string]any, refundTime time.Time) map[string]any {
	refunded := map[string]any{"revocationDate": float64(refundTime.UnixMilli()), "revocationReason": float64(0)}
	for key, value := range claims {
		refunded[key] = value
	}
	return refunded
}

// A Team's month whose notice was lost is credited by the hourly run once its network is a Team, and one whose
// refund's notice was lost ends, and stays ended. A refund found before anything credited its payment is on file, so a
// report of the old claims credits nothing. A dry run writes nothing.
func TestTeamStoreAppleLostNoticesAreReconciled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		run := func(dryRun bool, credited int, ended int, seats int64) *PaymentReconcileRunResult {
			t.Helper()
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx),
				&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketApple}, DryRun: dryRun})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, []int{result.Errors, result.Credited, result.Ended}, []int{0, credited, ended})
			// the hourly run ends a month at the time it ran, by the server's clock
			self.now = server.NowUtc()
			connect.AssertEqual(t, self.paid(ctx), seats)
			return result
		}
		start := self.now.Add(-3 * time.Hour)
		sold := self.apple("team-1", start)
		env.add(t, "SUBSCRIBED", start, sold)

		// paid, and nobody made the network a Team yet: a person can see it, and the run goes on asking
		result := run(false, 0, 0, 0)
		unfulfillable := appleHistoryTestEvents(model.GetPaymentReconciliationEvents(ctx, result.RunId), model.PaymentReconcileActionCreditUnfulfillable, "team-1")
		connect.AssertEqual(t, len(unfulfillable), 1)
		connect.AssertEqual(t, unfulfillable[0].Details["reason"], any("network_no_team"))
		self.convert(ctx)
		run(true, 1, 0, 0)
		run(false, 1, 0, 3)
		run(false, 0, 0, 3)
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeTeam)), 1)
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeSupporter)), 0)

		// a family member's copy ends nothing, and a refund the App Store took back since leaves the month
		family := testAppleRefunded(self.apple("team-family", start), self.now)
		family["inAppOwnershipType"] = "FAMILY_SHARED"
		env.add(t, "REFUND", start.Add(time.Hour), family)
		env.add(t, "REFUND", start.Add(time.Hour), testAppleRefunded(sold, self.now))
		env.setCurrent("team-1", sold)
		run(false, 0, 0, 3)
		connect.AssertEqual(t, env.infoReadCount("team-family"), 0)

		env.setCurrent("team-1", testAppleRefunded(sold, self.now))
		run(true, 0, 1, 3)
		run(false, 0, 1, 0)
		reads := env.infoReadCount("team-1")
		run(false, 0, 0, 0)
		// settled: the run asks the App Store no more about it
		connect.AssertEqual(t, env.infoReadCount("team-1"), reads)

		// sold and refunded with both notices lost
		second := self.apple("team-2", start)
		env.add(t, "DID_RENEW", start.Add(2*time.Hour), second)
		env.add(t, "REFUND", start.Add(2*time.Hour), testAppleRefunded(second, self.now))
		run(false, 0, 0, 0)
		connect.AssertEqual(t, model.TeamStorePaymentRefundedInConn(nil, ctx, model.SubscriptionMarketApple, "team-2"), true)
		connect.AssertEqual(t, self.verifyApple(t, ctx, second, self.networkId), VerifyPurchaseStatusInvalid)
		connect.AssertEqual(t, self.paid(ctx), int64(0))
	})
}

// A Team's purchase that names no network waits for the app's report of it, on file for support, and is credited to
// the network that report bound; a month that is over is on file and credits nothing.
func TestTeamStoreAppleLostNoticeWaitsForItsNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(ctx)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		start := self.now.Add(-3 * time.Hour)
		unnamed := self.apple("team-unnamed-1", start)
		unnamed["originalTransactionId"] = "team-unnamed-1"
		delete(unnamed, "appAccountToken")
		env.add(t, "OFFER_REDEEMED", start, unnamed)
		over := self.apple("team-over", self.now.AddDate(0, -2, 0))
		env.add(t, "DID_RENEW", start, over)
		run := func(credited int) map[string]any {
			t.Helper()
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx),
				&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketApple}})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, []int{result.Errors, result.Credited}, []int{0, credited})
			reasons := map[string]any{}
			for _, event := range model.GetPaymentReconciliationEvents(ctx, result.RunId) {
				if event.Action == model.PaymentReconcileActionCreditUnfulfillable {
					reasons[event.Evidence] = event.Details["reason"]
				}
			}
			return reasons
		}
		connect.AssertEqual(t, run(0), map[string]any{"team-unnamed-1": "destination_unresolved", "team-over": "period_ended"})
		// each is on file once
		connect.AssertEqual(t, run(0), map[string]any{})
		connect.AssertEqual(t, self.paid(ctx), int64(0))

		// the app's report of the first month bound the subscription, and its renewal's notice is lost
		connect.AssertEqual(t, self.verifyApple(t, ctx, unnamed, self.networkId), VerifyPurchaseStatusCredited)
		renewed := self.apple("team-unnamed-2", start.Add(time.Hour))
		renewed["originalTransactionId"] = "team-unnamed-1"
		delete(renewed, "appAccountToken")
		env.add(t, "DID_RENEW", start.Add(time.Hour), renewed)
		connect.AssertEqual(t, run(1), map[string]any{})
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, self.networkId, model.SubscriptionTypeTeam)), 2)
	})
}

// A Team's refund the App Store took back, that notice lost too, gives the month back in the hourly run: one that was
// credited and ended, and one that was refunded before anything credited it. A refund that stands gives nothing back.
func TestTeamStoreAppleLostReversalGivesTheMonthBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(ctx)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		start := self.now.Add(-3 * time.Hour)
		run := func(dryRun bool, credited int, seats int64) {
			t.Helper()
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx),
				&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketApple}, DryRun: dryRun})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, []int{result.Errors, result.Credited, result.Ended}, []int{0, credited, 0})
			connect.AssertEqual(t, self.paid(ctx), seats)
		}
		for i, transactionId := range []string{"team-reversed-credited", "team-reversed-never"} {
			// two renewals of one window are one row
			sold := self.apple(transactionId, start.Add(time.Duration(i)*time.Minute))
			if i == 0 {
				connect.AssertEqual(t, self.verifyApple(t, ctx, sold, self.networkId), VerifyPurchaseStatusCredited)
			}
			refunded := testAppleRefunded(sold, self.now)
			self.notifyApple(t, ctx, "REFUND", "", refunded)
			connect.AssertEqual(t, self.paid(ctx), int64(0))
			env.add(t, "REFUND_REVERSED", start.Add(time.Hour), sold)
			// the money went back again since: the reversal the list holds gives nothing back
			env.setCurrent(transactionId, refunded)
			run(false, 0, 0)
			env.setCurrent(transactionId, sold)
			run(true, 1, 0)
			run(false, 1, 3)
			reads := env.infoReadCount(transactionId)
			run(false, 0, 3)
			connect.AssertEqual(t, env.infoReadCount(transactionId), reads)

			// the refund that comes next ends it for the next round
			self.notifyApple(t, ctx, "REFUND", "", refunded)
			env.setCurrent(transactionId, refunded)
			run(false, 0, 0)
		}
	})
}

// A Team's month that was credited and is over is on nobody's list once its grants are deleted: the App Store's list goes
// months back at the first run, and each such month was on file as paid for nothing.
func TestTeamStoreAppleMonthHadAndOverIsNotOnFile(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newTestStoreTeam(t, ctx)
		self.convert(ctx)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		now := self.now
		start := now.AddDate(0, -2, 0)
		had := self.apple("team-had", start)
		self.now = start.Add(time.Hour)
		connect.AssertEqual(t, self.verifyApple(t, ctx, had, self.networkId), VerifyPurchaseStatusCredited)
		self.now = now
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM transfer_balance WHERE network_id = $1`, self.networkId))
		})
		env.add(t, "DID_RENEW", now.Add(-3*time.Hour), had)
		missed := self.apple("team-missed", start)
		env.add(t, "DID_RENEW", now.Add(-3*time.Hour), missed)

		result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, ctx),
			&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketApple}})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, []int{result.Errors, result.Credited}, []int{0, 0})
		events := model.GetPaymentReconciliationEvents(ctx, result.RunId)
		connect.AssertEqual(t, len(appleHistoryTestEvents(events, model.PaymentReconcileActionCreditUnfulfillable, "team-had")), 0)
		connect.AssertEqual(t, len(appleHistoryTestEvents(events, model.PaymentReconcileActionCreditUnfulfillable, "team-missed")), 1)
	})
}

// A compute tier's month whose lot was credited and whose Pro was not, as a process that stopped between the two leaves
// it, gets its Pro from the hourly run, and a refund that reversed the lot alone ends the Pro and the tier: the lot said
// that both were settled.
func TestComputeAppleNoticesStoppedHalfwayAreReconciled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		store := newTestComputeStoreEnv(t)
		apple, _ := newTestComputeAppleStore(store)
		previous := computeAppleStoreProcess
		computeAppleStoreProcess = func() *ComputeAppleStore { return apple }
		defer func() { computeAppleStoreProcess = previous }()
		setProCycleTestData(t, 10*model.Tib)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		networkId := store.network()
		model.Testing_CreateNetwork(store.ctx, networkId, "synthetic-compute-halfway", server.NewId())
		start := server.NowUtc().Add(-3 * time.Hour).Truncate(time.Second)
		const transactionId = "9100000000000003"
		sold := (&testAppleTransaction{transactionId: transactionId, productId: testComputeMini, networkId: &networkId, purchase: start}).claims()
		env.add(t, "SUBSCRIBED", start, sold)
		run := func(ended int) {
			t.Helper()
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, store.ctx),
				&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketApple}})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Errors, 0)
			events := model.GetPaymentReconciliationEvents(store.ctx, result.RunId)
			connect.AssertEqual(t, len(appleHistoryTestEvents(events, model.PaymentReconcileActionError, transactionId)), 0)
			connect.AssertEqual(t, len(appleHistoryTestEvents(events, model.PaymentReconcileActionEnded, transactionId)), ended)
		}
		exec := func(sql string, args ...any) {
			server.Tx(store.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(store.ctx, sql, args...))
			})
		}
		renewals := func(open bool) int64 {
			return store.count(`SELECT count(*) FROM subscription_renewal WHERE network_id = $1 AND market = $2 AND transaction_id = $3 AND ($4 < end_time) = $5`,
				networkId, model.SubscriptionMarketComputeTier, transactionId, server.NowUtc(), open)
		}
		run(0)
		connect.AssertEqual(t, renewals(true), int64(1))

		exec(`DELETE FROM subscription_renewal WHERE network_id = $1 AND transaction_id = $2`, networkId, transactionId)
		run(0)
		connect.AssertEqual(t, renewals(true), int64(1))
		connect.AssertEqual(t, store.count(`SELECT count(*) FROM compute_lot WHERE market_ref = $1`, transactionId), int64(1))
		// settled: the run asks the App Store no more about it
		reads := env.infoReadCount(transactionId)
		run(0)
		connect.AssertEqual(t, env.infoReadCount(transactionId), reads)

		env.add(t, "REFUND", start.Add(time.Hour), testAppleRefunded(sold, start.Add(time.Hour)))
		run(1)
		connect.AssertEqual(t, []int64{renewals(true), renewals(false)}, []int64{0, 1})
		connect.AssertEqual(t, store.tier(networkId).State, sidecarmodel.ComputeTierStateEnded)
		run(0)
		exec(`UPDATE subscription_renewal SET end_time = $3 WHERE network_id = $1 AND transaction_id = $2`, networkId, transactionId, start.AddDate(0, 1, 0))
		run(1)
		connect.AssertEqual(t, []int64{renewals(true), renewals(false)}, []int64{0, 1})
		exec(`UPDATE compute_tier SET state = $2 WHERE network_id = $1`, networkId, int16(sidecarmodel.ComputeTierStateActive))
		run(1)
		connect.AssertEqual(t, store.tier(networkId).State, sidecarmodel.ComputeTierStateEnded)
		run(0)
	})
}

// A compute tier's month that a Team had, whose network was deleted since, is on nobody's list: a Team takes no Pro, so
// the month looked half done, and the credit that went again found no network and put a delivered month on file as paid
// for nothing.
func TestComputeAppleMonthOfADeletedNetworkIsNotOnFile(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		store := newTestComputeStoreEnv(t)
		apple, _ := newTestComputeAppleStore(store)
		previous := computeAppleStoreProcess
		computeAppleStoreProcess = func() *ComputeAppleStore { return apple }
		defer func() { computeAppleStoreProcess = previous }()
		setProCycleTestData(t, 10*model.Tib)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		networkId := store.network()
		model.Testing_CreateNetwork(store.ctx, networkId, "synthetic-compute-deleted", server.NewId())
		start := server.NowUtc().Add(-3 * time.Hour).Truncate(time.Second)
		const transactionId = "9100000000000004"
		env.add(t, "SUBSCRIBED", start, (&testAppleTransaction{transactionId: transactionId, productId: testComputeMini, networkId: &networkId, purchase: start}).claims())
		run := func() {
			t.Helper()
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, store.ctx),
				&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketApple}})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Errors, 0)
		}
		run()
		if store.lot(sidecarmodel.ComputeMarketAppStore, transactionId) == nil {
			t.Fatal("the month was not credited")
		}

		server.Tx(store.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(store.ctx, `DELETE FROM subscription_renewal WHERE network_id = $1`, networkId))
			server.RaisePgResult(tx.Exec(store.ctx, `DELETE FROM network WHERE network_id = $1`, networkId))
		})
		store.networks.Delete(networkId)
		reads := env.infoReadCount(transactionId)
		run()
		connect.AssertEqual(t, env.infoReadCount(transactionId), reads)
		connect.AssertEqual(t, store.count(`SELECT count(*) FROM payment_reconciliation_event WHERE evidence = $1 AND action = $2`,
			transactionId, model.PaymentReconcileActionCreditUnfulfillable), int64(0))
	})
}

// A compute tier's month whose notice was lost gets its grant from the hourly run, once, and a lost refund reverses
// it: neither is a purchase Pro does not sell. A dry run says what it would do, and a month that is over is on file.
func TestComputeAppleLostNoticesAreReconciled(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		store := newTestComputeStoreEnv(t)
		apple, _ := newTestComputeAppleStore(store)
		previous := computeAppleStoreProcess
		computeAppleStoreProcess = func() *ComputeAppleStore { return apple }
		defer func() { computeAppleStoreProcess = previous }()
		setProCycleTestData(t, 10*model.Tib)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		networkId := store.network()
		model.Testing_CreateNetwork(store.ctx, networkId, "synthetic-compute-lost", server.NewId())
		start := server.NowUtc().Add(-3 * time.Hour).Truncate(time.Second)
		const transactionId = "9100000000000001"
		sold := (&testAppleTransaction{transactionId: transactionId, productId: testComputeMini, networkId: &networkId, purchase: start}).claims()
		env.add(t, "SUBSCRIBED", start, sold)
		over := (&testAppleTransaction{transactionId: "9100000000000002", productId: testComputeMini, networkId: &networkId, purchase: start.AddDate(0, -2, 0)}).claims()
		env.add(t, "DID_RENEW", start, over)

		// the run's events of the transaction, by action
		run := func(dryRun bool) map[string]int {
			t.Helper()
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, store.ctx),
				&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketApple}, DryRun: dryRun})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Errors, 0)
			actions := map[string]int{}
			for _, event := range model.GetPaymentReconciliationEvents(store.ctx, result.RunId) {
				if event.Evidence == transactionId {
					actions[event.Action] += 1
				}
			}
			return actions
		}
		connect.AssertEqual(t, run(true), map[string]int{model.PaymentReconcileActionWouldCredit: 1})
		if store.lot(sidecarmodel.ComputeMarketAppStore, transactionId) != nil {
			t.Fatal("a dry run credited a tier")
		}
		connect.AssertEqual(t, run(false), map[string]int{model.PaymentReconcileActionCredited: 1})
		lot := store.lot(sidecarmodel.ComputeMarketAppStore, transactionId)
		if lot == nil || lot.ReversedTime != nil {
			t.Fatalf("a tier whose notice was lost has the lot %+v", lot)
		}
		connect.AssertEqual(t, run(false), map[string]int{})
		connect.AssertEqual(t, model.IsProNetwork(store.ctx, networkId), true)
		if store.lot(sidecarmodel.ComputeMarketAppStore, "9100000000000002") != nil {
			t.Fatal("a month that is over was credited")
		}
		connect.AssertEqual(t, store.count(`SELECT count(*) FROM payment_reconciliation_event WHERE evidence = $1 AND action = 'credit_unfulfillable' AND NOT dry_run`, "9100000000000002"), int64(1))

		env.add(t, "REFUND", start.Add(time.Hour), testAppleRefunded(sold, start.Add(time.Hour)))
		connect.AssertEqual(t, run(true), map[string]int{model.PaymentReconcileActionWouldEnd: 1})
		connect.AssertEqual(t, run(false), map[string]int{model.PaymentReconcileActionEnded: 1})
		if lot := store.lot(sidecarmodel.ComputeMarketAppStore, transactionId); lot == nil || lot.ReversedTime == nil {
			t.Fatalf("a tier whose refund's notice was lost keeps the lot %+v", lot)
		}
		connect.AssertEqual(t, run(false), map[string]int{})
	})
}

// A compute tier's month sold and refunded with both notices lost is put on file as refunded by the hourly run, which
// ends nothing, so a report a device kept from before the refund credits nothing; the run then asks no more about it.
func TestComputeAppleLostRefundOfAMonthNeverCreditedIsOnFile(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		store := newTestComputeStoreEnv(t)
		apple, _ := newTestComputeAppleStore(store)
		previous := computeAppleStoreProcess
		computeAppleStoreProcess = func() *ComputeAppleStore { return apple }
		defer func() { computeAppleStoreProcess = previous }()
		setProCycleTestData(t, 10*model.Tib)
		defer disableAllReconcileStores(t)()
		env := newAppleHistoryTestEnv(t)
		networkId := store.network()
		model.Testing_CreateNetwork(store.ctx, networkId, "synthetic-compute-refunded", server.NewId())
		start := server.NowUtc().Add(-3 * time.Hour).Truncate(time.Second)
		const transactionId = "9100000000000004"
		sold := (&testAppleTransaction{transactionId: transactionId, productId: testComputeMini, networkId: &networkId, purchase: start}).claims()
		// no sale here: its notice would have the run ask for the transaction each time while the overlap covers it
		env.add(t, "REFUND", start.Add(time.Hour), testAppleRefunded(sold, start.Add(time.Hour)))
		onFile := func() bool {
			return model.TeamStorePaymentRefundedInConn(nil, store.ctx, model.SubscriptionMarketApple, transactionId)
		}
		run := func(dryRun bool) {
			t.Helper()
			result, err := RunPaymentReconciliationWithOptions(reconcileTestSession(t, store.ctx),
				&PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketApple}, DryRun: dryRun})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, []int{result.Errors, result.Credited, result.Ended}, []int{0, 0, 0})
			for _, event := range model.GetPaymentReconciliationEvents(store.ctx, result.RunId) {
				if event.Evidence == transactionId {
					t.Fatalf("a refund of a month never credited is the run's %s", event.Action)
				}
			}
		}
		run(true)
		connect.AssertEqual(t, onFile(), false)
		run(false)
		connect.AssertEqual(t, onFile(), true)
		reads := env.infoReadCount(transactionId)
		run(false)
		connect.AssertEqual(t, env.infoReadCount(transactionId), reads)
		result, err := apple.VerifyTransaction(store.ctx, sold, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Status, VerifyPurchaseStatusInvalid)
		if lot := store.lot(sidecarmodel.ComputeMarketAppStore, transactionId); lot != nil {
			t.Fatalf("a month refunded before anything credited it has the lot %+v", lot)
		}
	})
}
