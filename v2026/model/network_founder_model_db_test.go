package model

// Database tests of Pro (Founder) (server network_founder_schema.go,
// network_founder_model.go): who the cutoff makes a Founder, a trial's
// conversion, a lapse, and the hosted proxy caps. Need the test database and
// redis (server.DefaultTestEnv). Every network here is synthetic.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A supporter renewal row as the credit paths write it. paidEndTime nil is a
// billing grace hold or a row from before paid_end_time.
type testFounderRenewal struct {
	networkId     server.Id
	market        string
	startTime     time.Time
	endTime       time.Time
	paidEndTime   *time.Time
	netRevenue    NanoCents
	purchaseToken string
	transactionId string
}

func testFounderAddRenewal(ctx context.Context, renewal testFounderRenewal) {
	if renewal.transactionId == "" {
		renewal.transactionId = "synthetic-" + server.NewId().String()
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO subscription_renewal (
					network_id,
					subscription_type,
					start_time,
					end_time,
					net_revenue_nano_cents,
					purchase_token,
					market,
					transaction_id,
					paid_end_time
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			`,
			renewal.networkId,
			SubscriptionTypeSupporter,
			renewal.startTime,
			renewal.endTime,
			renewal.netRevenue,
			renewal.purchaseToken,
			renewal.market,
			renewal.transactionId,
			renewal.paidEndTime,
		))
	})
}

// An App Store ledger row for a transaction, with its price.
func testFounderAddAppleTransaction(ctx context.Context, networkId server.Id, transactionId string, priceMilliunits int64) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO apple_subscription_transaction (
					transaction_id,
					notification_uuid,
					network_id,
					product_id,
					price_milliunits,
					currency
				)
				VALUES ($1, $2, $3, 'supporter_yearly', $4, 'USD')
			`,
			transactionId,
			server.NewId(),
			networkId,
			priceMilliunits,
		))
	})
}

func testFounderAddProBalance(ctx context.Context, networkId server.Id, startTime time.Time, endTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(AddProTransferBalanceInTx(tx, ctx, networkId, ByteCount(1024*1024), startTime, endTime))
	})
}

// Runs the cutoff's fill as the migration does, but at the test's own cutoff
// (its renewals sit around the test's clock) and without the guard, which has
// its own test.
func testFounderRunCutoff(ctx context.Context, cutoffTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, server.Testing_NetworkFounderCutoffFillSqlAt(cutoffTime)))
	})
}

func testFounderInsertRow(ctx context.Context, networkId server.Id, state string, proxyLimit int, cutoffTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_founder (network_id, state, basis, proxy_limit, cutoff_time)
				VALUES ($1, $2, $3, $4, $5)
			`,
			networkId,
			state,
			NetworkFounderBasisPaid,
			proxyLimit,
			cutoffTime,
		))
	})
}

func testFounderSetState(ctx context.Context, networkId server.Id, state string) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_founder SET state = $2 WHERE network_id = $1`, networkId, state))
	})
}

func timePointer(t time.Time) *time.Time {
	return &t
}

// A network of its own name and a session on it, so a test makes several.
func testFounderProxyNetwork(ctx context.Context) (networkId server.Id, userSession *session.ClientSession) {
	networkId = server.NewId()
	userId := server.NewId()
	Testing_CreateNetwork(ctx, networkId, "synthetic-founder-proxy-"+networkId.String()[24:], userId)
	userSession = session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId: networkId,
		UserId:    userId,
	})
	return
}

// The cutoff makes every network that paid for Pro in the 30 days before it
// an active Founder: a Stripe invoice that charged (paying now, its renewal in
// flight, or in its payment grace), an App Store transaction with a price
// (also one that ended 10 days ago), a Play window that charged, and a crypto
// year. A free trial on Stripe ($0 invoice), the App Store (a free
// transaction that records revenue) and Play (a 14-day window that records
// revenue) is a pending trial, also one whose free period ended 20 days ago
// without a payment. A network paying and in a trial is a Founder. Not
// Founders: a paid period that ended 31 days ago, a trial that ended 40 days
// ago, a Stripe trial only the reconcile credited before the card check (no
// card, it can never convert), a refunded invoice, a Play billing hold, an
// App Store sandbox purchase, a manual comp, a redeemed gift year, and a Pro
// grant with no renewal. Before the cutoff there was no Founder at all.
func TestNetworkFounderCutoffMakesPayingNetworksFoundersAndTrialsPending(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour
		revenue := UsdToNanoCents(3.5)

		network := func() server.Id {
			networkId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, "synthetic-founder-"+networkId.String()[24:], server.NewId())
			return networkId
		}
		stripePaid := func(networkId server.Id, paidEnd time.Time) {
			testFounderAddRenewal(ctx, testFounderRenewal{networkId: networkId, market: SubscriptionMarketStripe, startTime: paidEnd.Add(-30 * day), paidEndTime: timePointer(paidEnd), endTime: paidEnd.Add(30 * day), netRevenue: revenue})
		}
		stripeTrial := func(networkId server.Id, trialEnd time.Time, invoiceId string) {
			testFounderAddRenewal(ctx, testFounderRenewal{networkId: networkId, market: SubscriptionMarketStripe, startTime: trialEnd.Add(-14 * day), paidEndTime: timePointer(trialEnd), endTime: trialEnd.Add(day), transactionId: invoiceId})
		}

		stripePaying := network()
		stripePaid(stripePaying, now.Add(20*day))
		stripeInFlight := network()
		stripePaid(stripeInFlight, now.Add(-2*time.Hour))
		stripeGrace := network()
		stripePaid(stripeGrace, now.Add(-3*day))
		stripeLapsedLong := network()
		stripePaid(stripeLapsedLong, now.Add(-31*day))

		stripeRefunded := network()
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: stripeRefunded, market: SubscriptionMarketStripe, startTime: now.Add(-10 * day), paidEndTime: timePointer(now.Add(20 * day)), endTime: now.Add(-2 * day), netRevenue: revenue})

		stripeTrialNow := network()
		stripeTrialInvoice := "in_synthetic_" + server.NewId().String()
		stripeTrial(stripeTrialNow, now.Add(9*day), stripeTrialInvoice)
		stripeTrialEnded := network()
		stripeTrial(stripeTrialEnded, now.Add(-20*day), "")
		stripeTrialEndedLong := network()
		stripeTrial(stripeTrialEndedLong, now.Add(-40*day), "")
		stripeNoCard := network()
		noCardInvoice := "in_synthetic_nocard_" + server.NewId().String()
		stripeTrial(stripeNoCard, now.Add(5*day), noCardInvoice)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO payment_reconciliation_event (event_id, run_id, store, network_id, action, evidence, event_time)
					VALUES ($1, $2, 'stripe', $3, 'credited', $4, $5)
				`,
				server.NewId(),
				server.NewId(),
				stripeNoCard,
				noCardInvoice,
				time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC),
			))
		})

		applePaid := network()
		applePaidTransaction := "synthetic-apple-" + server.NewId().String()
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: applePaid, market: SubscriptionMarketApple, startTime: now.Add(-5 * day), paidEndTime: timePointer(now.Add(25 * day)), endTime: now.Add(26 * day), netRevenue: revenue, transactionId: applePaidTransaction})
		testFounderAddAppleTransaction(ctx, applePaid, applePaidTransaction, 4990)
		appleEnded := network()
		appleEndedTransaction := "synthetic-apple-" + server.NewId().String()
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: appleEnded, market: SubscriptionMarketApple, startTime: now.Add(-40 * day), paidEndTime: timePointer(now.Add(-10 * day)), endTime: now.Add(-9 * day), netRevenue: revenue, transactionId: appleEndedTransaction})
		testFounderAddAppleTransaction(ctx, appleEnded, appleEndedTransaction, 4990)

		appleTrial := network()
		appleTrialTransaction := "synthetic-apple-" + server.NewId().String()
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: appleTrial, market: SubscriptionMarketApple, startTime: now.Add(-3 * day), paidEndTime: timePointer(now.Add(4 * day)), endTime: now.Add(5 * day), netRevenue: revenue, transactionId: appleTrialTransaction})
		testFounderAddAppleTransaction(ctx, appleTrial, appleTrialTransaction, 0)

		appleSandbox := network()
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: appleSandbox, market: SubscriptionMarketApple, startTime: now.Add(-1 * day), paidEndTime: timePointer(now.Add(29 * day)), endTime: now.Add(30 * day)})

		playTrial := network()
		playTrialToken := "synthetic-play-" + server.NewId().String()
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: playTrial, market: SubscriptionMarketGoogle, startTime: now.Add(-5 * day), paidEndTime: timePointer(now.Add(9 * day)), endTime: now.Add(10 * day), netRevenue: revenue, purchaseToken: playTrialToken})

		playCharged := network()
		playChargedToken := "synthetic-play-" + server.NewId().String()
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: playCharged, market: SubscriptionMarketGoogle, startTime: now.Add(-40 * day), paidEndTime: timePointer(now.Add(20 * day)), endTime: now.Add(21 * day), netRevenue: revenue, purchaseToken: playChargedToken})

		playHold := network()
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: playHold, market: SubscriptionMarketGoogle, startTime: now.Add(-2 * day), endTime: now.Add(20 * day), purchaseToken: "synthetic-play-" + server.NewId().String()})

		solanaPaid := network()
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: solanaPaid, market: SubscriptionMarketSolana, startTime: now.Add(-100 * day), paidEndTime: timePointer(now.Add(265 * day)), endTime: now.Add(295 * day), netRevenue: UsdToNanoCents(40)})

		manualComp := network()
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: manualComp, market: SubscriptionMarketManual, startTime: now.Add(-1 * day), paidEndTime: timePointer(now.Add(364 * day)), endTime: now.Add(365 * day)})

		giftYear := network()
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: giftYear, market: SubscriptionMarketGift, startTime: now.Add(-1 * day), paidEndTime: timePointer(now.Add(364 * day)), endTime: now.Add(364 * day), netRevenue: UsdToNanoCents(28)})

		grantOnly := network()
		testFounderAddProBalance(ctx, grantOnly, now.Add(-1*day), now.Add(29*day))

		paidAndTrial := network()
		stripePaid(paidAndTrial, now.Add(20*day))
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: paidAndTrial, market: SubscriptionMarketGoogle, startTime: now.Add(-5 * day), paidEndTime: timePointer(now.Add(9 * day)), endTime: now.Add(10 * day), netRevenue: revenue, purchaseToken: "synthetic-play-" + server.NewId().String()})

		// before the cutoff, no network is a Founder
		connect.AssertEqual(t, GetNetworkFounder(ctx, stripePaying) == nil, true)

		testFounderRunCutoff(ctx, now)

		assertRow := func(networkId server.Id, state string, basis string) *NetworkFounder {
			row := GetNetworkFounder(ctx, networkId)
			if row == nil {
				t.Fatalf("network %s has no Founder row; want %s", networkId, state)
			}
			connect.AssertEqual(t, row.State, state)
			connect.AssertEqual(t, row.Basis, basis)
			connect.AssertEqual(t, row.ProxyLimit, 1000)
			return row
		}
		for _, networkId := range []server.Id{stripePaying, stripeInFlight, stripeGrace, applePaid, appleEnded, playCharged, solanaPaid, paidAndTrial} {
			row := assertRow(networkId, NetworkFounderStateActive, NetworkFounderBasisPaid)
			connect.AssertEqual(t, row.TrialMarket, "")
		}
		row := assertRow(stripeTrialNow, NetworkFounderStatePendingTrial, NetworkFounderBasisTrialConverted)
		connect.AssertEqual(t, row.TrialMarket, SubscriptionMarketStripe)
		connect.AssertEqual(t, row.TrialReference, stripeTrialInvoice)
		connect.AssertEqual(t, row.TrialEndTime.Sub(now.Add(9*day)).Abs() < time.Second, true)
		row = assertRow(stripeTrialEnded, NetworkFounderStatePendingTrial, NetworkFounderBasisTrialConverted)
		connect.AssertEqual(t, row.TrialEndTime.Sub(now.Add(-20*day)).Abs() < time.Second, true)
		row = assertRow(appleTrial, NetworkFounderStatePendingTrial, NetworkFounderBasisTrialConverted)
		connect.AssertEqual(t, row.TrialReference, appleTrialTransaction)
		row = assertRow(playTrial, NetworkFounderStatePendingTrial, NetworkFounderBasisTrialConverted)
		connect.AssertEqual(t, row.TrialMarket, SubscriptionMarketGoogle)
		connect.AssertEqual(t, row.TrialReference, playTrialToken)
		for _, networkId := range []server.Id{stripeLapsedLong, stripeRefunded, stripeTrialEndedLong, stripeNoCard, appleSandbox, playHold, manualComp, giftYear, grantOnly} {
			if row := GetNetworkFounder(ctx, networkId); row != nil {
				t.Errorf("network %s is a Founder row (%s); want none", networkId, row.State)
			}
		}

		// the cutoff runs once: a network that pays after it is new Pro
		latePaid := network()
		stripePaid(latePaid, now.Add(30*day))
		testFounderRunCutoff(ctx, now)
		connect.AssertEqual(t, GetNetworkFounder(ctx, latePaid) == nil, true)
		connect.AssertEqual(t, GetNetworkFounder(ctx, stripeTrialNow).State, NetworkFounderStatePendingTrial)
	})
}

// The cutoff migration, guard and fill, refuses to run before its cutoff once
// the database holds a supporter renewal, and writes nothing: an early fill
// would leave out the networks that start paying between it and the cutoff,
// and the fill runs only once. On a database with no supporter renewal, as
// every test database is when the migration list applies, it runs at any time
// and writes nothing. At or after its cutoff it fills the table as of the
// cutoff.
func TestNetworkFounderCutoffRefusesToRunBeforeItsTime(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour
		runCutoff := func(cutoffTime time.Time) (err error) {
			server.HandleError(func() {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, server.Testing_NetworkFounderCutoffSqlAt(cutoffTime)))
				})
			}, func(e error) {
				err = e
			})
			return
		}
		countRows := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, `SELECT COUNT(*) FROM network_founder`)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						server.Raise(result.Scan(&count))
					}
				})
			})
			return
		}

		// no supporter renewal: it applies a day before its cutoff
		connect.AssertEqual(t, runCutoff(now.Add(day)), nil)
		connect.AssertEqual(t, countRows(), 0)

		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "synthetic-founder-early", server.NewId())
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: networkId, market: SubscriptionMarketStripe, startTime: now.Add(-10 * day), paidEndTime: timePointer(now.Add(20 * day)), endTime: now.Add(50 * day), netRevenue: UsdToNanoCents(3.5)})

		// a day before its cutoff, with a Pro customer: refused, nothing written
		if err := runCutoff(now.Add(day)); err == nil || !strings.Contains(err.Error(), "the Pro (Founder) cutoff runs only at or after") {
			t.Fatalf("the cutoff ran a day before its time: %v", err)
		}
		connect.AssertEqual(t, countRows(), 0)
		connect.AssertEqual(t, GetNetworkFounder(ctx, networkId) == nil, true)

		// an hour after its cutoff: the network is a Founder as of the cutoff
		cutoffTime := now.Add(-time.Hour)
		connect.AssertEqual(t, runCutoff(cutoffTime), nil)
		row := GetNetworkFounder(ctx, networkId)
		if row == nil {
			t.Fatal("the cutoff after its time wrote no row for the paying network")
		}
		connect.AssertEqual(t, row.State, NetworkFounderStateActive)
		connect.AssertEqual(t, row.CutoffTime.Sub(cutoffTime).Abs() < time.Millisecond, true)
		connect.AssertEqual(t, countRows(), 1)
	})
}

// A trial at the cutoff is a pending row, and its network holds no Founder
// plan during the trial. Once its first paid period starts it holds Pro
// (Founder) at once, before any sweep, and the sweep records the conversion.
func TestNetworkFounderTrialConvertsOnItsFirstPaidPeriod(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "synthetic-founder-trial", server.NewId())
		trialStart := now.Add(-13 * day)
		trialEnd := now.Add(-1 * time.Hour)
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: networkId, market: SubscriptionMarketStripe, startTime: trialStart, paidEndTime: timePointer(trialEnd), endTime: trialEnd.Add(day)})
		testFounderAddProBalance(ctx, networkId, trialStart, trialEnd.Add(day))
		testFounderRunCutoff(ctx, now)
		connect.AssertEqual(t, GetNetworkFounder(ctx, networkId).State, NetworkFounderStatePendingTrial)

		// the trial alone is Pro, not Pro (Founder)
		status := GetNetworkFounderStatus(ctx, networkId, true)
		connect.AssertEqual(t, status.Founder, false)
		connect.AssertEqual(t, status.ProxyLimit, 0)
		connect.AssertEqual(t, NetworkPlanLabel(ctx, networkId, true), PlanLabelPro)
		sweep := Testing_SweepNetworkFounders(ctx, now)
		connect.AssertEqual(t, sweep.Converted, 0)
		connect.AssertEqual(t, GetNetworkFounder(ctx, networkId).State, NetworkFounderStatePendingTrial)

		// the trial converts: the first invoice charged
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: networkId, market: SubscriptionMarketStripe, startTime: trialEnd, paidEndTime: timePointer(trialEnd.Add(365 * day)), endTime: trialEnd.Add(395 * day), netRevenue: UsdToNanoCents(28)})
		status = GetNetworkFounderStatus(ctx, networkId, true)
		connect.AssertEqual(t, status.Founder, true)
		connect.AssertEqual(t, status.ProxyLimit, 1000)
		connect.AssertEqual(t, NetworkPlanLabel(ctx, networkId, true), PlanLabelProFounder)

		sweep = Testing_SweepNetworkFounders(ctx, now)
		connect.AssertEqual(t, sweep.Converted, 1)
		row := GetNetworkFounder(ctx, networkId)
		connect.AssertEqual(t, row.State, NetworkFounderStateActive)
		connect.AssertEqual(t, row.Basis, NetworkFounderBasisTrialConverted)
		connect.AssertEqual(t, row.ConvertTime != nil, true)
	})
}

// A trial that ends without a payment is lost the first sweep after its
// deadline (the free period's end plus 30 days), and a payment after that is
// new Pro: never a Founder.
func TestNetworkFounderTrialNotConvertedIsNeverFounder(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "synthetic-founder-lapsed-trial", server.NewId())
		trialStart := now.Add(-5 * day)
		trialEnd := now.Add(9 * day)
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: networkId, market: SubscriptionMarketGoogle, startTime: trialStart, paidEndTime: timePointer(trialEnd), endTime: trialEnd.Add(day), netRevenue: UsdToNanoCents(3.5), purchaseToken: "synthetic-play-" + server.NewId().String()})
		testFounderRunCutoff(ctx, now)
		connect.AssertEqual(t, GetNetworkFounder(ctx, networkId).State, NetworkFounderStatePendingTrial)

		// still pending on the deadline's day
		sweep := Testing_SweepNetworkFounders(ctx, trialEnd.Add(29*day))
		connect.AssertEqual(t, sweep.TrialsLost, 0)
		sweep = Testing_SweepNetworkFounders(ctx, trialEnd.Add(31*day))
		connect.AssertEqual(t, sweep.TrialsLost, 1)
		row := GetNetworkFounder(ctx, networkId)
		connect.AssertEqual(t, row.State, NetworkFounderStateLost)
		connect.AssertEqual(t, row.LostReason, NetworkFounderLostTrialNotConverted)

		// it subscribes later: new Pro
		testFounderAddRenewal(ctx, testFounderRenewal{networkId: networkId, market: SubscriptionMarketStripe, startTime: now, paidEndTime: timePointer(now.Add(30 * day)), endTime: now.Add(60 * day), netRevenue: UsdToNanoCents(3.5)})
		testFounderAddProBalance(ctx, networkId, now, now.Add(60*day))
		connect.AssertEqual(t, GetNetworkFounderStatus(ctx, networkId, true).Founder, false)
		connect.AssertEqual(t, NetworkPlanLabel(ctx, networkId, true), PlanLabelPro)
	})
}

// A Founder whose Pro ends and that is Pro again within 30 days stays a
// Founder: the sweep records the lapse from the end of its last Pro and clears
// it on the return. One that is without Pro for longer is lost at the 30
// days' end, and is new Pro when it comes back.
func TestNetworkFounderLapseKeepsFounderForThirtyDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour
		proEnd := now.Add(time.Hour)

		backInTime := server.NewId()
		Testing_CreateNetwork(ctx, backInTime, "synthetic-founder-back", server.NewId())
		backLate := server.NewId()
		Testing_CreateNetwork(ctx, backLate, "synthetic-founder-late", server.NewId())
		for _, networkId := range []server.Id{backInTime, backLate} {
			testFounderInsertRow(ctx, networkId, NetworkFounderStateActive, 1000, now.Add(-day))
			testFounderAddProBalance(ctx, networkId, now.Add(-10*day), proEnd)
		}

		sweep := Testing_SweepNetworkFounders(ctx, proEnd.Add(time.Hour))
		connect.AssertEqual(t, sweep.LapsesStarted, 2)
		for _, networkId := range []server.Id{backInTime, backLate} {
			row := GetNetworkFounder(ctx, networkId)
			connect.AssertEqual(t, row.State, NetworkFounderStateActive)
			connect.AssertEqual(t, row.LapseStartTime.Sub(proEnd).Abs() < time.Second, true)
		}

		// back on day 29, on another store
		testFounderAddProBalance(ctx, backInTime, proEnd.Add(29*day), proEnd.Add(60*day))
		sweep = Testing_SweepNetworkFounders(ctx, proEnd.Add(29*day+time.Hour))
		connect.AssertEqual(t, sweep.LapsesEnded, 1)
		row := GetNetworkFounder(ctx, backInTime)
		connect.AssertEqual(t, row.State, NetworkFounderStateActive)
		connect.AssertEqual(t, row.LapseStartTime == nil, true)

		// 30 days pass without Pro
		sweep = Testing_SweepNetworkFounders(ctx, proEnd.Add(30*day+time.Hour))
		connect.AssertEqual(t, sweep.LapsedLost, 1)
		row = GetNetworkFounder(ctx, backLate)
		connect.AssertEqual(t, row.State, NetworkFounderStateLost)
		connect.AssertEqual(t, row.LostReason, NetworkFounderLostLapsed)
		connect.AssertEqual(t, row.LostTime.Sub(proEnd.Add(30*day)).Abs() < time.Second, true)

		// back on day 31: new Pro
		testFounderAddProBalance(ctx, backLate, now, now.Add(60*day))
		connect.AssertEqual(t, GetNetworkFounderStatus(ctx, backLate, true).Founder, false)
		// the one back in time is a Founder, at its cap
		connect.AssertEqual(t, GetNetworkFounderStatus(ctx, backInTime, true).ProxyLimit, 1000)
	})
}

// A Founder back after the 30 days, before any sweep recorded the loss, is
// new Pro at once: the read decides from when it was Pro again.
func TestNetworkFounderBackAfterTheGraceBeforeTheSweepIsNewPro(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "synthetic-founder-unswept", server.NewId())
		// the sweep saw it without Pro since 40 days ago, and never again
		lapseStart := now.Add(-40 * day)
		testFounderInsertRow(ctx, networkId, NetworkFounderStateActive, 1000, now.Add(-60*day))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_founder SET lapse_start_time = $2 WHERE network_id = $1`, networkId, lapseStart))
		})
		testFounderAddProBalance(ctx, networkId, now.Add(-time.Hour), now.Add(30*day))
		connect.AssertEqual(t, GetNetworkFounderStatus(ctx, networkId, true).Founder, false)

		// back 20 days into its lapse: still a Founder
		backInTimeId := server.NewId()
		Testing_CreateNetwork(ctx, backInTimeId, "synthetic-founder-unswept-back", server.NewId())
		testFounderInsertRow(ctx, backInTimeId, NetworkFounderStateActive, 1000, now.Add(-60*day))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_founder SET lapse_start_time = $2 WHERE network_id = $1`, backInTimeId, lapseStart))
		})
		testFounderAddProBalance(ctx, backInTimeId, lapseStart.Add(20*day), now.Add(30*day))
		connect.AssertEqual(t, GetNetworkFounderStatus(ctx, backInTimeId, true).Founder, true)
	})
}

// The hosted proxy caps (here free 1, new Pro 3, and a Founder row that kept
// 5): a free network holds 1, a Pro network 3, a Founder 5, and an Embed row
// wins over all of them. Before Pro (Founder) every Pro network had the one
// Pro cap.
func TestAuthNetworkClientCapsProxiesByPlanAndFounder(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		defer Testing_SetProxyClientLimits(1, 3)()
		ctx := context.Background()
		now := server.NowUtc()

		createUntilRefused := func(userSession *session.ClientSession) (created int, refusal *AuthNetworkClientError) {
			for range 10 {
				result := testAuthProxyClient(t, userSession)
				if result.Error != nil {
					return created, result.Error
				}
				created += 1
			}
			return created, nil
		}

		_, freeSession := testFounderProxyNetwork(ctx)
		created, refusal := createUntilRefused(freeSession)
		connect.AssertEqual(t, created, 1)
		connect.AssertEqual(t, refusal.ClientLimitExceeded, true)
		connect.AssertEqual(t, refusal.UpgradeRequired, true)

		proId, proSession := testFounderProxyNetwork(ctx)
		testFounderAddProBalance(ctx, proId, now.Add(-time.Hour), now.Add(time.Hour))
		created, refusal = createUntilRefused(proSession)
		connect.AssertEqual(t, created, 3)
		connect.AssertEqual(t, refusal.UpgradeRequired, false)
		connect.AssertEqual(t, strings.Contains(refusal.Message, "3 active proxies"), true)

		founderId, founderSession := testFounderProxyNetwork(ctx)
		testFounderAddProBalance(ctx, founderId, now.Add(-time.Hour), now.Add(time.Hour))
		testFounderInsertRow(ctx, founderId, NetworkFounderStateActive, 5, now.Add(-24*time.Hour))
		created, refusal = createUntilRefused(founderSession)
		connect.AssertEqual(t, created, 5)
		connect.AssertEqual(t, strings.Contains(refusal.Message, "5 active proxies"), true)

		embedId, embedSession := testFounderProxyNetwork(ctx)
		testFounderAddProBalance(ctx, embedId, now.Add(-time.Hour), now.Add(time.Hour))
		testFounderInsertRow(ctx, embedId, NetworkFounderStateActive, 5, now.Add(-24*time.Hour))
		server.Raise(SetNetworkTopLevelClientLimit(ctx, embedId, 2))
		created, refusal = createUntilRefused(embedSession)
		connect.AssertEqual(t, created, 2)
		connect.AssertEqual(t, strings.Contains(refusal.Message, "2 active proxies"), true)
	})
}

// A network over its cap keeps every proxy it holds: a Founder that held 5
// and is lost is refused a sixth at the new Pro cap of 3, and its 5 stay
// active. Limits only block new creates.
func TestAuthNetworkClientKeepsProxiesOverALoweredCap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		defer Testing_SetProxyClientLimits(1, 3)()
		ctx := context.Background()
		now := server.NowUtc()
		networkId, userSession := testFounderProxyNetwork(ctx)
		testFounderAddProBalance(ctx, networkId, now.Add(-time.Hour), now.Add(time.Hour))
		testFounderInsertRow(ctx, networkId, NetworkFounderStateActive, 5, now.Add(-24*time.Hour))
		for range 5 {
			connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error == nil, true)
		}
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 5)

		testFounderSetState(ctx, networkId, NetworkFounderStateLost)
		refused := testAuthProxyClient(t, userSession)
		connect.AssertEqual(t, refused.Error != nil, true)
		connect.AssertEqual(t, strings.Contains(refused.Error.Message, "3 active proxies"), true)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 5)
	})
}

// A network that became Pro after the cutoff holds at most 20 active hosted
// proxies at the default caps (owner, 2026-11-24): the 21st is refused, with
// no upgrade offered, and nothing is created. Before, every Pro network held
// 1000 and the 21st was created.
func TestAuthNetworkClientCapsNewProAtTwentyProxies(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		ctx := context.Background()
		networkId, userSession := testProxyLimitNetwork(ctx)
		balanceTime := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(AddProTransferBalanceInTx(tx, ctx, networkId, ByteCount(1024*1024), balanceTime.Add(-time.Hour), balanceTime.Add(time.Hour)))
		})
		connect.AssertEqual(t, IsProFresh(ctx, &networkId), true)
		for range 20 {
			connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error == nil, true)
		}
		refused := testAuthProxyClient(t, userSession)
		connect.AssertEqual(t, refused.Error != nil, true)
		connect.AssertEqual(t, refused.Error.ClientLimitExceeded, true)
		connect.AssertEqual(t, refused.Error.UpgradeRequired, false)
		connect.AssertEqual(t, strings.Contains(refused.Error.Message, "20 active proxies"), true)
		connect.AssertEqual(t, refused.ClientId == nil, true)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 20)
	})
}
