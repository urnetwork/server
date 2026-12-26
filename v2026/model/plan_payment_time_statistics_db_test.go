package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/onboarding"
)

// a year paid for at creditTime that waits for paid days and starts later, as
// its credit writes it: the renewal, and the Pro balance whose id has the time
func testingWaitingYear(t testing.TB, ctx context.Context, networkId server.Id, market SubscriptionMarket, creditTime time.Time, start time.Time) {
	t.Helper()
	giftTestPeriod(t, ctx, networkId, market, start, start.Add(365*24*time.Hour), 30*24*time.Hour, UsdToNanoCents(40))
	balanceId := server.ContractIdFloor(creditTime)
	random := server.NewId()
	copy(balanceId[6:], random[6:])
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE transfer_balance SET balance_id = $3 WHERE network_id = $1 AND start_time = $2 AND pro`,
			networkId,
			start,
			balanceId,
		))
		connect.AssertEqual(t, tag.RowsAffected(), int64(1))
	})
}

// A plan bought while paid days are still running counts when it is paid for, in
// the revenue numbers and as what a mail led to. Before, it counted when it
// started, up to a year later: the week it was paid in lost its revenue, and the
// mail before it its sale.
func TestStatisticsCountAWaitingPlanWhenItIsPaid(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		day := 24 * time.Hour

		// the revenue numbers: a year renewed two days ago, that starts in five
		now := server.NowUtc().UTC().Truncate(time.Second)
		f := &subscriptionMetricsRevenueFixture{t: t, ctx: ctx, now: now}
		renewing := f.network()
		f.term(renewing, SubscriptionMarketSolana, "solana-"+server.NewId().String(), now.Add(-360*day), 365*day, UsdToNanoCents(40))
		testingWaitingYear(t, ctx, renewing, SubscriptionMarketSolana, now.Add(-2*day), now.Add(5*day))
		snapshot := LoadSubscriptionMetricsSnapshotWithSettings(ctx, now, subscriptionMetricsRevenueTestSettings())
		for window, want := range map[string]float64{
			SubscriptionMetricsWindow24Hours: 0,
			SubscriptionMetricsWindow7Days:   40,
			SubscriptionMetricsWindow30Days:  40,
		} {
			subscriptionMetricsWantUsd(t, snapshot.RecurringRevenueUsd[SubscriptionMetricsStoreWindow{Store: SubscriptionMarketSolana, Window: window}], want, "solana "+window+" recurring")
		}

		// the mails: sent on day 0, the year paid on day 2, starting on day 40
		sentDay := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		sentAt := sentDay.Add(8 * time.Hour)
		creditTime := sentDay.Add(2 * day)
		networkId := f.network()
		testingWaitingYear(t, ctx, networkId, SubscriptionMarketSolana, creditTime, sentDay.Add(40*day))

		server.Tx(ctx, func(tx server.PgTx) {
			AddNetworkOnboardingEmailInTx(tx, ctx, &NetworkOnboardingEmail{
				MessageId: "synthetic-waiting-e1",
				NetworkId: networkId,
				Step:      onboarding.StepE1,
				Template:  onboarding.TemplateE1Connect,
				Variant:   onboarding.VariantDefault,
				SentAt:    sentAt,
			})
		})
		_, err := RebuildOnboardingEmailTracker(ctx, sentDay, sentDay.Add(day), sentDay.Add(30*day))
		connect.AssertEqual(t, err, nil)
		if started := SumOnboardingEmailTracker(ctx, sentDay, sentDay.Add(day))[onboarding.StepE1].ProStarted; started != 1 {
			t.Errorf("%d plans after the onboarding mail, want 1", started)
		}

		facts := LoadOnboardingCohortFacts(ctx, []*NetworkOnboarding{{NetworkId: networkId, CreatedAt: sentDay, Platform: "android", Path: "a"}})
		if at := facts[networkId].FirstProAt; at == nil || !at.Equal(creditTime) {
			t.Errorf("the network's first Pro is %v, want its payment %s", at, creditTime)
		}
		if !onboarding.ComputeOutcomes(*facts[networkId], sentDay.Add(30*day)).ProStart14d {
			t.Error("the plan is no Pro start of the network's first 14 days")
		}

		for _, event := range []*OnboardingEvent{
			{NetworkId: networkId, Name: EventReengageEpisodeStarted, At: sentAt.Add(-time.Hour), Props: map[string]any{"stream": "trial"}},
			{NetworkId: networkId, Name: EventReengageEmailSent, At: sentAt, Platform: "android", Experiment: "reengage_trial_test", Variant: "control", Props: map[string]any{"step": "t1_pro", "flow_step": "t1", "variant": "default"}},
		} {
			server.Raise(AddOnboardingEvent(ctx, event))
		}
		episodes := ListReengagementCohortEpisodes(ctx, sentDay)
		connect.AssertEqual(t, len(episodes), 1)
		if starts := episodes[0].Facts.PaidStarts; len(starts) != 1 || !starts[0].Equal(creditTime) {
			t.Errorf("paid after the re-engagement mail %v, want %s", starts, creditTime)
		}
	})
}
