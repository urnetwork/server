// Root-cause tests for ending a purchase whose window holds several open
// renewal rows. The renewal key is (network, type, end, start, market), so a
// window, the key without its end, holds one row per end. A Play purchase
// starts every row at the purchase's start: its credit in the credit's grace
// day, the credit before it, and a hold for each expiry Play moved while it
// retried a charge are open together. An App Store transaction's credit and
// its billing grace hold share the purchase time. The end moved every open
// row of the scope to now, two rows of one window collided on
// subscription_renewal_pkey, and the refund, revocation or expiry failed on
// every retry while the purchase stayed Pro. Now one row of each window ends
// at now, the window's other holds are removed, and its other paid rows keep
// their revenue and end a microsecond apart before it.
package model

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// One renewal row of a window, as a test seeds it and reads it back.
type endWindowTestRow struct {
	endTime     time.Time
	paidEndTime *time.Time
	netRevenue  NanoCents
}

// Seeds rows of one window of the network's purchase, each with a zero-byte
// Pro marker over its window, as the credit and hold paths write them. A Play
// row carries the purchase token, an App Store row the transaction id and no
// token.
func seedEndWindowTestRows(
	t testing.TB,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	purchaseToken string,
	transactionId string,
	startTime time.Time,
	rows []endWindowTestRow,
) {
	t.Helper()
	for _, row := range rows {
		err := AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   SubscriptionTypeSupporter,
			StartTime:          startTime,
			EndTime:            row.endTime,
			NetRevenue:         row.netRevenue,
			PurchaseToken:      purchaseToken,
			SubscriptionMarket: market,
			TransactionId:      transactionId,
			PaidEndTime:        row.paidEndTime,
		})
		if err != nil {
			t.Fatalf("seed renewal ending %s: %v", row.endTime, err)
		}
		AddTransferBalance(ctx, &TransferBalance{
			NetworkId:         networkId,
			StartTime:         startTime,
			EndTime:           row.endTime,
			SubsidyNetRevenue: row.netRevenue,
			PurchaseToken:     purchaseToken,
			Pro:               true,
		})
	}
}

// The rows of the network's window in the market, latest end first.
func endWindowTestRows(t testing.TB, ctx context.Context, networkId server.Id, market SubscriptionMarket, startTime time.Time) []endWindowTestRow {
	t.Helper()
	rows := []endWindowTestRow{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT end_time, paid_end_time, net_revenue_nano_cents
			FROM subscription_renewal
			WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND start_time = $4
			ORDER BY end_time DESC
			`,
			networkId,
			SubscriptionTypeSupporter,
			market,
			startTime,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var row endWindowTestRow
				server.Raise(result.Scan(&row.endTime, &row.paidEndTime, &row.netRevenue))
				rows = append(rows, row)
			}
		})
	})
	return rows
}

// The network's Pro balances in their window at `at`, a zero-byte marker
// among them.
func endWindowTestProBalanceCount(t testing.TB, ctx context.Context, networkId server.Id, at time.Time) (count int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT count(*)
			FROM transfer_balance
			WHERE network_id = $1 AND pro AND start_time <= $2 AND $2 < end_time
			`,
			networkId,
			at,
		).Scan(&count))
	})
	return
}

// Runs an end, catching what it raises: the key violation raised out of the
// end's transaction.
func endWindowTestCatch(end func() (bool, error)) (ended bool, err error) {
	server.HandleError(func() {
		ended, err = end()
	}, func(caught error) {
		err = caught
	})
	return
}

func endWindowTestRowsString(rows []endWindowTestRow) string {
	text := ""
	for _, row := range rows {
		paidEnd := "none"
		if row.paidEndTime != nil {
			paidEnd = row.paidEndTime.UTC().Format(time.RFC3339Nano)
		}
		text += fmt.Sprintf("[end %s paid end %s revenue %d]", row.endTime.UTC().Format(time.RFC3339Nano), paidEnd, row.netRevenue)
	}
	return text
}

// A Play purchase's window with several open rows ends: exactly one row at
// now, the other holds removed, the other paid rows kept with their revenue a
// microsecond apart before it, every marker ended, Pro gone, and a second
// delivery ends nothing. A row of the window that already ended, and another
// purchase of the network, are left as they are. Before the fix each end
// failed on subscription_renewal_pkey and left every row open.
func TestEndReconciledEntitlementEndsOneRowOfEachPlayWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		startTime := now.Add(-40 * 24 * time.Hour)
		day := 24 * time.Hour
		paidEnd := func(offset time.Duration) *time.Time {
			paidEndTime := now.Add(offset)
			return &paidEndTime
		}
		revenue := UsdToNanoCents(3.5)
		// a credit whose window ended before, and stays as it is
		closed := endWindowTestRow{endTime: now.Add(-9 * day), paidEndTime: paidEnd(-10 * day), netRevenue: revenue}

		cases := []struct {
			name string
			rows []endWindowTestRow
			// the window's rows after the end, latest first
			want []endWindowTestRow
		}{
			{
				name: "credit-grace-day-and-holds",
				rows: []endWindowTestRow{
					// the credit in its grace day, and two moved expiries' holds
					{endTime: now.Add(20 * time.Hour), paidEndTime: paidEnd(-4 * time.Hour), netRevenue: revenue},
					{endTime: now.Add(2*day + time.Second)},
					{endTime: now.Add(3*day + 2*time.Second)},
					closed,
				},
				want: []endWindowTestRow{
					{endTime: now, paidEndTime: paidEnd(-4 * time.Hour), netRevenue: revenue},
					closed,
				},
			},
			{
				name: "holds",
				rows: []endWindowTestRow{
					{endTime: now.Add(day)},
					{endTime: now.Add(2 * day)},
					{endTime: now.Add(3 * day)},
				},
				want: []endWindowTestRow{
					{endTime: now},
				},
			},
			{
				name: "credits-and-hold",
				rows: []endWindowTestRow{
					// the credit before, in its grace day; the charge after it;
					// a hold from before the charge
					{endTime: now.Add(10 * time.Hour), paidEndTime: paidEnd(-14 * time.Hour), netRevenue: revenue},
					{endTime: now.Add(30 * day), paidEndTime: paidEnd(29 * day), netRevenue: 2 * revenue},
					{endTime: now.Add(2 * day)},
				},
				want: []endWindowTestRow{
					{endTime: now, paidEndTime: paidEnd(29 * day), netRevenue: 2 * revenue},
					{endTime: now.Add(-time.Microsecond), paidEndTime: paidEnd(-14 * time.Hour), netRevenue: revenue},
				},
			},
		}
		for _, c := range cases {
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, "synthetic-endwindow-"+c.name, server.NewId())
			purchaseToken := "synthetic-endwindow-" + c.name
			seedEndWindowTestRows(t, ctx, networkId, SubscriptionMarketGoogle, purchaseToken, "", startTime, c.rows)
			// another purchase of the network, which the end leaves open
			otherStartTime := now.Add(-5 * day)
			otherPurchaseToken := purchaseToken + "-other"
			seedEndWindowTestRows(t, ctx, networkId, SubscriptionMarketGoogle, otherPurchaseToken, "", otherStartTime, []endWindowTestRow{
				{endTime: now.Add(26 * day), paidEndTime: paidEnd(25 * day), netRevenue: revenue},
			})

			ended, err := endWindowTestCatch(func() (bool, error) {
				return EndReconciledEntitlementForNetworkPurchaseToken(ctx, networkId, SubscriptionMarketGoogle, purchaseToken, now)
			})
			if err != nil || !ended {
				t.Fatalf("%s: end = %t, %v, want the purchase ended", c.name, ended, err)
			}
			rows := endWindowTestRows(t, ctx, networkId, SubscriptionMarketGoogle, startTime)
			if len(rows) != len(c.want) {
				t.Fatalf("%s: window rows %s, want %s", c.name, endWindowTestRowsString(rows), endWindowTestRowsString(c.want))
			}
			for i, row := range rows {
				want := c.want[i]
				samePaidEnd := (row.paidEndTime == nil) == (want.paidEndTime == nil) &&
					(row.paidEndTime == nil || row.paidEndTime.Equal(*want.paidEndTime))
				if !row.endTime.Equal(want.endTime) || !samePaidEnd || row.netRevenue != want.netRevenue {
					t.Fatalf("%s: window rows %s, want %s", c.name, endWindowTestRowsString(rows), endWindowTestRowsString(c.want))
				}
			}
			// the other purchase keeps its row and its marker, and with it Pro
			if otherRows := endWindowTestRows(t, ctx, networkId, SubscriptionMarketGoogle, otherStartTime); len(otherRows) != 1 || !otherRows[0].endTime.Equal(now.Add(26*day)) {
				t.Fatalf("%s: the other purchase's rows %s, want its credit open", c.name, endWindowTestRowsString(otherRows))
			}
			if count := endWindowTestProBalanceCount(t, ctx, networkId, now.Add(time.Second)); count != 1 {
				t.Fatalf("%s: %d Pro balances after the end, want the other purchase's marker", c.name, count)
			}

			// a second delivery finds nothing open
			ended, err = endWindowTestCatch(func() (bool, error) {
				return EndReconciledEntitlementForNetworkPurchaseToken(ctx, networkId, SubscriptionMarketGoogle, purchaseToken, now.Add(time.Minute))
			})
			if err != nil || ended {
				t.Fatalf("%s: the second end = %t, %v, want nothing ended", c.name, ended, err)
			}
			if again := endWindowTestRows(t, ctx, networkId, SubscriptionMarketGoogle, startTime); endWindowTestRowsString(again) != endWindowTestRowsString(rows) {
				t.Fatalf("%s: the second end changed the window: %s, was %s", c.name, endWindowTestRowsString(again), endWindowTestRowsString(rows))
			}
		}
	})
}

// An App Store transaction's credit in its grace day and its billing grace
// hold share the purchase time, so a refund of the transaction in that day
// moved both to now. The refund now ends the credit at now with its revenue,
// removes the hold, and ends Pro. Before the fix it failed on
// subscription_renewal_pkey.
func TestEndReconciledEntitlementEndsAnAppStoreCreditAndItsGraceHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "synthetic-endwindow-apple", server.NewId())
		transactionId := "synthetic-endwindow-apple-" + server.NewId().String()
		purchaseTime := now.Add(-30 * 24 * time.Hour)
		expiresTime := now.Add(-2 * time.Hour)
		revenue := UsdToNanoCents(3.5)
		seedEndWindowTestRows(t, ctx, networkId, SubscriptionMarketApple, "", transactionId, purchaseTime, []endWindowTestRow{
			// the credit, open through its grace day
			{endTime: expiresTime.Add(24 * time.Hour), paidEndTime: &expiresTime, netRevenue: revenue},
			// the billing grace hold
			{endTime: now.Add(14 * 24 * time.Hour)},
		})
		if !IsProNetwork(ctx, networkId) {
			t.Fatal("the credit and the hold must read as Pro before the refund")
		}

		endedNetworkIds := []server.Id{}
		_, err := endWindowTestCatch(func() (bool, error) {
			endedNetworkIds = EndReconciledEntitlementForTransactions(ctx, SubscriptionMarketApple, []string{transactionId}, now)
			return 0 < len(endedNetworkIds), nil
		})
		if err != nil || len(endedNetworkIds) != 1 || endedNetworkIds[0] != networkId {
			t.Fatalf("the refund ended %v, %v, want the network", endedNetworkIds, err)
		}
		rows := endWindowTestRows(t, ctx, networkId, SubscriptionMarketApple, purchaseTime)
		if len(rows) != 1 || !rows[0].endTime.Equal(now) || rows[0].netRevenue != revenue || rows[0].paidEndTime == nil || !rows[0].paidEndTime.Equal(expiresTime) {
			t.Fatalf("window rows %s, want the credit ended at now with its revenue", endWindowTestRowsString(rows))
		}
		if count := endWindowTestProBalanceCount(t, ctx, networkId, now.Add(time.Second)); count != 0 {
			t.Fatalf("%d Pro balances after the refund, want none", count)
		}
		if IsProNetwork(ctx, networkId) {
			t.Fatal("the refund left the network Pro")
		}
	})
}
