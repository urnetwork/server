// One failed probe does not end a provider intent trial.
package model

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// One measured URL turn as production leaves it: a completed run of an issued
// claim, and the outcome the ingest stores for it.
func testingProviderIntentMeasuredTurn(t testing.TB, ctx context.Context, clientId server.Id, claimAt time.Time, passed bool) {
	t.Helper()
	testingProviderIntentUrlTurn(t, ctx, clientId, claimAt, "")
	testingProviderIntentUrlProbe(ctx, clientId, claimAt.Add(time.Minute), passed)
}

// Runs the trial of a public provider, in a network whose one normal slot an
// ordinary client holds, to the end of its grace. The prober reaches the
// provider once, ten minutes before the end, and that probe fails.
func testingProviderIntentLateFailedProbe(t testing.TB, ctx context.Context, networkId server.Id) (clientId server.Id, start time.Time, nextCheckTime time.Time) {
	t.Helper()
	testingProviderIntentConnectedClient(ctx, networkId)
	clientId = testingProviderIntentUrlProvider(t, ctx, networkId)
	start = server.NowUtc().Add(time.Second).Truncate(time.Microsecond)
	graceEndTime := start.Add(providerIntentGraceTimeout)

	connectProviderIntentAt(ctx, networkId, clientId, 24*time.Hour, start)
	checkTime := checkProviderIntentAt(ctx, networkId, clientId, start)
	testingProviderIntentMeasuredTurn(t, ctx, clientId, graceEndTime.Add(-10*time.Minute), false)
	for checkTime.Before(graceEndTime) {
		checkTime = checkProviderIntentAt(ctx, networkId, clientId, *checkTime)
	}
	return clientId, start, *checkProviderIntentAt(ctx, networkId, clientId, graceEndTime)
}

// A provider the prober reached once in its grace, late, and whose one probe
// failed is not judged on that probe. It stays pending and exempt, the prober
// is asked for another, and the pass of that one qualifies it. Judged on the
// first probe alone, a provider that passes most of its probes lost its trial
// to a single failure and was held to the limit for the whole allowance.
func TestProviderIntentTrialOutlivesOneFailedProbe(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetProviderIntentShadowSampling(true)()
		ctx := t.Context()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)
		// its own event, apart from the trials no probe has reached: those show a
		// probe fault
		graceExtended := providerIntentAttemptsCounter.WithLabelValues(providerIntentEventGraceExtended)
		graceExtendedBefore := testutil.ToFloat64(graceExtended)
		probeAwaited := providerIntentAttemptsCounter.WithLabelValues("probe_awaited")
		probeAwaitedBefore := testutil.ToFloat64(probeAwaited)

		clientId, start, extended := testingProviderIntentLateFailedProbe(t, ctx, networkId)
		graceEndTime := start.Add(providerIntentGraceTimeout)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, graceEndTime).Status, ProviderIntentStatusPending)
		connect.AssertEqual(t, extended.Equal(graceEndTime.Add(ProviderIntentGraceExtendTimeout)), true)
		connect.AssertEqual(t, testutil.ToFloat64(probeAwaited), probeAwaitedBefore+1)
		connect.AssertEqual(t, testutil.ToFloat64(graceExtended), graceExtendedBefore)

		// the check at the end of the grace made the provider due again at once
		testingProviderIntentMeasuredTurn(t, ctx, clientId, graceEndTime.Add(time.Minute), true)
		recheckTime := checkProviderIntentAt(ctx, networkId, clientId, extended)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, extended).Status, ProviderIntentStatusQualified)
		connect.AssertEqual(t, recheckTime.Equal(extended.Add(providerIntentRecheckTimeout)), true)
	})
}

// The second failed probe ends the trial: the provider is over the limit, and
// its next attempt waits one allowance from the start of this one, not from
// the extension.
func TestProviderIntentTrialFailsOnItsSecondFailedProbe(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetProviderIntentShadowSampling(true)()
		ctx := t.Context()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)

		clientId, start, extended := testingProviderIntentLateFailedProbe(t, ctx, networkId)
		graceEndTime := start.Add(providerIntentGraceTimeout)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, graceEndTime).Status, ProviderIntentStatusPending)

		testingProviderIntentMeasuredTurn(t, ctx, clientId, graceEndTime.Add(time.Minute), false)
		failedCheckTime := checkProviderIntentAt(ctx, networkId, clientId, extended)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, extended).Status, ProviderIntentStatusOverLimit)
		connect.AssertEqual(t, failedCheckTime.Equal(start.Add(DefaultProviderIntentSettings().AttemptAllowance)), true)
		connect.AssertEqual(t, testingProviderIntentProbePriority(ctx, clientId), false)
	})
}
