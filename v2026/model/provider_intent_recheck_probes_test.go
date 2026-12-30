// One failed probe does not end a provider's qualification at its re-check.
// These tests use only what the release before the rule had, so they run
// against it too, and fail there at the re-check.
package model

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Qualifies a public provider with a passing probe in its grace, in a network
// of its own whose one normal slot an ordinary client holds, and returns the
// time of its first re-check.
func testingProviderIntentToRecheck(t testing.TB, ctx context.Context) (networkId server.Id, clientId server.Id, recheckTime time.Time) {
	t.Helper()
	networkId = testingProviderIntentNetwork(ctx)
	testingProviderIntentConnectedClient(ctx, networkId)
	clientId = testingProviderIntentConnectedClient(ctx, networkId)
	SetProvide(ctx, clientId, map[ProvideMode][]byte{ProvideModePublic: make([]byte, 32)})
	start := server.NowUtc().Truncate(time.Microsecond)
	graceEndTime := start.Add(providerIntentGraceTimeout)

	connectProviderIntentAt(ctx, networkId, clientId, 24*time.Hour, start)
	testingProviderIntentUrlProbe(ctx, clientId, start.Add(10*time.Minute), true)
	checkTime := checkProviderIntentAt(ctx, networkId, clientId, start)
	for checkTime.Before(graceEndTime) {
		checkTime = checkProviderIntentAt(ctx, networkId, clientId, *checkTime)
	}
	recheckTime = *checkProviderIntentAt(ctx, networkId, clientId, graceEndTime)
	connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, graceEndTime).Status, ProviderIntentStatusQualified)
	connect.AssertEqual(t, recheckTime.Equal(graceEndTime.Add(providerIntentRecheckTimeout)), true)
	return
}

// A qualified provider whose only probe in the re-check's window failed is not
// judged on it: it stays qualified and exempt for half an hour, and the pass of
// the next probe keeps it so for a whole refresh. Judged on the one probe, a
// provider that passes most of its probes was turned away by the limit for the
// whole allowance after a single failure.
func TestProviderIntentRecheckOutlivesOneFailedProbe(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetProviderIntentShadowSampling(true)()
		ctx := t.Context()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		recheckExtended := providerIntentAttemptsCounter.WithLabelValues("recheck_extended")
		recheckExtendedBefore := testutil.ToFloat64(recheckExtended)
		recheckFailed := providerIntentAttemptsCounter.WithLabelValues(providerIntentEventRecheckFailed)
		recheckFailedBefore := testutil.ToFloat64(recheckFailed)

		networkId, clientId, recheckTime := testingProviderIntentToRecheck(t, ctx)
		testingProviderIntentUrlProbe(ctx, clientId, recheckTime.Add(-10*time.Minute), false)
		extendedTime := checkProviderIntentAt(ctx, networkId, clientId, recheckTime)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, recheckTime).Status, ProviderIntentStatusQualified)
		connect.AssertEqual(t, extendedTime.Equal(recheckTime.Add(30*time.Minute)), true)
		connect.AssertEqual(t, testutil.ToFloat64(recheckExtended), recheckExtendedBefore+1)

		testingProviderIntentUrlProbe(ctx, clientId, recheckTime.Add(14*time.Minute), true)
		nextRecheckTime := checkProviderIntentAt(ctx, networkId, clientId, *extendedTime)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, *extendedTime).Status, ProviderIntentStatusQualified)
		connect.AssertEqual(t, nextRecheckTime.Equal(extendedTime.Add(providerIntentRecheckTimeout)), true)
		connect.AssertEqual(t, testutil.ToFloat64(recheckFailed), recheckFailedBefore)
	})
}

// The extension ends the qualification unless a probe passed: on a second
// failed probe, and also when no other probe came. In the last case the failed
// probe is older than one refresh by the end of the extension. Read as a window
// without probes, which is neutral, it would have passed the provider without
// any evidence.
func TestProviderIntentExtendedRecheckNeedsAPassingProbe(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetProviderIntentShadowSampling(true)()
		ctx := t.Context()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		for _, c := range []struct {
			// the failed probes, from the time of the re-check
			failedAts  []time.Duration
			reasonText string
		}{
			{[]time.Duration{-10 * time.Minute, 14 * time.Minute}, "a second failed probe"},
			{[]time.Duration{-10 * time.Minute}, "no further probe"},
			{[]time.Duration{-providerIntentRecheckTimeout + 5*time.Minute}, "a failed probe that is older than a refresh at the end"},
		} {
			networkId, clientId, recheckTime := testingProviderIntentToRecheck(t, ctx)
			for _, failedAt := range c.failedAts {
				testingProviderIntentUrlProbe(ctx, clientId, recheckTime.Add(failedAt), false)
			}
			extendedTime := checkProviderIntentAt(ctx, networkId, clientId, recheckTime)
			if status := getProviderIntentStateAt(ctx, networkId, clientId, recheckTime).Status; status != ProviderIntentStatusQualified {
				t.Fatalf("%s: %s at the re-check, want qualified", c.reasonText, status)
			}
			connect.AssertEqual(t, extendedTime.Equal(recheckTime.Add(30*time.Minute)), true)

			nextAttemptTime := checkProviderIntentAt(ctx, networkId, clientId, *extendedTime)
			if status := getProviderIntentStateAt(ctx, networkId, clientId, *extendedTime).Status; status != ProviderIntentStatusOverLimit {
				t.Fatalf("%s: %s after the extension, want over the limit", c.reasonText, status)
			}
			// the allowance runs from the re-check, not from the extension
			connect.AssertEqual(t, nextAttemptTime.Equal(recheckTime.Add(DefaultProviderIntentSettings().AttemptAllowance)), true)
		}
	})
}
