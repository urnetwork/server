package model

// A removed client is never drawn as a verify next hop (VALIDATOR.md §5.1),
// against the test environment's Postgres and Redis: once its removal has run to
// its end, and once the removal committed and lost the Redis writes that follow
// its commit, while the client's transport and its egress lease are still there.
// Nothing else about the draw changes: the others are drawn as before, the
// removed client keeps its place in the epoch's cohort, and the next epoch's
// cohort doesn't admit it. Identities are synthetic.

import (
	"context"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Clients of one network, each with its row, a provide, and one connection that
// holds the egress lease of an address of its own.
type testVerifyDrawClients struct {
	settings      *VerifySettings
	networkId     server.Id
	clientIds     []server.Id
	connectionIds map[server.Id]server.Id
	ips           map[server.Id]netip.Addr
}

// The uniform draw's settings, or those of a cohort of size members in epoch 7,
// without its growth gate.
func testVerifyDrawSettings(ctx context.Context, cohort bool, size int) *VerifySettings {
	if !cohort {
		return DefaultVerifySettings()
	}
	settings := testVerifyCohortSettings(size, 2*size)
	settings.ReliabilityAMin = 0
	testVerifyCohortSetEpoch(ctx, 7)
	return settings
}

func newTestVerifyDrawClients(ctx context.Context, settings *VerifySettings, count int) *testVerifyDrawClients {
	clients := &testVerifyDrawClients{
		settings:      settings,
		networkId:     server.NewId(),
		connectionIds: map[server.Id]server.Id{},
		ips:           map[server.Id]netip.Addr{},
	}
	clients.add(ctx, count)
	return clients
}

func (self *testVerifyDrawClients) add(ctx context.Context, count int) (clientIds []server.Id) {
	for range count {
		clientId := server.NewId()
		Testing_CreateDevice(ctx, self.networkId, server.NewId(), clientId, "", "")
		SetProvide(ctx, clientId, map[ProvideMode][]byte{
			ProvideModeNetwork: []byte("network"),
			ProvideModePublic:  []byte("public"),
		})
		self.connectionIds[clientId] = server.NewId()
		self.ips[clientId] = netip.AddrFrom4([4]byte{198, 18, 7, byte(len(self.clientIds) + 1)})
		self.clientIds = append(self.clientIds, clientId)
		self.feed(ctx, clientId)
		clientIds = append(clientIds, clientId)
	}
	return
}

// What the client's transport does for as long as it is up.
func (self *testVerifyDrawClients) feed(ctx context.Context, clientId server.Id) {
	FeedVerifyConnectionEgress(ctx, clientId, self.connectionIds[clientId], self.ips[clientId], self.settings)
}

// Removes the client, alone as the api does or in a batch as the bulk task does.
// cleanupLost leaves the provide mirror as it was: the state of a process that
// ended between the removal's commit and the Redis writes that follow it.
func (self *testVerifyDrawClients) remove(t testing.TB, ctx context.Context, clientId server.Id, batch bool, cleanupLost bool) {
	t.Helper()
	modesJson := ""
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		modesJson, err = r.Get(ctx, provideModesKey(clientId)).Result()
		server.Raise(err)
	})
	userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId: self.networkId,
		UserId:    server.NewId(),
	})
	if batch {
		if _, err := RemoveNetworkClientsBatch(&RemoveNetworkClientsBatchArgs{ClientIds: []server.Id{clientId}}, userSession); err != nil {
			t.Fatal(err)
		}
	} else {
		result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: clientId}, userSession)
		if err != nil || result == nil || result.Error != nil {
			t.Fatalf("remove client: %v %v", result, err)
		}
	}
	if cleanupLost {
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Set(ctx, provideModesKey(clientId), modesJson, time.Hour).Err())
		})
	}
	provideModes, err := GetProvideModes(ctx, clientId)
	if err != nil {
		t.Fatal(err)
	}
	if cleanupLost != provideModes[ProvideModePublic] {
		t.Fatalf("cleanup lost %t: the removed client's provide modes are %v", cleanupLost, provideModes)
	}
	// the transport has not closed yet
	if source := ResolveVerifyEgress(ctx, self.ips[clientId], self.settings); source == nil || *source != clientId {
		t.Fatalf("the removed client's egress lease is gone: %v", source)
	}
	if !testVerifyEligible(ctx, clientId) {
		t.Fatal("the removed client is not in the eligible set")
	}
}

// Draws until each of the live clients has been drawn count times on average.
// No other client is drawn, and each live one gets at least a third of its share.
func (self *testVerifyDrawClients) draw(t testing.TB, ctx context.Context, name string, live []server.Id, count int) {
	t.Helper()
	counts := testVerifyDeadHopDraws(t, ctx, self.settings, count*len(live))
	drawn := 0
	for _, clientId := range live {
		drawn += counts[clientId]
		if counts[clientId] < count/3 {
			t.Errorf("%s: a live client was drawn %d times, its share is %d: %v", name, counts[clientId], count, counts)
		}
	}
	if drawn != count*len(live) {
		t.Fatalf("%s: %d of %d draws went to a client that is not one of the %d live ones: %v", name, count*len(live)-drawn, count*len(live), len(live), counts)
	}
}

// In the cohort draw and in the uniform draw, removed alone and in a batch, with
// the cleanup done and with it lost.
func TestVerifyDrawSkipsRemovedClient(t *testing.T) {
	for _, cohort := range []bool{true, false} {
		for _, cleanupLost := range []bool{false, true} {
			for _, batch := range []bool{false, true} {
				t.Run(fmt.Sprintf("cohort=%t/cleanupLost=%t/batch=%t", cohort, cleanupLost, batch), func(t *testing.T) {
					server.DefaultTestEnv().Run(t, func(t testing.TB) {
						ctx := context.Background()
						settings := testVerifyDrawSettings(ctx, cohort, 6)
						clients := newTestVerifyDrawClients(ctx, settings, 6)
						removed, live := clients.clientIds[0], clients.clientIds[1:]
						clients.draw(t, ctx, "before", clients.clientIds, 60)

						clients.remove(t, ctx, removed, batch, cleanupLost)
						clients.draw(t, ctx, "removed", live, 60)
						// its transport is still up and refreshes the lease
						clients.feed(ctx, removed)
						clients.draw(t, ctx, "refreshed", live, 60)
					})
				})
			}
		}
	}
}

// A draw refuses the removed client before it spends anything of its own, and
// drops it from the eligible set.
func TestVerifyDrawEvictsRemovedClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultVerifySettings()
		settings.EligibilityInterval = time.Hour
		clients := newTestVerifyDrawClients(ctx, settings, 1)
		removed := clients.clientIds[0]
		clients.remove(t, ctx, removed, false, true)

		if nextHop, _ := SampleVerifyNextHop(ctx, nil, settings); nextHop != nil {
			t.Fatalf("a removed client was drawn: %s", nextHop)
		}
		if testVerifyEligible(ctx, removed) {
			t.Fatal("a removed client stays in the eligible set")
		}
		server.Redis(ctx, func(r server.RedisClient) {
			count, err := r.Exists(ctx, verifyEligibilityTokenKey(removed)).Result()
			server.Raise(err)
			if count != 0 {
				t.Fatal("a removed client spent an eligibility token")
			}
		})
	})
}

// A removed client on the dead-hop bench takes no probe.
func TestVerifyDeadHopProbeSkipsRemovedClient(t *testing.T) {
	for _, cohort := range []bool{true, false} {
		for _, cleanupLost := range []bool{false, true} {
			t.Run(fmt.Sprintf("cohort=%t/cleanupLost=%t", cohort, cleanupLost), func(t *testing.T) {
				server.DefaultTestEnv().Run(t, func(t testing.TB) {
					ctx := context.Background()
					settings := testVerifyDrawSettings(ctx, cohort, 8)
					clients := newTestVerifyDrawClients(ctx, settings, 4)
					dead, live := clients.clientIds[0], clients.clientIds[1:]
					now := server.NowUtc()
					testVerifyDeadHopTrailsWork(ctx, settings, now, now.Add(time.Hour))
					testVerifyDeadHopHistory(ctx, settings, dead, 60, 0, now)
					for _, clientId := range live {
						testVerifyDeadHopHistory(ctx, settings, clientId, 60, 56, now)
					}
					refreshVerifyDeadHop(ctx, now, settings)
					testVerifyDeadHopRefreshHeld(ctx)
					if benched := testVerifyDeadHopMembers(ctx); len(benched) != 1 || !benched[dead.String()] {
						t.Fatalf("the bench is %v", benched)
					}
					// its probe is due
					server.Redis(ctx, func(r server.RedisClient) {
						server.Raise(r.Del(ctx, verifyDeadHopProbeKey(dead.String())).Err())
					})

					clients.remove(t, ctx, dead, false, cleanupLost)
					clients.draw(t, ctx, "benched and removed", live, 60)
					if slots := testVerifyDeadHopRead(ctx, dead).Slots; len(slots) != 0 {
						t.Fatalf("a removed client took its probe: %v", slots)
					}
				})
			})
		}
	}
}

// The epoch's cohort keeps the removed client's place: nobody else enters it
// before the next epoch, whose cohort admits another client instead.
func TestVerifyCohortRemovedMemberKeepsItsPlaceUntilTheEpochEnds(t *testing.T) {
	for _, cleanupLost := range []bool{false, true} {
		t.Run(fmt.Sprintf("cleanupLost=%t", cleanupLost), func(t *testing.T) {
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				ctx := context.Background()
				settings := testVerifyDrawSettings(ctx, true, 4)
				clients := newTestVerifyDrawClients(ctx, settings, 4)
				members := clients.clientIds
				clients.draw(t, ctx, "epoch 7", members, 60)
				epoch := func(epoch uint64) map[string]bool {
					return testVerifyCohortMembers(ctx, newVerifyCohortKeys(settings.CohortDeploymentKey, epoch).epoch)
				}

				removed, live := members[0], members[1:]
				clients.remove(t, ctx, removed, true, cleanupLost)
				// a device that its operator creates anew is another client
				replacement := clients.add(ctx, 1)[0]
				clients.draw(t, ctx, "epoch 7 after the removal", live, 60)
				if cohort := epoch(7); len(cohort) != 4 || !cohort[removed.String()] || cohort[replacement.String()] {
					t.Fatalf("epoch 7's cohort after the removal: %v", cohort)
				}

				testVerifyCohortSetEpoch(ctx, 8)
				clients.draw(t, ctx, "epoch 8", append([]server.Id{replacement}, live...), 60)
				if cohort := epoch(8); len(cohort) != 4 || cohort[removed.String()] || !cohort[replacement.String()] {
					t.Fatalf("epoch 8's cohort: %v", cohort)
				}
			})
		})
	}
}
