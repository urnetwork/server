// Provider intent outages, end to end with real reliability scores: a provider
// that had passed comes back after an outage, and nobody else does. These tests
// use only what the release before the rule had, so they run against it too: the
// tests named Returns fail there.
package model

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// the presence of an intent connection, as connect sets it
const testingProviderIntentOutagePresenceTimeout = 6 * time.Minute

// One established public provider in a network of its own, whose one normal slot
// an ordinary client holds: a provider that fails is over the limit.
type testingProviderIntentOutageProvider struct {
	ctx               context.Context
	t                 testing.TB
	networkId         server.Id
	clientId          server.Id
	clientAddressHash [32]byte
}

func newTestingProviderIntentOutageProvider(ctx context.Context, t testing.TB, city *Location, index int, createTime time.Time) *testingProviderIntentOutageProvider {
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
			createTime.UTC(),
		))
	})
	return &testingProviderIntentOutageProvider{
		ctx:               ctx,
		t:                 t,
		networkId:         networkId,
		clientId:          clientId,
		clientAddressHash: clientAddressHash,
	}
}

// Keeps the provider connected over [start, end): it connects at the start, its
// blocks are `block`, its probes pass or fail as asked, every ten minutes past
// the hour, and its checks run when they are due, each on fresh scores. Ends
// early when a check turns it away. Returns the state it ends with.
func (self *testingProviderIntentOutageProvider) up(start time.Time, end time.Time, block ClientReliabilityStats, probePasses bool) *ProviderIntentState {
	AddClientReliabilityStatsRange(self.ctx, self.networkId, self.clientId, self.clientAddressHash, start, end.Add(-ReliabilityBlockDuration), &block)
	for probeTime := start.Add(10 * time.Minute); probeTime.Before(end); probeTime = probeTime.Add(30 * time.Minute) {
		testingProviderIntentUrlProbe(self.ctx, self.clientId, probeTime, probePasses)
	}
	result := connectProviderIntentAt(self.ctx, self.networkId, self.clientId, testingProviderIntentOutagePresenceTimeout, start)
	state := result.State
	checkTime := state.CheckTime
	if checkTime.Before(start) {
		// overdue: the connection starts the chain again
		checkTime = start
	}
	for state.Status != ProviderIntentStatusOverLimit && checkTime.Before(end) {
		observeProviderIntentAt(self.ctx, self.networkId, self.clientId, testingProviderIntentOutagePresenceTimeout, checkTime)
		UpdateClientReliabilityScores(self.ctx, checkTime, true)
		next := checkProviderIntentAt(self.ctx, self.networkId, self.clientId, checkTime)
		if next == nil {
			self.t.Fatalf("the check chain stopped at %s", checkTime)
		}
		state = self.state(checkTime)
		checkTime = *next
	}
	if state.Status != ProviderIntentStatusOverLimit {
		observeProviderIntentAt(self.ctx, self.networkId, self.clientId, testingProviderIntentOutagePresenceTimeout, end)
	}
	return state
}

func (self *testingProviderIntentOutageProvider) state(now time.Time) *ProviderIntentState {
	return getProviderIntentStateAt(self.ctx, self.networkId, self.clientId, now)
}

// Runs a test on a clock that ends at the last closed block, with the limit
// enforced at one normal client.
func runTestingProviderIntentOutage(t *testing.T, run func(ctx context.Context, t testing.TB, city *Location, closed time.Time)) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		city := egressTestCity(ctx, "Synthetic City", "Synthetic Region", "Synthetic Country", "zz")
		closed := server.NowUtc().Truncate(ReliabilityBlockDuration).Add(-ReliabilityBlockDuration)
		run(ctx, t, city, closed)
	})
}

// An outage that outlasts the record: the provider is let in for a trial, passes
// it, and stays qualified at the re-checks whose windows still reach the outage.
func TestProviderIntentOutageReturnsAfterALongOne(t *testing.T) {
	runTestingProviderIntentOutage(t, func(ctx context.Context, t testing.TB, city *Location, closed time.Time) {
		returnTime := closed.Add(-14 * time.Hour)
		downTime := returnTime.Add(-11 * time.Hour)
		startTime := downTime.Add(-14 * time.Hour)
		provider := newTestingProviderIntentOutageProvider(ctx, t, city, 0, startTime.Add(-48*time.Hour))
		// the 12 hours before the first trial count too
		AddClientReliabilityStatsRange(ctx, provider.networkId, provider.clientId, provider.clientAddressHash, startTime.Add(-13*time.Hour), startTime.Add(-ReliabilityBlockDuration), &providerIntentLoopValidBlock)
		connect.AssertEqual(t, provider.up(startTime, downTime, providerIntentLoopValidBlock, true).Status, ProviderIntentStatusQualified)

		// the re-checks come 4, 8 and 12 hours after the trial
		state := provider.up(returnTime, returnTime.Add(13*time.Hour+30*time.Minute), providerIntentLoopValidBlock, true)
		connect.AssertEqual(t, state.Status, ProviderIntentStatusQualified)
	})
}

// An outage that the record outlives: the overdue re-check does not turn the
// provider away before a network check had a chance.
func TestProviderIntentOutageReturnsAfterAShorterOne(t *testing.T) {
	runTestingProviderIntentOutage(t, func(ctx context.Context, t testing.TB, city *Location, closed time.Time) {
		returnTime := closed.Add(-14 * time.Hour)
		downTime := returnTime.Add(-5 * time.Hour)
		startTime := downTime.Add(-14 * time.Hour)
		provider := newTestingProviderIntentOutageProvider(ctx, t, city, 0, startTime.Add(-48*time.Hour))
		AddClientReliabilityStatsRange(ctx, provider.networkId, provider.clientId, provider.clientAddressHash, startTime.Add(-13*time.Hour), startTime.Add(-ReliabilityBlockDuration), &providerIntentLoopValidBlock)
		connect.AssertEqual(t, provider.up(startTime, downTime, providerIntentLoopValidBlock, true).Status, ProviderIntentStatusQualified)

		state := provider.up(returnTime, returnTime.Add(13*time.Hour+30*time.Minute), providerIntentLoopValidBlock, true)
		connect.AssertEqual(t, state.Status, ProviderIntentStatusQualified)
	})
}

// A second outage within a day of the first return counts as the same one,
// whether it strikes after the trial or in it.
func TestProviderIntentOutageReturnsAfterASecondOneOfTheDay(t *testing.T) {
	for _, c := range []struct {
		firstUp    time.Duration
		secondDown time.Duration
		reasonText string
	}{
		{4*time.Hour + 30*time.Minute, 3 * time.Hour, "after the trial"},
		{30 * time.Minute, 2 * time.Hour, "in the trial"},
		{30 * time.Minute, 8*time.Hour + 10*time.Minute, "in the trial, longer than a record lives"},
	} {
		t.Run(c.reasonText, func(t *testing.T) {
			runTestingProviderIntentOutage(t, func(ctx context.Context, t testing.TB, city *Location, closed time.Time) {
				secondReturnTime := closed.Add(-5 * time.Hour)
				secondDownTime := secondReturnTime.Add(-c.secondDown)
				returnTime := secondDownTime.Add(-c.firstUp)
				downTime := returnTime.Add(-11 * time.Hour)
				startTime := downTime.Add(-5 * time.Hour)
				provider := newTestingProviderIntentOutageProvider(ctx, t, city, 0, startTime.Add(-48*time.Hour))
				AddClientReliabilityStatsRange(ctx, provider.networkId, provider.clientId, provider.clientAddressHash, startTime.Add(-13*time.Hour), startTime.Add(-ReliabilityBlockDuration), &providerIntentLoopValidBlock)
				connect.AssertEqual(t, provider.up(startTime, downTime, providerIntentLoopValidBlock, true).Status, ProviderIntentStatusQualified)

				if state := provider.up(returnTime, secondDownTime, providerIntentLoopValidBlock, true); state.Status == ProviderIntentStatusOverLimit {
					t.Fatalf("turned away after the first outage")
				}
				state := provider.up(secondReturnTime, secondReturnTime.Add(4*time.Hour+30*time.Minute), providerIntentLoopValidBlock, true)
				connect.AssertEqual(t, state.Status, ProviderIntentStatusQualified)
			})
		})
	}
}

// Who does not come back: a provider that had failed before it went away, one
// whose network checks fail after it, one that is not steady after it, and one
// that was away for longer than an outage may last.
func TestProviderIntentOutageDoesNotLetOthersIn(t *testing.T) {
	flapping := providerIntentLoopFlappingBlock
	valid := providerIntentLoopValidBlock
	for _, c := range []struct {
		probesBefore bool
		down         time.Duration
		after        ClientReliabilityStats
		probesAfter  bool
		reasonText   string
	}{
		{false, 11 * time.Hour, valid, true, "failed before it went away"},
		{true, 11 * time.Hour, valid, false, "no network check passes after the return"},
		// a check passed before the outage and within the re-check's window
		{true, 3*time.Hour + 40*time.Minute, valid, false, "no network check passes after a shorter outage"},
		{true, 11 * time.Hour, flapping, true, "not steady after the return"},
		{true, 73 * time.Hour, valid, true, "away for over three days"},
	} {
		t.Run(c.reasonText, func(t *testing.T) {
			runTestingProviderIntentOutage(t, func(ctx context.Context, t testing.TB, city *Location, closed time.Time) {
				returnTime := closed.Add(-3 * time.Hour)
				downTime := returnTime.Add(-c.down)
				startTime := downTime.Add(-3 * time.Hour)
				provider := newTestingProviderIntentOutageProvider(ctx, t, city, 0, startTime.Add(-48*time.Hour))
				AddClientReliabilityStatsRange(ctx, provider.networkId, provider.clientId, provider.clientAddressHash, startTime.Add(-13*time.Hour), startTime.Add(-ReliabilityBlockDuration), &valid)
				before := provider.up(startTime, downTime, valid, c.probesBefore)
				connect.AssertEqual(t, before.Status == ProviderIntentStatusQualified, c.probesBefore)

				state := provider.up(returnTime, returnTime.Add(2*time.Hour+30*time.Minute), c.after, c.probesAfter)
				connect.AssertEqual(t, state.Status, ProviderIntentStatusOverLimit)
			})
		})
	}
}
