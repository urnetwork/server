package model

// Database tests of the owner's Pro (Founder) grant (network_founder_model.go,
// AddNetworkFounderGrantInTx; owner, 2026-12-17: "just add the buyers who
// asked to the founders plan"). Need the test database and redis
// (server.DefaultTestEnv). Every network here is synthetic.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A network that bought Pro after the cutoff is refused at the new Pro cap
// (here 3). The owner's grant writes it an active row, basis owner_grant, with
// the Founders' cap and the cutoff's time: it then holds Pro (Founder), its
// cap is 1000 and its next proxy is created. A second grant is refused and
// changes nothing, and a sweep leaves a granted Pro network as it is. Before
// the grant existed nothing could add a row after the cutoff, so a buyer the
// cutoff left out stayed at the Pro cap.
func TestNetworkFounderOwnerGrantGivesAPostCutoffBuyerTheFounderCap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_ClearNetworkClientLimitCache()
		defer Testing_SetProxyClientCreatesPerMinute(0, 0)()
		defer Testing_SetProxyClientLimits(1, 3)()
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour

		networkId, userSession := testFounderProxyNetwork(ctx)
		// a Stripe yearly that charged after the cutoff, and its Pro
		paidEndTime := now.Add(364 * day)
		testFounderAddRenewal(ctx, testFounderRenewal{
			networkId:   networkId,
			market:      SubscriptionMarketStripe,
			startTime:   now.Add(-day),
			endTime:     paidEndTime.Add(day),
			paidEndTime: &paidEndTime,
			netRevenue:  UsdToNanoCents(40),
		})
		testFounderAddProBalance(ctx, networkId, now.Add(-day), paidEndTime.Add(day))

		for range 3 {
			connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error == nil, true)
		}
		refused := testAuthProxyClient(t, userSession)
		connect.AssertEqual(t, refused.Error != nil, true)
		connect.AssertEqual(t, strings.Contains(refused.Error.Message, "3 active proxies"), true)
		connect.AssertEqual(t, NetworkPlanLabel(ctx, networkId, true), PlanLabelPro)

		var facts *NetworkFounderGrantFacts
		var row *NetworkFounder
		var grantErr error
		server.Tx(ctx, func(tx server.PgTx) {
			facts = ReadNetworkFounderGrantFactsInTx(ctx, tx, networkId, now, true)
			row, grantErr = AddNetworkFounderGrantInTx(ctx, tx, networkId, now)
		})
		connect.AssertEqual(t, facts.Row == nil, true)
		connect.AssertEqual(t, facts.Pro, true)
		connect.AssertEqual(t, len(facts.PaidPeriods), 1)
		connect.AssertEqual(t, facts.PaidPeriods[0].Market, SubscriptionMarketStripe)
		connect.AssertEqual(t, facts.PaidPeriods[0].EndTime.Sub(paidEndTime).Abs() < time.Second, true)
		connect.AssertEqual(t, grantErr, nil)
		connect.AssertEqual(t, row.State, NetworkFounderStateActive)
		connect.AssertEqual(t, row.Basis, NetworkFounderBasisOwnerGrant)
		connect.AssertEqual(t, row.ProxyLimit, 1000)
		connect.AssertEqual(t, row.CutoffTime.Equal(server.NetworkFounderCutoffTime()), true)

		Testing_ClearNetworkClientLimitCache()
		status := GetNetworkFounderStatus(ctx, networkId, true)
		connect.AssertEqual(t, status.Founder, true)
		connect.AssertEqual(t, status.ProxyLimit, 1000)
		connect.AssertEqual(t, NetworkPlanLabel(ctx, networkId, true), PlanLabelProFounder)
		connect.AssertEqual(t, testAuthProxyClient(t, userSession).Error == nil, true)
		connect.AssertEqual(t, testNetworkActiveProxyCount(ctx, networkId), 4)

		// never replaces a row
		server.Tx(ctx, func(tx server.PgTx) {
			_, grantErr = AddNetworkFounderGrantInTx(ctx, tx, networkId, now.Add(time.Hour))
		})
		connect.AssertEqual(t, errors.Is(grantErr, ErrNetworkFounderRowExists), true)
		again := GetNetworkFounder(ctx, networkId)
		connect.AssertEqual(t, again.Basis, NetworkFounderBasisOwnerGrant)
		connect.AssertEqual(t, again.CreateTime.Equal(row.CreateTime), true)

		Testing_SweepNetworkFounders(ctx, now.Add(time.Hour))
		swept := GetNetworkFounder(ctx, networkId)
		connect.AssertEqual(t, swept.State, NetworkFounderStateActive)
		connect.AssertEqual(t, swept.LapseStartTime == nil, true)
	})
}

// A granted row lapses as any Founder's: without Pro, the sweep records the
// lapse from the end of its last Pro, and after 30 days the row is lost.
func TestNetworkFounderOwnerGrantLapsesAsAFoundersRow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour
		proEnd := now.Add(time.Hour)

		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "synthetic-founder-grant-lapse", server.NewId())
		paidEndTime := proEnd.Add(-day)
		testFounderAddRenewal(ctx, testFounderRenewal{
			networkId:   networkId,
			market:      SubscriptionMarketStripe,
			startTime:   now.Add(-29 * day),
			endTime:     proEnd,
			paidEndTime: &paidEndTime,
			netRevenue:  UsdToNanoCents(5),
		})
		testFounderAddProBalance(ctx, networkId, now.Add(-29*day), proEnd)
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := AddNetworkFounderGrantInTx(ctx, tx, networkId, now)
			server.Raise(err)
		})

		Testing_SweepNetworkFounders(ctx, proEnd.Add(time.Hour))
		row := GetNetworkFounder(ctx, networkId)
		connect.AssertEqual(t, row.State, NetworkFounderStateActive)
		connect.AssertEqual(t, row.LapseStartTime != nil && row.LapseStartTime.Sub(proEnd).Abs() < time.Second, true)

		Testing_SweepNetworkFounders(ctx, proEnd.Add(30*day+time.Hour))
		row = GetNetworkFounder(ctx, networkId)
		connect.AssertEqual(t, row.State, NetworkFounderStateLost)
		connect.AssertEqual(t, row.LostReason, NetworkFounderLostLapsed)
	})
}
