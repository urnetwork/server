// What a payout rule draw costs beside the pool's own draw, without a
// database: a prune finds the full networks from the keys held, and leaves
// out exactly the candidates their group keys would.
package model

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The root cause (the 12-13 nightly's CPU step on the edge proxies): every
// draw of a request after its first pruned the whole pool, and grouped each
// candidate the rule had not read by building its network's key, a slice and
// two strings a candidate a prune, which is most of a pool on every draw. A
// prune now allocates the same for a pool of 2,000 as for one of 100.
func TestFindProviders2PayoutRulePruneAllocatesNothingPerCandidate(t *testing.T) {
	payoutGroupCache.clear()
	t.Cleanup(payoutGroupCache.clear)
	previous := readFindProviders2PayoutGroups
	t.Cleanup(func() { readFindProviders2PayoutGroups = previous })
	clientNetworkIds := map[server.Id]server.Id{}
	readFindProviders2PayoutGroups = func(_ context.Context, clientIds []server.Id) (map[server.Id]providerPayoutGroup, error) {
		groups := map[server.Id]providerPayoutGroup{}
		for _, clientId := range clientIds {
			networkId, ok := clientNetworkIds[clientId]
			if !ok {
				networkId = server.NewId()
				clientNetworkIds[clientId] = networkId
			}
			groups[clientId] = providerPayoutGroup{networkId: networkId, keys: []string{"network:" + networkId.String()}}
		}
		return groups, nil
	}
	args := &FindProviders2Args{}
	for range 6 {
		args.WindowDestinations = append(args.WindowDestinations, []server.Id{server.NewId()})
	}
	// one candidate, whichever the pool yields first
	draw := func(pool map[server.Id]*ClientScore, n int) []server.Id {
		for clientId := range pool {
			return []server.Id{clientId}
		}
		return nil
	}
	allocations := func(poolSize int) float64 {
		candidates := map[server.Id]*ClientScore{}
		networkId := server.Id{}
		for i := range poolSize {
			if i%5 == 0 {
				networkId = server.NewId()
			}
			clientId := server.NewId()
			clientNetworkIds[clientId] = networkId
			candidates[clientId] = &ClientScore{ClientId: clientId, NetworkId: networkId}
		}
		rule := newFindProviders2PayoutRule(context.Background(), DefaultEgressIndexSettings(), args, server.Id{}, map[server.Id]bool{})
		// the first draw reads the window; the later ones prune
		rule.draw(nil, candidates, 1, draw)
		return testing.AllocsPerRun(20, func() {
			rule.draw(nil, candidates, 1, draw)
		})
	}
	small, large := allocations(100), allocations(2000)
	if 50 < large-small {
		t.Fatalf("a draw from a pool of 2000 took %.0f allocations, %.0f more than from a pool of 100", large, large-small)
	}
}

// The networks a prune finds full are exactly those whose group key, built as
// a read or an unread exit's, the held counts fill.
func TestFindProviders2PayoutRuleFullNetworksMatchTheirGroupKeys(t *testing.T) {
	// A fixed seed makes every generated set of held counts reproducible.
	random := rand.New(rand.NewPCG(1213, 20261215))
	for trial := range 500 {
		settings := DefaultEgressIndexSettings()
		settings.MaxProvidersPerPayoutGroup = 1 + random.IntN(3)
		settings.PayoutGroupUnverifiedMaxCount = random.IntN(3)
		settings.PayoutGroupUnverifiedWindowMaxCount = random.IntN(4)
		networkIds := make([]server.Id, 1+random.IntN(12))
		for i := range networkIds {
			networkIds[i] = server.NewId()
		}
		heldCounts := map[string]int{}
		for _, networkId := range networkIds {
			if random.IntN(3) != 0 {
				heldCounts["network:"+networkId.String()] = 1 + random.IntN(4)
			}
		}
		for range random.IntN(6) {
			heldCounts[fmt.Sprintf("coldkey:%02x", random.IntN(8))] = 1 + random.IntN(4)
			heldCounts["client:"+server.NewId().String()] = 1 + random.IntN(4)
		}
		heldCounts[providerPayoutGroupUnverifiedKey] = random.IntN(4)
		heldCounts[providerPayoutGroupUnverifiedWindowKey] = random.IntN(4)
		heldCounts["network:not-an-id"] = 9
		// another spelling of a network's id is not its group key
		heldCounts["network:"+strings.ToUpper(networkIds[0].String())] = 9
		rule := newFindProviders2PayoutRule(context.Background(), settings, &FindProviders2Args{}, server.Id{}, map[server.Id]bool{})
		fullNetworkIds := rule.fullNetworkIds(heldCounts)
		for _, networkId := range networkIds {
			key := "network:" + networkId.String()
			want := settings.payoutGroupMaxCount(key) <= heldCounts[key]
			if fullNetworkIds[networkId] != want {
				t.Fatalf("trial %d: network held %d of %d is full=%t, want %t",
					trial, heldCounts[key], settings.payoutGroupMaxCount(key), fullNetworkIds[networkId], want)
			}
		}
		if len(fullNetworkIds) > len(networkIds) {
			t.Fatalf("trial %d: %d full networks of %d", trial, len(fullNetworkIds), len(networkIds))
		}
	}
}
