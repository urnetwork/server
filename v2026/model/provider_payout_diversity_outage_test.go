// While payout group reads fail, as through a replica that lags or a database
// that refuses, the payout diversity rule keeps windows private and still
// refills them: an exit is grouped by the groups this process last read for
// it, else by its network, and an answer adds at most one exit whose groups
// this process has not read.
package model

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Ages every payout group this process read by age, as if it were read that
// long before: past PayoutGroupFreshMaxAge a draw reads its exits again.
func payoutOutageTestAgeReadGroups(age time.Duration) {
	payoutGroupCache.stateLock.Lock()
	defer payoutGroupCache.stateLock.Unlock()
	for clientId, entry := range payoutGroupCache.entries {
		entry.putTime = entry.putTime.Add(-age)
		payoutGroupCache.entries[clientId] = entry
	}
}

// Fails every payout group read from now until the test ends.
func payoutOutageTestFailReads(t testing.TB) {
	t.Helper()
	previous := readFindProviders2PayoutGroups
	t.Cleanup(func() { readFindProviders2PayoutGroups = previous })
	readFindProviders2PayoutGroups = func(context.Context, []server.Id) (map[server.Id]providerPayoutGroup, error) {
		return nil, errors.New("synthetic replica outage")
	}
}

// Asks FindProviders2 for the location for a window that holds
// windowDestinations and avoids excludeDestinations, as connect asks.
func payoutOutageTestFind(
	ctx context.Context,
	t testing.TB,
	locationId server.Id,
	excludeDestinations [][]server.Id,
	windowDestinations [][]server.Id,
) []*FindProvidersProvider {
	t.Helper()
	clientSession := testingCreateProviderSearchSession(ctx, session.NewByJwt(server.NewId(), server.NewId(), "payout-outage-test", false, false))
	result, err := FindProviders2(&FindProviders2Args{
		Specs:               []*ProviderSpec{{LocationId: &locationId}},
		ExcludeDestinations: excludeDestinations,
		WindowDestinations:  windowDestinations,
	}, clientSession)
	if err != nil || result == nil {
		t.Fatalf("find providers: %v", err)
	}
	assertEgressTestNoRepeats(t, result.Providers)
	return result.Providers
}

// The root cause: one failed read put every exit the request had not read,
// the window's included, in one group, so a window that held an exit gained
// none. The groups this process read before, past their fresh age and within
// their stale age, still hold when the reads fail: the window's exit keeps its
// fleet out, two networks whose claim wallet is one coldkey are still one
// party, and the pool's other exits are answered, with the one failed read
// counted.
func TestFindProviders2PayoutRuleGroupsByTheLastReadGroupsWhileReadsFail(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		locationId := server.NewId()
		fleetNetworkId := server.NewId()
		scores := []*ClientScore{}
		fleetClientIds := map[server.Id]bool{}
		for range 3 {
			score := payoutDiversityTestProvider(ctx, fleetNetworkId)
			fleetClientIds[score.ClientId] = true
			scores = append(scores, score)
		}
		coldkeyClientIds := map[server.Id]bool{}
		for range 2 {
			networkId := server.NewId()
			payoutDiversityTestColdkey(ctx, networkId, 0x6c)
			score := payoutDiversityTestProvider(ctx, networkId)
			coldkeyClientIds[score.ClientId] = true
			scores = append(scores, score)
		}
		otherClientIds := map[server.Id]bool{}
		for range 2 {
			score := payoutDiversityTestProvider(ctx, server.NewId())
			otherClientIds[score.ClientId] = true
			scores = append(scores, score)
		}
		windowScore := payoutDiversityTestProvider(ctx, fleetNetworkId)
		writePayoutDiversityTestPool(ctx, t, locationId, scores)
		windowDestinations := [][]server.Id{{windowScore.ClientId}}

		find := func() (fleetCount int, coldkeyCount int, otherCount int) {
			for _, provider := range payoutOutageTestFind(ctx, t, locationId, windowDestinations, windowDestinations) {
				switch {
				case fleetClientIds[provider.ClientId]:
					fleetCount += 1
				case coldkeyClientIds[provider.ClientId]:
					coldkeyCount += 1
				case otherClientIds[provider.ClientId]:
					otherCount += 1
				}
			}
			return
		}
		if fleetCount, coldkeyCount, otherCount := find(); fleetCount != 0 || coldkeyCount != 1 || otherCount != 2 {
			t.Fatalf("with reads, the answer holds %d fleet, %d coldkey and %d other exits, want 0, 1 and 2", fleetCount, coldkeyCount, otherCount)
		}

		// read past their fresh age, so the next draws read again, and fail
		payoutOutageTestAgeReadGroups(DefaultEgressIndexSettings().PayoutGroupFreshMaxAge + time.Minute)
		payoutOutageTestFailReads(t)
		unavailable := findProviders2PayoutGroupReads.WithLabelValues("unavailable")
		unavailableBefore := testutil.ToFloat64(unavailable)
		if fleetCount, coldkeyCount, otherCount := find(); fleetCount != 0 || coldkeyCount != 1 || otherCount != 2 {
			t.Errorf("with reads failing, the answer holds %d fleet, %d coldkey and %d other exits, want 0, 1 and 2", fleetCount, coldkeyCount, otherCount)
		}
		if failed := testutil.ToFloat64(unavailable) - unavailableBefore; failed != 1 {
			t.Errorf("the request counted %g failed reads, want 1", failed)
		}
	})
}

// The root cause: once the reads failed, the window's exits filled the group
// of unread exits, so the window gained no exit and its dying exit went
// unreplaced. A window of four exits this process read before the reads
// failed, the fourth dying, gains the exit of a pool it has not read, and the
// round's next answer one more, though not one of the network an earlier
// answer's score showed.
func TestFindProviders2PayoutRuleRefillsAWindowWhileReadsFail(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		windowDestinations := [][]server.Id{}
		for range 4 {
			windowDestinations = append(windowDestinations, []server.Id{payoutDiversityTestProvider(ctx, server.NewId()).ClientId})
		}
		// the window still holds its dying exit, and avoids it
		excludeDestinations := slices.Clone(windowDestinations)
		find := func(scores ...*ClientScore) []server.Id {
			locationId := server.NewId()
			writePayoutDiversityTestPool(ctx, t, locationId, scores)
			clientIds := []server.Id{}
			for _, provider := range payoutOutageTestFind(ctx, t, locationId, excludeDestinations, windowDestinations) {
				clientIds = append(clientIds, provider.ClientId)
				windowDestinations = append(windowDestinations, []server.Id{provider.ClientId})
				excludeDestinations = append(excludeDestinations, []server.Id{provider.ClientId})
			}
			return clientIds
		}
		// the process reads the window's exits while it can
		if clientIds := find(payoutDiversityTestProvider(ctx, server.NewId())); len(clientIds) != 1 {
			t.Fatalf("with reads, the window gained %d exits, want 1", len(clientIds))
		}

		payoutOutageTestFailReads(t)
		networkId := server.NewId()
		replacementScore := payoutDiversityTestProvider(ctx, networkId)
		if clientIds := find(replacementScore); !slices.Equal(clientIds, []server.Id{replacementScore.ClientId}) {
			t.Fatalf("the dying exit's replacement holds %d exits, want its pool's one", len(clientIds))
		}
		sameNetworkScore := payoutDiversityTestProvider(ctx, networkId)
		otherNetworkScore := payoutDiversityTestProvider(ctx, server.NewId())
		if clientIds := find(sameNetworkScore, otherNetworkScore); !slices.Equal(clientIds, []server.Id{otherNetworkScore.ClientId}) {
			t.Errorf("the round's next answer holds %d exits, want the one of another network than the window's", len(clientIds))
		}
	})
}
