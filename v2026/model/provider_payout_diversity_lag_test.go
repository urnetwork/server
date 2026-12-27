// An exit the payout group read holds no row for, as a replica that lags
// behind a new client reads it, is grouped as one whose read failed; and while
// reads fail, a window's own exits whose groups this process has not read
// count toward the unverified exits it may hold, so an outage cannot add such
// an exit in every answer.
package model

import (
	"context"
	"slices"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The root cause: a read that succeeded without an exit's network_client
// row grouped the exit alone, with no network and no unverified bound, so an
// answer held every exit of a network whose rows the replica had not caught
// up to. Of three exits of one network whose rows the read lacks, the answer
// holds one, as of three exits of a network whose rows it has.
func TestFindProviders2PayoutRuleGroupsAnExitWithoutARowByItsNetwork(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		laggingClientIds := map[server.Id]bool{}
		previous := readFindProviders2PayoutGroups
		t.Cleanup(func() { readFindProviders2PayoutGroups = previous })
		// the replica holds no row for the lagging clients yet
		readFindProviders2PayoutGroups = func(ctx context.Context, clientIds []server.Id) (map[server.Id]providerPayoutGroup, error) {
			clientPayoutGroups, err := previous(ctx, clientIds)
			for clientId := range laggingClientIds {
				delete(clientPayoutGroups, clientId)
			}
			return clientPayoutGroups, err
		}
		find := func(networkId server.Id, lagging bool) int {
			scores := []*ClientScore{}
			for range 3 {
				score := payoutDiversityTestProvider(ctx, networkId)
				if lagging {
					laggingClientIds[score.ClientId] = true
				}
				scores = append(scores, score)
			}
			locationId := server.NewId()
			writePayoutDiversityTestPool(ctx, t, locationId, scores)
			return len(payoutOutageTestFind(ctx, t, locationId, nil, nil))
		}

		if count := find(server.NewId(), false); count != 1 {
			t.Errorf("the answer holds %d of three exits of a network whose rows the read has, want 1", count)
		}
		if count := find(server.NewId(), true); count != 1 {
			t.Errorf("the answer holds %d of three exits of a network whose rows the read lacks, want 1", count)
		}
	})
}

// The root cause: while reads failed, only an answer's own exits joined the
// unverified group, never the window's, so every answer of an outage added an
// exit of an unverified party however many the window held, and a party whose
// networks share a wallet could take a slot in each. The window's own count
// now: the window gains such an exit an answer while it holds fewer than two,
// then none, while an exit this process read before the reads failed still
// joins.
func TestFindProviders2PayoutRuleBoundsTheUnverifiedExitsOfAWindow(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		readScore := payoutDiversityTestProvider(ctx, server.NewId())
		readLocationId := server.NewId()
		writePayoutDiversityTestPool(ctx, t, readLocationId, []*ClientScore{readScore})
		// the process reads this exit while it can
		if providers := payoutOutageTestFind(ctx, t, readLocationId, nil, nil); len(providers) != 1 {
			t.Fatalf("with reads, the answer holds %d exits, want 1", len(providers))
		}

		payoutOutageTestFailReads(t)
		windowDestinations := [][]server.Id{}
		find := func(scores ...*ClientScore) []server.Id {
			locationId := server.NewId()
			writePayoutDiversityTestPool(ctx, t, locationId, scores)
			clientIds := []server.Id{}
			for _, provider := range payoutOutageTestFind(ctx, t, locationId, windowDestinations, windowDestinations) {
				clientIds = append(clientIds, provider.ClientId)
				windowDestinations = append(windowDestinations, []server.Id{provider.ClientId})
			}
			return clientIds
		}
		for answer := range 2 {
			if clientIds := find(payoutDiversityTestProvider(ctx, server.NewId()), payoutDiversityTestProvider(ctx, server.NewId())); len(clientIds) != 1 {
				t.Fatalf("answer %d of the outage holds %d exits of unverified parties, want 1", answer+1, len(clientIds))
			}
		}
		unreadScore := payoutDiversityTestProvider(ctx, server.NewId())
		if clientIds := find(readScore, unreadScore); !slices.Equal(clientIds, []server.Id{readScore.ClientId}) {
			t.Errorf("with the window holding two exits of unverified parties, the answer holds %d exits, want only the one this process read", len(clientIds))
		}
	})
}
