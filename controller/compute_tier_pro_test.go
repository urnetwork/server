// Pro through a compute tier on the private stack's PostgreSQL (DESIGN-COMPUTE §48.6; D-TIER-2, D-TIER-18; TIER-8's
// server part; server/PRO-GRANT-CYCLE.md): each tier period writes a supporter renewal of market compute_tier with its
// paid end and grants the cycle's Pro at once, once by its transaction id however often a store or Stripe reports it;
// a second market's overlapping Pro keeps the chain's boundaries; the period's refund ends its Pro unless the network
// still pays for Pro another way; and a gone network is no error. These touch Pro's tables alone, never compute's
// ledger, so they run untagged.

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A network's supporter renewals of market, with their paid ends.
type computeTierProTestRenewal struct {
	startTime     time.Time
	endTime       time.Time
	paidEndTime   *time.Time
	transactionId string
	purchaseToken string
	netRevenue    model.NanoCents
}

// Read the network's Pro renewals for this market in cycle order.
func computeTierProTestRenewals(t testing.TB, ctx context.Context, networkId server.Id, market string) []computeTierProTestRenewal {
	t.Helper()
	renewals := []computeTierProTestRenewal{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT start_time, end_time, paid_end_time, transaction_id, purchase_token, net_revenue_nano_cents
				FROM subscription_renewal
				WHERE network_id = $1 AND subscription_type = $2 AND market = $3
				ORDER BY start_time
			`,
			networkId,
			model.SubscriptionTypeSupporter,
			market,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				renewal := computeTierProTestRenewal{}
				server.Raise(result.Scan(
					&renewal.startTime,
					&renewal.endTime,
					&renewal.paidEndTime,
					&renewal.transactionId,
					&renewal.purchaseToken,
					&renewal.netRevenue,
				))
				renewals = append(renewals, renewal)
			}
		})
	})
	return renewals
}

// A tier period grants Pro through the chain: one compute_tier renewal with its paid end and a day's grace, the
// period's zero-byte marker, and the cycle's full grant at once; the same period reported again, by the store's other
// path or a replayed webhook, writes nothing more; the next period continues the chain.
func TestComputeTierGrantsProThroughTheCycleChainOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		setProCycleTestData(tb, 10*model.Tib)
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "compute-tier-pro", server.NewId())
		if model.IsProNetworkFresh(ctx, networkId) {
			tb.Fatal("a new network is Pro")
		}
		start := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
		paidEnd := start.AddDate(0, 1, 0)
		period := &ComputeTierProPeriod{
			NetworkId: networkId, Tier: sidecar.ComputeTierMini, StartTime: start, PaidEndTime: paidEnd,
			Grace: 24 * time.Hour, TransactionId: "synthetic-period-1", PurchaseToken: "synthetic-subscription",
		}
		for i := 0; i < 3; i += 1 {
			granted, err := ComputeTierGrantPro(ctx, nil, period)
			if err != nil || granted != (i == 0) {
				tb.Fatalf("report %d: granted %t, %v", i, granted, err)
			}
		}
		renewals := computeTierProTestRenewals(tb, ctx, networkId, model.SubscriptionMarketComputeTier)
		if len(renewals) != 1 {
			tb.Fatalf("%d compute_tier renewals, want 1", len(renewals))
		}
		renewal := renewals[0]
		if !renewal.startTime.Equal(start) || renewal.paidEndTime == nil || !renewal.paidEndTime.Equal(paidEnd) ||
			!renewal.endTime.Equal(paidEnd.Add(24*time.Hour)) || renewal.transactionId != "synthetic-period-1" ||
			renewal.purchaseToken != "synthetic-subscription" || renewal.netRevenue != DefaultComputeTierProSettings().ProShareNetRevenue {
			tb.Fatalf("the renewal %+v", renewal)
		}
		if !model.IsProNetworkFresh(ctx, networkId) {
			tb.Fatal("the tier's period did not grant Pro")
		}
		_, grants := proCycleTestBalances(tb, ctx, networkId)
		if len(grants) != 1 || grants[0].startByteCount != 10*model.Tib || !grants[0].startTime.Equal(start) {
			tb.Fatalf("cycle grants %+v, want the period's full grant once", grants)
		}
		// the renewal continues the chain at the period's end, one more grant at its own start
		next := *period
		next.StartTime, next.PaidEndTime, next.TransactionId = paidEnd, paidEnd.AddDate(0, 1, 0), "synthetic-period-2"
		if granted, err := ComputeTierGrantPro(ctx, nil, &next); err != nil || !granted {
			tb.Fatalf("the renewal: %t %v", granted, err)
		}
		if renewals := computeTierProTestRenewals(tb, ctx, networkId, model.SubscriptionMarketComputeTier); len(renewals) != 2 {
			tb.Fatalf("%d renewals after the second period", len(renewals))
		}
		if _, grants := proCycleTestBalances(tb, ctx, networkId); len(grants) != 1 {
			tb.Fatalf("a future period granted its cycle early: %d grants", len(grants))
		}
	})
}

// Pro bought in another market keeps the chain's boundaries: a tier period that starts inside a running Stripe Pro
// cycle grants no second cycle, and the tier's refund leaves the network Pro while Stripe's period still pays; a tier
// alone loses Pro at its refund.
func TestComputeTierProJoinsTheChainAndEndsWithItsPeriod(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		setProCycleTestData(tb, 10*model.Tib)
		now := server.NowUtc().Truncate(time.Second)

		both := server.NewId()
		model.Testing_CreateNetwork(ctx, both, "compute-tier-pro-both", server.NewId())
		stripeStart := now.Add(-5 * 24 * time.Hour)
		stripePaidEnd := stripeStart.AddDate(1, 0, 0)
		if err := model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId: both, SubscriptionType: model.SubscriptionTypeSupporter, StartTime: stripeStart,
			EndTime: stripePaidEnd.Add(30 * 24 * time.Hour), NetRevenue: model.UsdToNanoCents(40),
			SubscriptionMarket: model.SubscriptionMarketStripe, TransactionId: "synthetic-pro-yearly", PaidEndTime: &stripePaidEnd,
		}); err != nil {
			tb.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			model.GrantProCycleInTx(tx, ctx, both)
		}, server.TxReadCommitted)
		if _, grants := proCycleTestBalances(tb, ctx, both); len(grants) != 1 {
			tb.Fatalf("Stripe's Pro: %d grants", len(grants))
		}
		tierStart := now.Add(-time.Hour)
		if granted, err := ComputeTierGrantPro(ctx, nil, &ComputeTierProPeriod{
			NetworkId: both, Tier: sidecar.ComputeTierPro, StartTime: tierStart, PaidEndTime: tierStart.AddDate(0, 1, 0),
			Grace: 24 * time.Hour, TransactionId: "synthetic-tier-both", PurchaseToken: "synthetic-tier-subscription",
		}); err != nil || !granted {
			tb.Fatalf("the tier beside Stripe's Pro: %t %v", granted, err)
		}
		if _, grants := proCycleTestBalances(tb, ctx, both); len(grants) != 1 || !grants[0].startTime.Equal(stripeStart) {
			tb.Fatalf("the tier split the chain: %+v", grants)
		}
		if _, err := ComputeTierEndPro(ctx, "synthetic-tier-both"); err != nil {
			tb.Fatal(err)
		}
		if !model.IsProNetworkFresh(ctx, both) {
			tb.Fatal("the tier's refund ended a Pro another market still pays for")
		}

		alone := server.NewId()
		model.Testing_CreateNetwork(ctx, alone, "compute-tier-pro-alone", server.NewId())
		if granted, err := ComputeTierGrantPro(ctx, nil, &ComputeTierProPeriod{
			NetworkId: alone, Tier: sidecar.ComputeTierUltra, StartTime: now.Add(-time.Hour), PaidEndTime: now.Add(-time.Hour).AddDate(0, 1, 0),
			Grace: 24 * time.Hour, TransactionId: "synthetic-tier-alone", PurchaseToken: "synthetic-tier-alone-subscription",
		}); err != nil || !granted {
			tb.Fatalf("the tier alone: %t %v", granted, err)
		}
		if !model.IsProNetworkFresh(ctx, alone) {
			tb.Fatal("the tier alone did not grant Pro")
		}
		ended, err := ComputeTierEndPro(ctx, "synthetic-tier-alone")
		if err != nil || len(ended) != 1 || ended[0] != alone {
			tb.Fatalf("the tier's refund ended %v, %v", ended, err)
		}
		if model.IsProNetworkFresh(ctx, alone) {
			tb.Fatal("the refunded tier left Pro on")
		}
	})
}

// A period that names no network, no tier sold, no transaction, or no length is refused before anything is written;
// one of a network that is gone grants nothing and is no error, so its store or Stripe is not asked again.
func TestComputeTierGrantProRefusesWhatItCannotTake(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "compute-tier-pro-refusals", server.NewId())
		start := server.NowUtc()
		good := ComputeTierProPeriod{
			NetworkId: networkId, Tier: sidecar.ComputeTierMini, StartTime: start, PaidEndTime: start.AddDate(0, 1, 0),
			TransactionId: "synthetic-refused",
		}
		for name, change := range map[string]func(period *ComputeTierProPeriod){
			"no network":     func(period *ComputeTierProPeriod) { period.NetworkId = server.Id{} },
			"no tier":        func(period *ComputeTierProPeriod) { period.Tier = 0 },
			"a tier unsold":  func(period *ComputeTierProPeriod) { period.Tier = 4 },
			"no transaction": func(period *ComputeTierProPeriod) { period.TransactionId = "" },
			"no length":      func(period *ComputeTierProPeriod) { period.PaidEndTime = period.StartTime },
			"a negative grace": func(period *ComputeTierProPeriod) {
				period.Grace = -time.Hour
			},
		} {
			period := good
			change(&period)
			if granted, err := ComputeTierGrantPro(ctx, nil, &period); err == nil || granted {
				tb.Errorf("%s: granted %t, %v", name, granted, err)
			}
		}
		if granted, err := ComputeTierGrantPro(ctx, nil, nil); err == nil || granted {
			tb.Errorf("no period: granted %t, %v", granted, err)
		}
		gone := good
		gone.NetworkId = server.NewId()
		if granted, err := ComputeTierGrantPro(ctx, nil, &gone); err != nil || granted {
			tb.Errorf("a gone network: granted %t, %v", granted, err)
		}
		if renewals := computeTierProTestRenewals(tb, ctx, networkId, model.SubscriptionMarketComputeTier); len(renewals) != 0 {
			tb.Fatalf("a refused period wrote %d renewals", len(renewals))
		}
	})
}
