//go:build sidecar_pending

// A Team network's tier grants no Pro (DESIGN-COMPUTE §48.6: "In a Team network a tier's Pro grant changes
// nothing"): a paid Team's tier period writes no compute_tier renewal and no supporter one, and the network stays on
// the Team tier. Under -tags sidecar_pending, since a Team's tables are MG6's.

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Buying a compute tier must leave Team entitlements unchanged.
func TestComputeTierGrantsATeamNoPro(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(tb)
		defer model.Testing_SetEscrowDrawOrder(true)()
		networkId, _, _ := newTestPaidTeam(tb, ctx, env, newTestTeamPeriods(), "compute-tier")
		connect.AssertEqual(tb, model.NetworkTierOf(ctx, networkId), model.NetworkTierTeam)
		start := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
		period := &ComputeTierProPeriod{
			NetworkId: networkId, Tier: sidecar.ComputeTierPro, StartTime: start, PaidEndTime: start.AddDate(0, 1, 0),
			Grace: 24 * time.Hour, TransactionId: "synthetic-team-period", PurchaseToken: "synthetic-team-subscription",
		}
		for i := 0; i < 2; i += 1 {
			if granted, err := ComputeTierGrantPro(ctx, nil, period); err != nil || granted {
				tb.Fatalf("report %d: granted %t, %v", i, granted, err)
			}
		}
		if renewals := computeTierProTestRenewals(tb, ctx, networkId, model.SubscriptionMarketComputeTier); len(renewals) != 0 {
			tb.Fatalf("a Team's tier wrote %d compute_tier renewals", len(renewals))
		}
		connect.AssertEqual(tb, len(testTeamRenewals(tb, ctx, networkId, model.SubscriptionTypeSupporter)), 0)
		connect.AssertEqual(tb, model.NetworkTierOf(ctx, networkId), model.NetworkTierTeam)
	})
}
