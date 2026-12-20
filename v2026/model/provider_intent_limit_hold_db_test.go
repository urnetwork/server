// The provider intent exemption loop, end to end with real reliability scores.
// Until 2026-12-19 the limit turned failed providers away and recorded the
// hold; no release records one any more, and a hold an earlier release
// recorded is judged until it ages out. These tests write such a hold as that
// release did.
package model

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The times of the loop. Attempt A fails at the end of its grace and the limit
// of an earlier release holds the provider off until attempt B, one allowance
// after A. B's grace ends
// one probe refresh before `recheck`, the first re-check of a provider that
// qualifies at the end of B's grace.
type providerIntentLoopTimeline struct {
	attemptA  time.Time
	graceEndA time.Time
	attemptB  time.Time
	graceEndB time.Time
	recheck   time.Time
}

func newProviderIntentLoopTimeline(recheck time.Time) *providerIntentLoopTimeline {
	graceEndB := recheck.Add(-providerIntentRecheckTimeout)
	attemptB := graceEndB.Add(-providerIntentGraceTimeout)
	attemptA := attemptB.Add(-DefaultProviderIntentSettings().AttemptAllowance)
	return &providerIntentLoopTimeline{
		attemptA:  attemptA,
		graceEndA: attemptA.Add(providerIntentGraceTimeout),
		attemptB:  attemptB,
		graceEndB: graceEndB,
		recheck:   recheck,
	}
}

// One provider of the loop and the address its reliability blocks are kept
// under.
type providerIntentLoopProvider struct {
	networkId         server.Id
	clientId          server.Id
	clientAddressHash [32]byte
}

// presence through a grace, as the connections of a client that stays connected
const providerIntentLoopPresenceTimeout = 2 * time.Hour

// Runs a provider through the loop up to the start of attempt B's grace, in a
// network of its own whose one normal slot an ordinary client holds. The
// provider is an established public provider, created two days before. Attempt
// A's probe fails, so A fails, and the hold an earlier release recorded for a
// provider failed with no normal slot free, from the end of A's grace until
// attempt B, is written to its state. Attempt B starts once the allowance
// passes; B's probe passes when `probePasses`. The caller writes the
// provider's reliability blocks.
func testingProviderIntentLoopProvider(
	ctx context.Context,
	t testing.TB,
	city *Location,
	index int,
	timeline *providerIntentLoopTimeline,
	probePasses bool,
) *providerIntentLoopProvider {
	networkId := testingProviderIntentNetwork(ctx)
	testingProviderIntentConnectedClient(ctx, networkId)
	clientId := server.NewId()
	clientAddressHash := testingConnectClientWithLocation(ctx, t, networkId, clientId, fmt.Sprintf("192.0.2.%d:0", 40+index), city)
	SetProvide(ctx, clientId, egressTestPublicAndNetwork)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_client SET create_time = $2 WHERE client_id = $1`,
			clientId,
			timeline.attemptA.Add(-48*time.Hour).UTC(),
		))
	})

	connectProviderIntentAt(ctx, networkId, clientId, providerIntentLoopPresenceTimeout, timeline.attemptA)
	testingProviderIntentUrlProbe(ctx, clientId, timeline.attemptA.Add(10*time.Minute), false)
	checkProviderIntentAt(ctx, networkId, clientId, timeline.graceEndA)
	failed := getProviderIntentStateAt(ctx, networkId, clientId, timeline.graceEndA)
	connect.AssertEqual(t, failed.Status, ProviderIntentStatusNormal)
	held := *failed
	held.Status = ProviderIntentStatusOverLimit
	held.LimitHolds = []ProviderIntentLimitHold{
		{StartTime: timeline.graceEndA, EndTime: timeline.attemptB},
	}
	testingSetProviderIntentState(t, ctx, networkId, clientId, &held, 0, timeline.graceEndA)

	result := connectProviderIntentAt(ctx, networkId, clientId, providerIntentLoopPresenceTimeout, timeline.attemptB)
	connect.AssertEqual(t, result.AttemptStarted, true)
	connect.AssertEqual(t, result.State.Status, ProviderIntentStatusPending)
	testingProviderIntentUrlProbe(ctx, clientId, timeline.attemptB.Add(10*time.Minute), probePasses)

	return &providerIntentLoopProvider{
		networkId:         networkId,
		clientId:          clientId,
		clientAddressHash: clientAddressHash,
	}
}

// Writes the provider's reliability blocks over [startTime, endTime], ends
// included.
func (self *providerIntentLoopProvider) addReliability(ctx context.Context, startTime time.Time, endTime time.Time, stats ClientReliabilityStats) {
	AddClientReliabilityStatsRange(ctx, self.networkId, self.clientId, self.clientAddressHash, startTime, endTime, &stats)
}

// A connected public provider's block: valid.
var providerIntentLoopValidBlock = ClientReliabilityStats{
	ConnectionEstablishedCount: 1,
	ProvideEnabledCount:        1,
	ReceiveMessageCount:        1,
}

// A provider that reconnects more than the allowance per block: invalid.
var providerIntentLoopFlappingBlock = ClientReliabilityStats{
	ConnectionNewCount:         ReliabilityAllowDisconnectCountPerBlock + 1,
	ConnectionEstablishedCount: 1,
	ProvideEnabledCount:        1,
	ReceiveMessageCount:        1,
}

// The provider's published 12 hour weight.
func (self *providerIntentLoopProvider) reliabilityWeight(ctx context.Context, t testing.TB) float64 {
	score, ok := GetAllClientReliabilityScores(ctx)[providerIntentReliabilityLookbackIndex][self.clientId]
	if !ok {
		t.Fatalf("no 12 hour score for the provider")
	}
	return score.IndependentReliabilityWeight
}

// The exemption loop. The limit of an earlier release turned a provider away
// for its whole allowance, and the 12 hour score counts that hold as
// unreliable time. Judged on the score, the provider failed the reliability
// floor at its next attempt and was turned away again, so it never qualified
// while its network stayed at the limit, however good it was. A provider valid
// whenever the limit let it in qualifies at its next attempt, and its
// re-check, whose window still holds the hold, passes.
func TestProviderIntentLimitHoldDoesNotFailAGoodProvider(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		city := egressTestCity(ctx, "Synthetic City", "Synthetic Region", "Synthetic Country", "zz")
		closed := server.NowUtc().Truncate(ReliabilityBlockDuration).Add(-ReliabilityBlockDuration)
		timeline := newProviderIntentLoopTimeline(closed)
		minimum := providerReliabilityMinimums()[providerIntentReliabilityLookbackIndex]

		provider := testingProviderIntentLoopProvider(ctx, t, city, 0, timeline, true)
		// valid whenever it was let in: up to the hold, and from attempt B on
		provider.addReliability(ctx, timeline.attemptA.Add(-24*time.Hour), timeline.graceEndA.Add(-ReliabilityBlockDuration), providerIntentLoopValidBlock)
		provider.addReliability(ctx, timeline.attemptB, timeline.recheck, providerIntentLoopValidBlock)

		holdExcused := providerIntentAttemptsCounter.WithLabelValues("hold_excused")
		holdExcusedBefore := testutil.ToFloat64(holdExcused)

		// at the end of B's grace the score counts the seven hour hold as
		// unreliable time: 301 valid blocks of 721
		UpdateClientReliabilityScores(ctx, timeline.graceEndB, true)
		weight := provider.reliabilityWeight(ctx, t)
		if minimum <= weight {
			t.Fatalf("the score does not count the hold against the provider: weight %g", weight)
		}

		checkTime := checkProviderIntentAt(ctx, provider.networkId, provider.clientId, timeline.graceEndB)
		state := getProviderIntentStateAt(ctx, provider.networkId, provider.clientId, timeline.graceEndB)
		if state.Status != ProviderIntentStatusQualified {
			t.Fatalf("a provider valid whenever the limit let it in was turned away again at its next attempt (12 hour weight %g): %s", weight, state.Status)
		}
		connect.AssertEqual(t, checkTime.Equal(timeline.recheck), true)
		connect.AssertEqual(t, testutil.ToFloat64(holdExcused), holdExcusedBefore+1)

		// qualified, it is exempt: its connections are let in at the full limit
		result := connectProviderIntentAt(ctx, provider.networkId, provider.clientId, providerIntentRecheckTimeout+time.Hour, timeline.graceEndB.Add(time.Minute))
		connect.AssertEqual(t, result.State.Status, ProviderIntentStatusQualified)

		// the re-check's window still holds five of the seven hours of the
		// hold, and the provider stays qualified
		UpdateClientReliabilityScores(ctx, timeline.recheck, true)
		weight = provider.reliabilityWeight(ctx, t)
		if minimum <= weight {
			t.Fatalf("the score does not count the hold against the provider: weight %g", weight)
		}
		checkTime = checkProviderIntentAt(ctx, provider.networkId, provider.clientId, timeline.recheck)
		state = getProviderIntentStateAt(ctx, provider.networkId, provider.clientId, timeline.recheck)
		connect.AssertEqual(t, state.Status, ProviderIntentStatusQualified)
		connect.AssertEqual(t, checkTime.Equal(timeline.recheck.Add(providerIntentRecheckTimeout)), true)
		connect.AssertEqual(t, testutil.ToFloat64(holdExcused), holdExcusedBefore+2)
	})
}

// The hold excuses no provider that really is untested or unreliable. After
// the same hold, a provider whose probe fails in its next grace, and one valid
// for only half of the time the limit let it in (absent on its own, then
// reconnecting more than once a block), fail their next trial, and their
// connections are let in all the same.
func TestProviderIntentLimitHoldStillFailsUntestedAndUnreliableProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		city := egressTestCity(ctx, "Synthetic City", "Synthetic Region", "Synthetic Country", "zz")
		closed := server.NowUtc().Truncate(ReliabilityBlockDuration).Add(-ReliabilityBlockDuration)
		timeline := newProviderIntentLoopTimeline(closed)

		untested := testingProviderIntentLoopProvider(ctx, t, city, 0, timeline, false)
		untested.addReliability(ctx, timeline.attemptA.Add(-24*time.Hour), timeline.graceEndA.Add(-ReliabilityBlockDuration), providerIntentLoopValidBlock)
		untested.addReliability(ctx, timeline.attemptB, timeline.recheck, providerIntentLoopValidBlock)

		// of the 301 blocks the limit let it in for, 151 valid (0.50)
		unreliable := testingProviderIntentLoopProvider(ctx, t, city, 1, timeline, true)
		unreliable.addReliability(ctx, timeline.attemptA.Add(-24*time.Hour), timeline.graceEndA.Add(-2*time.Hour-ReliabilityBlockDuration), providerIntentLoopValidBlock)
		unreliable.addReliability(ctx, timeline.attemptB, timeline.attemptB.Add(30*time.Minute), providerIntentLoopValidBlock)
		unreliable.addReliability(ctx, timeline.attemptB.Add(31*time.Minute), timeline.recheck, providerIntentLoopFlappingBlock)

		UpdateClientReliabilityScores(ctx, timeline.graceEndB, true)
		for _, provider := range []*providerIntentLoopProvider{untested, unreliable} {
			checkTime := checkProviderIntentAt(ctx, provider.networkId, provider.clientId, timeline.graceEndB)
			state := getProviderIntentStateAt(ctx, provider.networkId, provider.clientId, timeline.graceEndB)
			connect.AssertEqual(t, state.Status, ProviderIntentStatusNormal)
			// the next attempt waits a full allowance from attempt B
			connect.AssertEqual(t, checkTime.Equal(timeline.attemptB.Add(DefaultProviderIntentSettings().AttemptAllowance)), true)
			result := connectProviderIntentAt(ctx, provider.networkId, provider.clientId, providerIntentLoopPresenceTimeout, timeline.graceEndB.Add(20*time.Minute))
			connect.AssertEqual(t, result.State.Status, ProviderIntentStatusNormal)
			connect.AssertEqual(t, CanConnectNetworkPeer(ctx, provider.clientId, true), true)
		}
	})
}
