// Declared providers and the network's client limit (owner decision
// 2026-12-19): a client with a live intent connection never counts toward the
// limit and is never refused by it, whatever its qualification, while an
// ordinary client over the limit still is. Before, a client that failed
// qualification took a normal slot when one was free and was over the limit
// otherwise, and the limit closed its connections.
package model

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// A provider whose trial fails at the end of its grace, in a network whose one
// normal slot an ordinary client holds, stays exempt: the check does not put
// it over the limit, the normal count leaves it out, its connections and its
// next dial are let in, and an ordinary client is still refused.
func TestProviderIntentFailedProviderStaysExemptOverTheClientLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)
		// the one normal slot is taken
		testingProviderIntentConnectedClient(ctx, networkId)
		providerId := testingProviderIntentConnectedClient(ctx, networkId)
		SetProvide(ctx, providerId, map[ProvideMode][]byte{ProvideModePublic: make([]byte, 32)})
		start := server.NowUtc().Truncate(time.Microsecond)
		presenceTimeout := 24 * time.Hour

		connectProviderIntentAt(ctx, networkId, providerId, presenceTimeout, start)
		checkTime := checkProviderIntentAt(ctx, networkId, providerId, start)
		for checkTime.Before(start.Add(providerIntentGraceTimeout)) {
			checkTime = checkProviderIntentAt(ctx, networkId, providerId, *checkTime)
		}
		testingProviderIntentUrlProbe(ctx, providerId, start.Add(10*time.Minute), false)
		failTime := *checkTime
		checkProviderIntentAt(ctx, networkId, providerId, failTime)

		state := getProviderIntentStateAt(ctx, networkId, providerId, failTime)
		if !state.Status.Failed() {
			t.Fatalf("the trial did not fail: %s", state.Status)
		}
		if state.Status == ProviderIntentStatusOverLimit {
			t.Fatal("the check put a failed provider over the client limit")
		}
		normalCount, providerIntentCount := getNetworkConnectedClientCountsAt(ctx, networkId, failTime)
		connect.AssertEqual(t, normalCount, 1)
		connect.AssertEqual(t, providerIntentCount, 1)
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, providerId, true), true)

		// the provider's next dial is let in too
		result := connectProviderIntentAt(ctx, networkId, providerId, presenceTimeout, failTime.Add(20*time.Minute))
		if result.State.Status == ProviderIntentStatusOverLimit {
			t.Fatal("a dial put a failed provider over the client limit")
		}
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, providerId, true), true)

		// an ordinary client over the limit is still refused
		ordinaryId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), ordinaryId, "synthetic", "synthetic")
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, ordinaryId, false), false)
	})
}

// Every qualification status is exempt while the client's intent connection
// is live, the over limit status an earlier release wrote included: a network
// at its limit counts only its ordinary client, and lets every declared
// provider connect. Without a live intent connection the same clients count.
func TestProviderIntentEveryStatusIsExemptFromTheClientLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc().Truncate(time.Microsecond)
		presenceTimeout := 5 * time.Minute
		allowance := DefaultProviderIntentSettings().AttemptAllowance

		testingProviderIntentConnectedClient(ctx, networkId)
		statuses := []ProviderIntentStatus{
			ProviderIntentStatusPending,
			ProviderIntentStatusQualified,
			ProviderIntentStatusNormal,
			ProviderIntentStatusOverLimit,
		}
		providerIds := []server.Id{}
		for _, status := range statuses {
			providerId := testingProviderIntentConnectedClient(ctx, networkId)
			testingSetProviderIntentState(t, ctx, networkId, providerId, &ProviderIntentState{
				Status:       status,
				AttemptTime:  now,
				GraceEndTime: now.Add(providerIntentGraceTimeout),
				CheckTime:    now.Add(allowance),
			}, presenceTimeout, now)
			providerIds = append(providerIds, providerId)
		}

		normalCount, providerIntentCount := getNetworkConnectedClientCountsAt(ctx, networkId, now)
		connect.AssertEqual(t, normalCount, 1)
		connect.AssertEqual(t, providerIntentCount, len(statuses))
		for i, providerId := range providerIds {
			if !CanConnectNetworkPeer(ctx, providerId, true) {
				t.Fatalf("a declared provider %s was refused at the client limit", statuses[i])
			}
			// a dial of each provider at the limit leaves it exempt
			result := connectProviderIntentAt(ctx, networkId, providerId, presenceTimeout, now.Add(time.Minute))
			if result.State.Status == ProviderIntentStatusOverLimit && statuses[i] != ProviderIntentStatusOverLimit {
				t.Fatalf("a dial put a declared provider %s over the client limit", statuses[i])
			}
		}
		normalCount, providerIntentCount = getNetworkConnectedClientCountsAt(ctx, networkId, now.Add(time.Minute))
		connect.AssertEqual(t, normalCount, 1)
		connect.AssertEqual(t, providerIntentCount, len(statuses))

		// without a live intent connection every one of them counts
		later := now.Add(time.Minute + presenceTimeout + time.Second)
		normalCount, providerIntentCount = getNetworkConnectedClientCountsAt(ctx, networkId, later)
		connect.AssertEqual(t, normalCount, 1+len(statuses))
		connect.AssertEqual(t, providerIntentCount, 0)
	})
}
