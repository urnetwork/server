// Root-cause tests for the open renewal rows of one window. Play moves a
// purchase's expiry again and again while it retries a charge, in its grace
// period and while a renewal's charge is pending, and each poll wrote a new
// hold row for the moved expiry. Every row of a Play purchase starts at the
// purchase's start, and the renewal key is (network, type, end, start,
// market), so the window collected open rows that differ only by their end:
// the holds, and the credit in its grace day. An App Store transaction's
// credit and its billing grace hold share the purchase time the same way.
// Ending the purchase moved every open row to now, which the key refuses
// (subscription_renewal_pkey): Google's revocation got a 500 on every
// redelivery, the terminal poll was retried without end, and the network
// stayed Pro. A poll now moves the open hold's end, and the end closes one row
// of each window, removes the window's other holds, and keeps the other paid
// rows a microsecond apart before it.
package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Runs a call, catching what it raises: the key violation raised out of an
// end's transaction.
func playHoldRowsCatch(run func() error) (err error) {
	server.HandleError(func() {
		err = run()
	}, func(caught error) {
		err = caught
	})
	return
}

// The ends of the network's Play purchase's holds open now, latest first: rows
// with no revenue and no paid end.
func playHoldRowsOpenHolds(t testing.TB, ctx context.Context, networkId server.Id, purchaseToken string) []time.Time {
	t.Helper()
	endTimes := []time.Time{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT end_time
			FROM subscription_renewal
			WHERE network_id = $1
			  AND market = $2
			  AND purchase_token = $3
			  AND net_revenue_nano_cents = 0
			  AND paid_end_time IS NULL
			  AND $4 < end_time
			ORDER BY end_time DESC
			`,
			networkId,
			model.SubscriptionMarketGoogle,
			purchaseToken,
			server.NowUtc(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var endTime time.Time
				server.Raise(result.Scan(&endTime))
				endTimes = append(endTimes, endTime)
			}
		})
	})
	return endTimes
}

// The ends of the purchase's hold markers open now, latest first: zero-byte
// Pro balances with no revenue.
func playHoldRowsOpenMarkers(t testing.TB, ctx context.Context, networkId server.Id, purchaseToken string) []time.Time {
	t.Helper()
	endTimes := []time.Time{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT end_time
			FROM transfer_balance
			WHERE network_id = $1
			  AND purchase_token = $2
			  AND pro
			  AND start_balance_byte_count = 0
			  AND subsidy_net_revenue_nano_cents = 0
			  AND $3 < end_time
			ORDER BY end_time DESC
			`,
			networkId,
			purchaseToken,
			server.NowUtc(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var endTime time.Time
				server.Raise(result.Scan(&endTime))
				endTimes = append(endTimes, endTime)
			}
		})
	})
	return endTimes
}

// One renewal row of a Play purchase's window.
type playHoldRowsRow struct {
	endTime     time.Time
	paidEndTime *time.Time
	netRevenue  model.NanoCents
}

// The rows of the purchase's window, latest end first.
func playHoldRowsWindow(t testing.TB, ctx context.Context, networkId server.Id, purchaseToken string, startTime time.Time) []playHoldRowsRow {
	t.Helper()
	rows := []playHoldRowsRow{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT end_time, paid_end_time, net_revenue_nano_cents
			FROM subscription_renewal
			WHERE network_id = $1
			  AND market = $2
			  AND purchase_token = $3
			  AND start_time = $4
			ORDER BY end_time DESC
			`,
			networkId,
			model.SubscriptionMarketGoogle,
			purchaseToken,
			startTime,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var row playHoldRowsRow
				server.Raise(result.Scan(&row.endTime, &row.paidEndTime, &row.netRevenue))
				rows = append(rows, row)
			}
		})
	})
	return rows
}

func playHoldRowsString(rows []playHoldRowsRow) string {
	text := ""
	for _, row := range rows {
		text += fmt.Sprintf("[end %s revenue %d paid end %v]", row.endTime.UTC().Format(time.RFC3339Nano), row.netRevenue, row.paidEndTime)
	}
	return text
}

// Seeds a Play purchase as the code before the fix left it: the credit in its
// grace day, and two holds of moved expiries, each row with its zero-byte Pro
// marker. Returns the credit's revenue.
func seedPlayHoldRowsBeforeTheFix(
	t testing.TB,
	ctx context.Context,
	networkId server.Id,
	purchaseToken string,
	startTime time.Time,
	now time.Time,
) model.NanoCents {
	t.Helper()
	paidEndTime := now.Add(-4 * time.Hour)
	revenue := model.UsdToNanoCents(3.5)
	rows := []playHoldRowsRow{
		{endTime: paidEndTime.Add(SubscriptionGracePeriod), paidEndTime: &paidEndTime, netRevenue: revenue},
		{endTime: now.Add(2*24*time.Hour + time.Second)},
		{endTime: now.Add(3*24*time.Hour + 2*time.Second)},
	}
	for _, row := range rows {
		err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          startTime,
			EndTime:            row.endTime,
			NetRevenue:         row.netRevenue,
			PurchaseToken:      purchaseToken,
			SubscriptionMarket: model.SubscriptionMarketGoogle,
			PaidEndTime:        row.paidEndTime,
		})
		if err != nil {
			t.Fatalf("seed the renewal ending %s: %v", row.endTime, err)
		}
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId:         networkId,
			StartTime:         startTime,
			EndTime:           row.endTime,
			SubsidyNetRevenue: row.netRevenue,
			PurchaseToken:     purchaseToken,
			Pro:               true,
		})
	}
	if count := countActivePlayRenewals(t, ctx, networkId, purchaseToken); count != 3 {
		t.Fatalf("seeded %d open rows, want the credit and two holds", count)
	}
	return revenue
}

// After an end, the purchase's window holds only the credit, ended, with its
// revenue: the holds are gone, and nothing of the purchase is open or Pro.
func assertPlayHoldRowsEnded(t testing.TB, ctx context.Context, networkId server.Id, purchaseToken string, startTime time.Time, revenue model.NanoCents) {
	t.Helper()
	if model.IsProNetwork(ctx, networkId) {
		t.Fatal("the ended purchase left the network Pro")
	}
	if count := countActivePlayRenewals(t, ctx, networkId, purchaseToken); count != 0 {
		t.Fatalf("%d renewals open after the end, want none", count)
	}
	if count := countActivePlayBalances(t, ctx, networkId, purchaseToken, true); count != 0 {
		t.Fatalf("%d Pro balances in their window after the end, want none", count)
	}
	rows := playHoldRowsWindow(t, ctx, networkId, purchaseToken, startTime)
	if len(rows) != 1 || rows[0].netRevenue != revenue || rows[0].paidEndTime == nil || server.NowUtc().Before(rows[0].endTime) {
		t.Fatalf("the window's rows %s, want the credit ended with its revenue %d", playHoldRowsString(rows), revenue)
	}
}

// Play's grace period, with the expiry Play moves out twice: the purchase
// keeps one open hold row and one marker, through the latest expiry and its
// grace day. The same expiry again, and an earlier one, change nothing. Before
// the fix each moved expiry added a hold row and a marker.
func TestPlayGracePollsKeepOneOpenHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		fixture := newPlayGraceFixture(t, "graceholdmoves")
		ctx := fixture.ctx
		subscription := fixture.env.subscriptions[fixture.token]
		poll := func(expiryTime time.Time) *PlaySubscriptionRenewalResult {
			t.Helper()
			subscription.LineItems[0].ExpiryTime = expiryTime.UTC().Format(time.RFC3339)
			result, err := PlaySubscriptionRenewal(fixture.args(), fixture.clientSession)
			if err != nil || !result.InGrace {
				t.Fatalf("the grace poll through %s = %+v, %v", expiryTime, result, err)
			}
			return result
		}
		assertOneHold := func(expiryTime time.Time) {
			t.Helper()
			endTime := expiryTime.Add(SubscriptionGracePeriod)
			if holds := playHoldRowsOpenHolds(t, ctx, fixture.networkId, fixture.token); len(holds) != 1 || !holds[0].Equal(endTime) {
				t.Fatalf("open holds %v, want one through %s", holds, endTime)
			}
			if markers := playHoldRowsOpenMarkers(t, ctx, fixture.networkId, fixture.token); len(markers) != 1 || !markers[0].Equal(endTime) {
				t.Fatalf("hold markers %v, want one through %s", markers, endTime)
			}
			if !model.IsProNetwork(ctx, fixture.networkId) {
				t.Fatal("Pro did not hold through Play's grace period")
			}
		}

		if result := poll(fixture.graceEnd); !result.GraceHeld {
			t.Fatalf("the grace period was not held: %+v", result)
		}
		assertOneHold(fixture.graceEnd)

		moved := fixture.graceEnd.Add(24 * time.Hour)
		for _, expiryTime := range []time.Time{moved, moved.Add(24 * time.Hour)} {
			if result := poll(expiryTime); !result.GraceHeld {
				t.Fatalf("the moved expiry %s was not held: %+v", expiryTime, result)
			}
			assertOneHold(expiryTime)
		}

		for _, expiryTime := range []time.Time{moved.Add(24 * time.Hour), fixture.graceEnd} {
			if result := poll(expiryTime); result.GraceHeld {
				t.Fatalf("the poll through %s held again: %+v", expiryTime, result)
			}
			assertOneHold(moved.Add(24 * time.Hour))
		}
	})
}

// Google revokes a purchase whose grace period Play moved out: the revocation
// ends Pro, and Google's redelivery of the notice finds nothing left to end
// and records no second event. Before the fix the two grace holds collided on
// the renewal key and the route answered 500 on every delivery.
func TestPlayRevokeAfterGracePollsEndsPro(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		fixture := newPlayGraceFixture(t, "gracerevokes")
		ctx := fixture.ctx
		subscription := fixture.env.subscriptions[fixture.token]
		for _, expiryTime := range []time.Time{fixture.graceEnd, fixture.graceEnd.Add(24 * time.Hour)} {
			subscription.LineItems[0].ExpiryTime = expiryTime.UTC().Format(time.RFC3339)
			if _, err := PlaySubscriptionRenewal(fixture.args(), fixture.clientSession); err != nil {
				t.Fatalf("the grace poll through %s: %v", expiryTime, err)
			}
		}
		if !model.IsProNetwork(ctx, fixture.networkId) {
			t.Fatal("Pro did not hold through Play's grace period")
		}

		// Google revokes: the store reports the subscription expired and
		// delivers the notice, then delivers it again
		subscription.SubscriptionState = "SUBSCRIPTION_STATE_EXPIRED"
		revoke := playWebhookArgsWithType(t, fixture.env, playTerminalTestSubscriptionId, fixture.token, playRtdnNotificationTypeRevoked)
		for delivery := 1; delivery <= 2; delivery += 1 {
			err := playHoldRowsCatch(func() error {
				_, err := PlayWebhook(revoke, fixture.clientSession)
				return err
			})
			if err != nil {
				t.Fatalf("delivery %d of the revocation: %v", delivery, err)
			}
			if model.IsProNetwork(ctx, fixture.networkId) {
				t.Fatalf("delivery %d of the revocation left the network Pro", delivery)
			}
			if count := countActivePlayRenewals(t, ctx, fixture.networkId, fixture.token); count != 0 {
				t.Fatalf("delivery %d of the revocation left %d renewals open", delivery, count)
			}
			if count := countActivePlayBalances(t, ctx, fixture.networkId, fixture.token, true); count != 0 {
				t.Fatalf("delivery %d of the revocation left %d Pro balances", delivery, count)
			}
			if count := countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketGoogle, model.PaymentReconcileActionRevoked, fixture.token); count != 1 {
				t.Fatalf("delivery %d of the revocation: %d revoked events, want one", delivery, count)
			}
		}
	})
}

// UR Pro: the first month is credited, and Play moves the expiry out a day
// and a second, then a day more, while the renewal's charge is pending. The
// purchase keeps one hold, through the last moved expiry. Then Play gives up
// and the purchase expires: the poll ends it, the credit keeps its revenue,
// and the network is no longer Pro. Before the fix each moved day added a hold
// row, and the expiry's end collided on the renewal key.
func TestPlayPendingChargePollsKeepOneOpenHoldAndTheExpiryEndsIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		env := newPlayPollTestEnv(t)
		clientSession := session.Testing_CreateClientSession(ctx, nil)

		networkId := newPlayPollTestNetwork(ctx, "pendingholds")
		token := "synthetic-pending-holds"
		startTime := server.NowUtc().Add(-6 * 24 * time.Hour).Truncate(time.Second)
		expiry := startTime.AddDate(0, 1, 0)
		subscription := playTestSubscription(networkId, playPollTestProProductId, startTime, expiry)
		subscription.AcknowledgementState = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
		subscription.LineItems[0].LatestSuccessfulOrderId = "GPA.3300-0000-0000-00005"
		env.subscriptions[token] = subscription
		args := &PlaySubscriptionRenewalArgs{
			NetworkId:      networkId,
			PackageName:    env.packageName,
			SubscriptionId: playPollTestProProductId,
			PurchaseToken:  token,
		}
		poll := func(expiryTime time.Time) *PlaySubscriptionRenewalResult {
			t.Helper()
			subscription.LineItems[0].ExpiryTime = expiryTime.UTC().Format(time.RFC3339)
			result, err := PlaySubscriptionRenewal(args, clientSession)
			if err != nil {
				t.Fatalf("the poll through %s: %v", expiryTime, err)
			}
			return result
		}

		if result := poll(expiry); !result.Renewed {
			t.Fatalf("the first month was not credited: %+v", result)
		}
		moved := expiry.Add(24*time.Hour + time.Second)
		for _, expiryTime := range []time.Time{moved, moved.Add(24 * time.Hour)} {
			if result := poll(expiryTime); result.Renewed || !playPollChargePending(t, result) {
				t.Fatalf("the moved expiry %s = %+v, want a pending charge", expiryTime, result)
			}
		}
		endTime := moved.Add(24*time.Hour + SubscriptionGracePeriod)
		if holds := playHoldRowsOpenHolds(t, ctx, networkId, token); len(holds) != 1 || !holds[0].Equal(endTime) {
			t.Fatalf("open holds %v, want one through %s", holds, endTime)
		}
		if markers := playHoldRowsOpenMarkers(t, ctx, networkId, token); len(markers) != 1 || !markers[0].Equal(endTime) {
			t.Fatalf("hold markers %v, want one through %s", markers, endTime)
		}
		if paid, holds := countPlayRenewalRows(t, ctx, networkId, token); paid != 1 || holds != 1 {
			t.Fatalf("%d paid renewal rows and %d holds, want the first month's and one hold", paid, holds)
		}

		// Play gives up on the charge: the purchase expires
		subscription.SubscriptionState = "SUBSCRIPTION_STATE_EXPIRED"
		var result *PlaySubscriptionRenewalResult
		err := playHoldRowsCatch(func() error {
			var err error
			result, err = PlaySubscriptionRenewal(args, clientSession)
			return err
		})
		if err != nil || !result.Terminal || !result.EntitlementEnded {
			t.Fatalf("the expiry's poll = %+v, %v, want the purchase ended", result, err)
		}
		_, revenue := playHoldRowsPaidRevenue(t, ctx, networkId, token)
		assertPlayHoldRowsEnded(t, ctx, networkId, token, startTime, revenue)
	})
}

// The purchase's paid rows and their revenue.
func playHoldRowsPaidRevenue(t testing.TB, ctx context.Context, networkId server.Id, purchaseToken string) (count int, revenue model.NanoCents) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT count(*), COALESCE(sum(net_revenue_nano_cents), 0)
			FROM subscription_renewal
			WHERE network_id = $1 AND market = $2 AND purchase_token = $3 AND 0 < net_revenue_nano_cents
			`,
			networkId,
			model.SubscriptionMarketGoogle,
			purchaseToken,
		).Scan(&count, &revenue))
	})
	return
}

// A purchase the code before the fix left with three open rows in its window
// (the credit in its grace day and two holds) is revoked: Google's notice, as
// it retries it, ends the purchase once, keeps the credit with its revenue,
// removes the holds, and ends Pro; the redelivery ends nothing and records no
// second event. Before the fix every delivery answered 500.
func TestPlayRevokeEndsAPurchaseLeftWithSeveralOpenRows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayWebhookTestEnv(t, map[string]*Sku{
			playTerminalTestSubscriptionId: {
				FeeFraction:    0.3,
				PriceAmountUsd: 5,
				Supporter:      true,
			},
		})
		clientSession := session.Testing_CreateClientSession(ctx, nil)
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-revoke-rows", server.NewId())
		token := "synthetic-revoke-rows"
		now := server.NowUtc().Truncate(time.Second)
		startTime := now.Add(-40 * 24 * time.Hour)
		revenue := seedPlayHoldRowsBeforeTheFix(t, ctx, networkId, token, startTime, now)
		if !model.IsProNetwork(ctx, networkId) {
			t.Fatal("the seeded purchase must read as Pro")
		}

		subscription := playTestSubscription(networkId, playTerminalTestSubscriptionId, startTime, now.Add(2*24*time.Hour))
		subscription.SubscriptionState = "SUBSCRIPTION_STATE_EXPIRED"
		env.subscriptions[token] = subscription
		revoke := playWebhookArgsWithType(t, env, playTerminalTestSubscriptionId, token, playRtdnNotificationTypeRevoked)
		for delivery := 1; delivery <= 2; delivery += 1 {
			err := playHoldRowsCatch(func() error {
				_, err := PlayWebhook(revoke, clientSession)
				return err
			})
			if err != nil {
				t.Fatalf("delivery %d of the revocation: %v", delivery, err)
			}
			assertPlayHoldRowsEnded(t, ctx, networkId, token, startTime, revenue)
			if count := countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketGoogle, model.PaymentReconcileActionRevoked, token); count != 1 {
				t.Fatalf("delivery %d of the revocation: %d revoked events, want one", delivery, count)
			}
		}
	})
}

// The scheduled poll of a purchase the code before the fix left with three
// open rows in its window, which Play reports expired: the poll ends the
// purchase and finishes. Before the fix the end failed on the renewal key and
// the task was retried without end.
func TestPlayTerminalPollEndsAPurchaseLeftWithSeveralOpenRows(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newPlayPollTestEnv(t)
		clientSession := session.Testing_CreateClientSession(ctx, nil)
		worker := newPlayPollTestWorker(ctx)
		defer worker.Close()

		networkId := newPlayPollTestNetwork(ctx, "terminal-rows")
		token := "synthetic-terminal-rows"
		now := server.NowUtc().Truncate(time.Second)
		startTime := now.Add(-40 * 24 * time.Hour)
		revenue := seedPlayHoldRowsBeforeTheFix(t, ctx, networkId, token, startTime, now)

		subscription := playTestSubscription(networkId, playPollTestProProductId, startTime, now.Add(2*24*time.Hour))
		subscription.SubscriptionState = "SUBSCRIPTION_STATE_EXPIRED"
		subscription.AcknowledgementState = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
		env.subscriptions[token] = subscription
		server.Tx(ctx, func(tx server.PgTx) {
			SchedulePlaySubscriptionRenewal(clientSession, tx, playPollTestArgs(networkId, env.packageName, playPollTestProProductId, token))
		})
		result := evalPlayPollTestRenewal(t, ctx, worker, token)
		if !result.Terminal || !result.EntitlementEnded {
			t.Fatalf("the poll = %+v, want the purchase ended", result)
		}
		assertPlayHoldRowsEnded(t, ctx, networkId, token, startTime, revenue)
		if count, _ := countScheduledPlayRenewals(t, ctx, token); count != 0 {
			t.Fatalf("%d polls scheduled after the end, want none", count)
		}
	})
}

// The App Store: a renewal's charge fails two hours after the paid window, so
// the transaction's credit is open through its grace day beside its billing
// grace hold, both from the purchase time. A refund in that day ends the
// purchase: the credit ends with its revenue, the hold is gone, and the
// network is no longer Pro. Before the fix the refund failed on the renewal
// key.
func TestAppleRefundInTheCreditsGraceDayEndsTheGraceHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-applegracedayrefund", server.NewId())
		now := server.NowUtc().Truncate(time.Millisecond)
		fixture := &appleGraceFixture{
			ctx:           ctx,
			networkId:     networkId,
			transactionId: "synthetic-grace-day-" + server.NewId().String(),
			purchaseTime:  now.Add(-30 * 24 * time.Hour),
			expiresTime:   now.Add(-2 * time.Hour),
			graceExpires:  now.Add(14 * 24 * time.Hour),
		}
		appleTestCredit(t, ctx, networkId, fixture.transactionId, appleGraceTestProductId, fixture.purchaseTime, fixture.expiresTime)
		fixture.process(t, fixture.graceNotification(t, fixture.graceExpires))
		if count, _ := fixture.openRenewals(); count != 2 {
			t.Fatalf("%d open renewals, want the credit in its grace day and the hold", count)
		}

		refund := appleRevocationNotification("REFUND", server.NewId().String(), networkId, fixture.transactionId)
		err := playHoldRowsCatch(func() error {
			_, err := ProcessAppleNotification(ctx, refund, []string{appleGraceTestProductId})
			return err
		})
		if err != nil {
			t.Fatalf("the refund: %v", err)
		}
		if model.IsProNetwork(ctx, networkId) {
			t.Fatal("the refund left the network Pro")
		}
		if count, _ := fixture.openRenewals(); count != 0 {
			t.Fatalf("%d renewals open after the refund, want none", count)
		}
		count, revenue := 0, model.NanoCents(0)
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
				SELECT count(*), COALESCE(sum(net_revenue_nano_cents), 0)
				FROM subscription_renewal
				WHERE network_id = $1 AND market = $2 AND transaction_id = $3
				`,
				networkId,
				model.SubscriptionMarketApple,
				fixture.transactionId,
			).Scan(&count, &revenue))
		})
		if count != 1 || revenue <= 0 {
			t.Fatalf("%d rows of the transaction with revenue %d, want the credit with its revenue", count, revenue)
		}
	})
}
