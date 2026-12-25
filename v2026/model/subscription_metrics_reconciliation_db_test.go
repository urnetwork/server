package model

// Database-backed tests of the reconciliation's alarm actions in the
// subscriptions snapshot (subscriptionMetricsReconciliationQuery): a paid
// store object no live network could be credited for (credit_unfulfillable),
// counted once however many times it was recorded and only while its store's
// ledger has no credit for it, and the errors by row and by run. Before
// these, the snapshot read neither action, so nothing could alert on them.
// Needs the test database (server.DefaultTestEnv).

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Inserts one audit row at the given time, as the reconciler, the webhooks or
// a dry run write it.
func addSubscriptionMetricsTestReconciliationEvent(
	t testing.TB,
	ctx context.Context,
	store string,
	action string,
	evidence string,
	runId server.Id,
	dryRun bool,
	eventTime time.Time,
) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO payment_reconciliation_event
			 (event_id, run_id, store, action, evidence, dry_run, event_time)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			server.NewId(), runId, store, action, evidence, dryRun, eventTime,
		))
	})
}

// A paid store object no live network could be credited for counts once per
// store and window however many times it was recorded, in the windows of its
// latest record, and drops out once its store's own ledger credits it: a
// Stripe invoice (stripe_invoice), an App Store transaction
// (apple_subscription_transaction), a Google Play purchase token
// (transfer_balance). An x402 settlement and a gift checkout session have no
// such ledger and count while recorded. A dry run's record, one older than 30
// days, and another store's ledger holding the same id count nothing.
func TestLoadSubscriptionMetricsSnapshotCountsUnfulfillablePaymentsOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		record := func(store string, evidence string, dryRun bool, age time.Duration) {
			addSubscriptionMetricsTestReconciliationEvent(
				t, ctx, store, PaymentReconcileActionCreditUnfulfillable, evidence, server.NewId(), dryRun, now.Add(-age),
			)
		}

		// the Stripe leg records an unfulfillable invoice on every run that
		// lists it: five rows, the latest an hour ago
		for _, age := range []time.Duration{time.Hour, 2 * time.Hour, 26 * time.Hour, 50 * time.Hour, 74 * time.Hour} {
			record(SubscriptionMarketStripe, "in_synthetic_repeated", false, age)
		}
		record(SubscriptionMarketStripe, "in_synthetic_last_week", false, 3*24*time.Hour)
		record(SubscriptionMarketStripe, "in_synthetic_expired", false, 40*24*time.Hour)
		record(SubscriptionMarketStripe, "in_synthetic_dry_run", true, time.Hour)
		record(SubscriptionMarketStripe, "in_synthetic_credited_later", false, time.Hour)
		record(SubscriptionMarketStripe, "in_synthetic_credited_later", false, 30*time.Minute)
		// the App Store's ledger holds this id below; Stripe's does not
		record(SubscriptionMarketStripe, "synthetic-shared-id", false, time.Hour)
		record(SubscriptionMarketApple, "synthetic-apple-open", false, time.Hour)
		record(SubscriptionMarketApple, "synthetic-apple-open", false, 20*time.Hour)
		record(SubscriptionMarketApple, "synthetic-apple-credited-later", false, time.Hour)
		record(SubscriptionMarketGoogle, "synthetic-play-token-open", false, 2*time.Hour)
		record(SubscriptionMarketGoogle, "synthetic-play-token-credited-later", false, 2*time.Hour)
		record(SubscriptionMarketX402, "synthetic-x402-settlement", false, time.Hour)
		record(SubscriptionMarketGift, "synthetic-gift-session", false, time.Hour)
		record(SubscriptionMarketGift, "synthetic-gift-session", false, 3*time.Hour)

		networkId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO apple_subscription_transaction (transaction_id, notification_uuid, network_id, product_id)
				 VALUES ($1, $2, $3, 'synthetic.supporter.yearly')`,
				"synthetic-shared-id",
				server.NewId(),
				networkId,
			))
		})

		unfulfillable := func(stores map[string][3]int64) map[SubscriptionMetricsStoreActionWindow]int64 {
			counts := map[SubscriptionMetricsStoreActionWindow]int64{}
			for store, windows := range stores {
				for i, window := range SubscriptionMetricsWindows() {
					if 0 < windows[i] {
						counts[SubscriptionMetricsStoreActionWindow{Store: store, Action: PaymentReconcileActionCreditUnfulfillable, Window: window}] = windows[i]
					}
				}
			}
			return counts
		}

		snapshot := LoadSubscriptionMetricsSnapshot(ctx, now)
		// 24h, 7d, 30d
		connect.AssertEqual(t, snapshot.ReconciliationEvents, unfulfillable(map[string][3]int64{
			SubscriptionMarketStripe: {3, 4, 4},
			SubscriptionMarketApple:  {2, 2, 2},
			SubscriptionMarketGoogle: {2, 2, 2},
			SubscriptionMarketX402:   {1, 1, 1},
			SubscriptionMarketGift:   {1, 1, 1},
		}))
		connect.AssertEqual(t, snapshot.ReconciliationErrorRuns, map[SubscriptionMetricsStoreWindow]int64{})

		// each store's own credit path credits one of them
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO stripe_invoice (invoice_id, network_id) VALUES ($1, $2)`,
				"in_synthetic_credited_later",
				networkId,
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO apple_subscription_transaction (transaction_id, notification_uuid, network_id, product_id)
				 VALUES ($1, $2, $3, 'synthetic.supporter.yearly')`,
				"synthetic-apple-credited-later",
				server.NewId(),
				networkId,
			))
			AddTransferBalanceInTx(ctx, tx, &TransferBalance{
				NetworkId:     networkId,
				StartTime:     now.Add(-time.Hour),
				EndTime:       now.Add(30 * 24 * time.Hour),
				PurchaseToken: "synthetic-play-token-credited-later",
			})
		})

		snapshot = LoadSubscriptionMetricsSnapshot(ctx, now)
		connect.AssertEqual(t, snapshot.ReconciliationEvents, unfulfillable(map[string][3]int64{
			SubscriptionMarketStripe: {2, 3, 3},
			SubscriptionMarketApple:  {1, 1, 1},
			SubscriptionMarketGoogle: {1, 1, 1},
			SubscriptionMarketX402:   {1, 1, 1},
			SubscriptionMarketGift:   {1, 1, 1},
		}))
	})
}

// The errors count per store and window by row, and by the distinct runs that
// wrote them: one run that failed on five store objects is five rows and one
// run, a run that failed in two stores is a run of each, and a webhook's
// error is a run of its own. Dry runs and errors older than 30 days count
// nothing.
func TestLoadSubscriptionMetricsSnapshotCountsReconciliationErrorsByRowAndRun(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		errorRow := func(store string, evidence string, runId server.Id, dryRun bool, age time.Duration) {
			addSubscriptionMetricsTestReconciliationEvent(
				t, ctx, store, PaymentReconcileActionError, evidence, runId, dryRun, now.Add(-age),
			)
		}

		// one bad run of the Play leg: an error for each purchase it read
		badRunId := server.NewId()
		for i := range 5 {
			errorRow(SubscriptionMarketGoogle, fmt.Sprintf("synthetic-play-token-%d", i), badRunId, false, 3*time.Hour)
		}
		// two more failing runs, one of them in Stripe too
		bothRunId := server.NewId()
		errorRow(SubscriptionMarketGoogle, "", bothRunId, false, 2*time.Hour)
		errorRow(SubscriptionMarketStripe, "in_synthetic_error", bothRunId, false, 2*time.Hour)
		errorRow(SubscriptionMarketGoogle, "", server.NewId(), false, time.Hour)
		// a failing run last week
		errorRow(SubscriptionMarketGoogle, "", server.NewId(), false, 3*24*time.Hour)
		// the Monero leg two days ago, twice in one run
		moneroRunId := server.NewId()
		errorRow(SubscriptionMarketMonero, "", moneroRunId, false, 2*24*time.Hour)
		errorRow(SubscriptionMarketMonero, "synthetic-monero-receipt", moneroRunId, false, 2*24*time.Hour)
		// the x402 leg, and two gift webhook errors, each a run of its own
		errorRow(SubscriptionMarketX402, "synthetic-x402-settlement", server.NewId(), false, time.Hour)
		errorRow(SubscriptionMarketGift, "synthetic-gift-order-1", server.NewId(), false, time.Hour)
		errorRow(SubscriptionMarketGift, "synthetic-gift-order-2", server.NewId(), false, time.Hour)
		// a dry run's error, and one older than 30 days
		errorRow(SubscriptionMarketApple, "", server.NewId(), true, time.Hour)
		errorRow(SubscriptionMarketApple, "", server.NewId(), false, 31*24*time.Hour)

		snapshot := LoadSubscriptionMetricsSnapshot(ctx, now)

		// 24h, 7d, 30d: rows, then runs
		want := map[string][2][3]int64{
			SubscriptionMarketGoogle: {{7, 8, 8}, {3, 4, 4}},
			SubscriptionMarketStripe: {{1, 1, 1}, {1, 1, 1}},
			SubscriptionMarketMonero: {{0, 2, 2}, {0, 1, 1}},
			SubscriptionMarketX402:   {{1, 1, 1}, {1, 1, 1}},
			SubscriptionMarketGift:   {{2, 2, 2}, {2, 2, 2}},
		}
		wantRows := map[SubscriptionMetricsStoreActionWindow]int64{}
		wantRuns := map[SubscriptionMetricsStoreWindow]int64{}
		for store, counts := range want {
			for i, window := range SubscriptionMetricsWindows() {
				if 0 < counts[0][i] {
					wantRows[SubscriptionMetricsStoreActionWindow{Store: store, Action: PaymentReconcileActionError, Window: window}] = counts[0][i]
				}
				if 0 < counts[1][i] {
					wantRuns[SubscriptionMetricsStoreWindow{Store: store, Window: window}] = counts[1][i]
				}
			}
		}
		connect.AssertEqual(t, snapshot.ReconciliationEvents, wantRows)
		connect.AssertEqual(t, snapshot.ReconciliationErrorRuns, wantRuns)
	})
}
