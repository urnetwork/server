// The payout diversity rule's draws without a database: a party that holds
// most of a pool keeps one slot while the pool's other parties fill the rest,
// within the draws the settings allow; the caller's own exits are drawn
// without limit; and a level the rule left short reports what it kept out.
package model

import (
	"context"
	"slices"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A pool whose candidates a draw takes in the order they were added, as a draw
// that ranks the first ones best would, and a group read that answers each
// candidate's network.
type payoutRuleTestPool struct {
	clientScores     map[server.Id]*ClientScore
	orderedClientIds []server.Id
}

func newPayoutRuleTestPool(t *testing.T) *payoutRuleTestPool {
	self := &payoutRuleTestPool{
		clientScores: map[server.Id]*ClientScore{},
	}
	previous := readFindProviders2PayoutGroups
	t.Cleanup(func() { readFindProviders2PayoutGroups = previous })
	readFindProviders2PayoutGroups = func(_ context.Context, clientIds []server.Id) (map[server.Id]providerPayoutGroup, error) {
		clientPayoutGroups := map[server.Id]providerPayoutGroup{}
		for _, clientId := range clientIds {
			if clientScore := self.clientScores[clientId]; clientScore != nil {
				clientPayoutGroups[clientId] = providerPayoutGroup{
					networkId: clientScore.NetworkId,
					keys:      []string{"network:" + clientScore.NetworkId.String()},
				}
			}
		}
		return clientPayoutGroups, nil
	}
	return self
}

// Adds n candidates of the network, in the draw's order.
func (self *payoutRuleTestPool) add(networkId server.Id, n int) []server.Id {
	clientIds := []server.Id{}
	for range n {
		clientId := server.NewId()
		self.clientScores[clientId] = &ClientScore{ClientId: clientId, NetworkId: networkId}
		self.orderedClientIds = append(self.orderedClientIds, clientId)
		clientIds = append(clientIds, clientId)
	}
	return clientIds
}

func (self *payoutRuleTestPool) draw(candidateClientScores map[server.Id]*ClientScore, n int) []server.Id {
	drawnClientIds := []server.Id{}
	for _, clientId := range self.orderedClientIds {
		if n <= len(drawnClientIds) {
			break
		}
		if _, ok := candidateClientScores[clientId]; ok {
			drawnClientIds = append(drawnClientIds, clientId)
		}
	}
	return drawnClientIds
}

// Six exits of a fleet's network rank first and three exits of their own
// after them. A draw for four keeps one fleet exit and, drawing again, the
// three others, so a level asked for six is short two that the rule kept
// out. With one draw allowed it keeps the fleet exit alone, and of the five
// it is short, the rule kept out the three fleet exits it drew. Either way
// the pool is left as it was.
func TestFindProviders2PayoutRuleDrawsPastAPartyThatHoldsThePool(t *testing.T) {
	pool := newPayoutRuleTestPool(t)
	fleetClientIds := pool.add(server.NewId(), 6)
	otherClientIds := slices.Concat(pool.add(server.NewId(), 1), pool.add(server.NewId(), 1), pool.add(server.NewId(), 1))

	for _, c := range []struct {
		drawMaxCount  int
		want          []server.Id
		wantShortfall int
	}{
		{drawMaxCount: 4, want: append([]server.Id{fleetClientIds[0]}, otherClientIds...), wantShortfall: 2},
		{drawMaxCount: 1, want: []server.Id{fleetClientIds[0]}, wantShortfall: 3},
	} {
		settings := DefaultEgressIndexSettings()
		settings.PayoutGroupDrawMaxCount = c.drawMaxCount
		rule := newFindProviders2PayoutRule(context.Background(), settings, &FindProviders2Args{}, server.Id{}, map[server.Id]bool{})
		rule.enterLevel()
		drawnClientIds := rule.draw(nil, pool.clientScores, 4, pool.draw)
		if !slices.Equal(drawnClientIds, c.want) {
			t.Errorf("with %d draws the rule drew %d exits, want %d", c.drawMaxCount, len(drawnClientIds), len(c.want))
		}
		if len(pool.clientScores) != 9 {
			t.Errorf("with %d draws the pool holds %d candidates after the draw, want 9", c.drawMaxCount, len(pool.clientScores))
		}
		if shortfall := rule.levelShortfall(6 - len(drawnClientIds)); shortfall != c.wantShortfall {
			t.Errorf("with %d draws the level is short %d for the rule, want %d", c.drawMaxCount, shortfall, c.wantShortfall)
		}
	}
}

// The caller's own exits are its own devices: a draw keeps every one of them,
// and they leave the rule's count of the window and the answer untouched. A
// window exit of another network withholds that network's exits.
func TestFindProviders2PayoutRuleDrawsTheCallersOwnExits(t *testing.T) {
	pool := newPayoutRuleTestPool(t)
	callerNetworkId := server.NewId()
	ownClientIds := pool.add(callerNetworkId, 3)
	windowNetworkId := server.NewId()
	windowClientIds := pool.add(windowNetworkId, 2)
	otherClientIds := pool.add(server.NewId(), 1)

	settings := DefaultEgressIndexSettings()
	args := &FindProviders2Args{WindowDestinations: [][]server.Id{{windowClientIds[0]}}}
	rule := newFindProviders2PayoutRule(context.Background(), settings, args, callerNetworkId, map[server.Id]bool{})
	rule.enterLevel()
	candidateClientScores := map[server.Id]*ClientScore{}
	for clientId, clientScore := range pool.clientScores {
		if clientId != windowClientIds[0] {
			candidateClientScores[clientId] = clientScore
		}
	}
	drawnClientIds := rule.draw(nil, candidateClientScores, 6, pool.draw)
	if want := append(slices.Clone(ownClientIds), otherClientIds...); !slices.Equal(drawnClientIds, want) {
		t.Errorf("the rule drew %d exits, want the caller's 3 and the other network's 1", len(drawnClientIds))
	}
}
