// A URL turn the probe itself missed is no evidence about an intent provider.
package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/prober"
)

// The classes the server reads as probe misses are the ones the prober and the
// taskworker's run guard report for a turn that judged nothing. A tunnel that
// could not be opened is not among them.
func TestProviderUrlProbeMissClassesAreTheProbersOwn(t *testing.T) {
	expectedMissClasses := []string{
		prober.FailureHealthNotRun,
		prober.FailureNotMeasured,
		prober.FailureSubmit,
		ProbeRunBatchGuardClass,
	}
	if !slices.Equal(providerUrlProbeMissClasses, expectedMissClasses) {
		t.Fatalf("miss classes = %v, want %v", providerUrlProbeMissClasses, expectedMissClasses)
	}
	connect.AssertEqual(t, slices.Contains(providerUrlProbeMissClasses, prober.FailureTunnel), false)
}

// A connected public provider of the network with its location rows, ready
// for intent connections and URL claims.
func testingProviderIntentUrlProvider(t testing.TB, ctx context.Context, networkId server.Id) server.Id {
	t.Helper()
	city := egressTestCity(ctx, "Synthetic City", "Synthetic Region", "Synthetic Country", "zz")
	provider := egressTestConnectOn(ctx, t, networkId, city, egressTestUnsampled, nil, nil)
	AddNetworkPeer(ctx, networkId, &NetworkPeer{ClientId: provider.clientId}, server.NewId(), 24*time.Hour)
	now := server.NowUtc()
	UpdateClientLocationReliabilities(ctx, now.Add(-time.Hour), now)
	return provider.clientId
}

// One URL turn as production makes it: a claim issued by the due query at
// claimAt, completed a minute later through the completion entry point the
// operator ingest calls, with the prober's failure class.
func testingProviderIntentUrlTurn(t testing.TB, ctx context.Context, clientId server.Id, claimAt time.Time, failure string) {
	t.Helper()
	result := ClaimProviderUrlProbeDueWithStatus(ctx, claimAt, 1, 0, 1)
	if result.PriorityMaintenancePending || len(result.Providers) != 1 || result.Providers[0].ClientId != clientId {
		t.Fatalf("missing URL turn at %s: %+v", claimAt, result)
	}
	due := result.Providers[0]
	completedAt := claimAt.Add(time.Minute)
	receipt, err := CompleteProviderUrlProbeRun(ctx, ProviderUrlProbeCompletion{
		ClientId:     clientId,
		ClaimOrdinal: due.ClaimOrdinal,
		CompletedAt:  completedAt,
		ProbeFailure: failure,
		AllowPacing:  true,
	}, completedAt)
	if err != nil || receipt == nil || receipt.Replay {
		t.Fatalf("completion = %+v, error = %v", receipt, err)
	}
}

// A provider whose every turn in its grace was a probe miss, one of each
// class, is not judged when the grace ends: nothing was measured, so it stays
// pending and exempt, as a provider the probe never reached does. A turn that
// ends with no tunnel is no miss: the second closes the grace without a pass.
func TestProviderIntentGraceOutlivesProbeMisses(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetProviderIntentShadowSampling(true)()
		ctx := t.Context()
		networkId := testingProviderIntentNetwork(ctx)
		clientId := testingProviderIntentUrlProvider(t, ctx, networkId)
		start := server.NowUtc().Add(time.Second).Truncate(time.Microsecond)

		connectProviderIntentAt(ctx, networkId, clientId, 24*time.Hour, start)
		// the first check requests probe priority, which makes the provider due
		checkTime := checkProviderIntentAt(ctx, networkId, clientId, start)
		connect.AssertEqual(t, testingProviderIntentProbePriority(ctx, clientId), true)

		claimAt := start
		for _, failure := range providerUrlProbeMissClasses {
			claimAt = claimAt.Add(10 * time.Minute)
			testingProviderIntentUrlTurn(t, ctx, clientId, claimAt, failure)
		}
		for checkTime.Before(start.Add(providerIntentGraceTimeout)) {
			checkTime = checkProviderIntentAt(ctx, networkId, clientId, *checkTime)
		}

		// the misses left no outcome for the eight-hour window to count
		healthCounts, _ := getProviderEgressHealthCountsSnapshot(ctx, []server.Id{clientId})
		if counts, ok := healthCounts[clientId]; ok {
			t.Fatalf("probe misses counted in the URL window: %+v", counts)
		}

		graceExtended := providerIntentAttemptsCounter.WithLabelValues(providerIntentEventGraceExtended)
		graceExtendedBefore := testutil.ToFloat64(graceExtended)
		extended := checkProviderIntentAt(ctx, networkId, clientId, *checkTime)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, *checkTime).Status, ProviderIntentStatusPending)
		connect.AssertEqual(t, extended.Equal(checkTime.Add(ProviderIntentGraceExtendTimeout)), true)
		connect.AssertEqual(t, testutil.ToFloat64(graceExtended), graceExtendedBefore+1)
		connect.AssertEqual(t, testingProviderIntentProbePriority(ctx, clientId), true)

		// the misses do not count: this is the first of the two probes on which
		// the trial may fail
		testingProviderIntentUrlTurn(t, ctx, clientId, extended.Add(-5*time.Minute), prober.FailureTunnel)
		extended = checkProviderIntentAt(ctx, networkId, clientId, *extended)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, *extended).Status, ProviderIntentStatusPending)

		testingProviderIntentUrlTurn(t, ctx, clientId, extended.Add(-5*time.Minute), prober.FailureTunnel)
		failedCheckTime := checkProviderIntentAt(ctx, networkId, clientId, *extended)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, *extended).Status.Failed(), true)
		connect.AssertEqual(t, failedCheckTime.Equal(start.Add(DefaultProviderIntentSettings().AttemptAllowance)), true)
	})
}

// The evidence counts each turn that is no probe miss once: a turn with no
// tunnel leaves a completed run alone, a measured one leaves a completed run
// and an outcome, and a miss is none.
func TestProviderIntentEvidenceCountsEachTurnOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := testingProviderIntentNetwork(ctx)
		clientId := testingProviderIntentUrlProvider(t, ctx, networkId)
		since := server.NowUtc().Add(time.Second).Truncate(time.Microsecond)
		now := since.Add(time.Hour)
		turns := []struct {
			failure      string
			measured     bool
			attemptCount int
		}{
			{prober.FailureNotMeasured, false, 0},
			{prober.FailureTunnel, false, 1},
			{"", true, 2},
			{ProbeRunBatchGuardClass, false, 2},
			{"", true, 3},
		}
		for i, turn := range turns {
			// each check of a pending trial makes the provider due again
			setProviderIntentProbePriority(ctx, clientId, since)
			claimAt := since.Add(time.Duration(i+1) * 10 * time.Minute)
			testingProviderIntentUrlTurn(t, ctx, clientId, claimAt, turn.failure)
			if turn.measured {
				testingProviderIntentUrlProbe(ctx, clientId, claimAt.Add(time.Minute), false)
			}
			evidence := getProviderIntentEvidence(ctx, clientId, since, now)
			if evidence.ProbeAttemptCount != turn.attemptCount {
				t.Fatalf("turn %d: attempts = %d, want %d", i+1, evidence.ProbeAttemptCount, turn.attemptCount)
			}
			connect.AssertEqual(t, evidence.ProbePassed, false)
		}
	})
}

// A qualified provider whose every turn since its last check was a probe miss
// keeps its qualification at the re-check, as one the probe did not reach
// does: a probe fault on the prober's own path never fails a qualified
// provider into the limit.
func TestProviderIntentRecheckOutlivesProbeMisses(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetProviderIntentShadowSampling(true)()
		ctx := t.Context()
		networkId := testingProviderIntentNetwork(ctx)
		clientId := testingProviderIntentUrlProvider(t, ctx, networkId)
		start := server.NowUtc().Add(time.Second).Truncate(time.Microsecond)

		connectProviderIntentAt(ctx, networkId, clientId, 24*time.Hour, start)
		checkTime := checkProviderIntentAt(ctx, networkId, clientId, start)
		// a measured pass in the grace qualifies the provider
		testingProviderIntentUrlProbe(ctx, clientId, start.Add(10*time.Minute), true)
		for checkTime.Before(start.Add(providerIntentGraceTimeout)) {
			checkTime = checkProviderIntentAt(ctx, networkId, clientId, *checkTime)
		}
		recheckTime := checkProviderIntentAt(ctx, networkId, clientId, *checkTime)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, *checkTime).Status, ProviderIntentStatusQualified)
		connect.AssertEqual(t, recheckTime.Equal(checkTime.Add(providerIntentRecheckTimeout)), true)

		// past its grace the provider is claimed on its own reliability history
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO client_connection_reliability_score (
						client_id,
						lookback_index,
						independent_reliability_score,
						independent_reliability_weight,
						reliability_score,
						reliability_weight
					)
					SELECT $1, lookback_index, 1, 1, 1, 1 FROM unnest($2::integer[]) AS lookback_index
				`,
				clientId,
				[]int{providerReliabilityWitnessLookbackIndex, providerIntentReliabilityLookbackIndex},
			))
		})
		claimAt := *checkTime
		for _, failure := range providerUrlProbeMissClasses {
			claimAt = claimAt.Add(30 * time.Minute)
			testingProviderIntentUrlTurn(t, ctx, clientId, claimAt, failure)
		}

		recheckPassed := providerIntentAttemptsCounter.WithLabelValues(providerIntentEventRecheckPassed)
		recheckPassedBefore := testutil.ToFloat64(recheckPassed)
		nextCheckTime := checkProviderIntentAt(ctx, networkId, clientId, *recheckTime)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, *recheckTime).Status, ProviderIntentStatusQualified)
		connect.AssertEqual(t, nextCheckTime.Equal(recheckTime.Add(providerIntentRecheckTimeout)), true)
		connect.AssertEqual(t, testutil.ToFloat64(recheckPassed), recheckPassedBefore+1)
	})
}
