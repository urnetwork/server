// The kept slots of failed providers: a failed provider that held one of its
// network's normal slots finds it again when it returns within
// providerIntentSlotKeepTimeout, and keeping never lets one more failed provider
// connect.
package model

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Sets the control's two fields until the returned restore.
func testingAllowProviderSlotKeep(t testing.TB, connectGroups string, sharePercent int) func() {
	t.Helper()
	if _, err := SetProviderSlotKeepControl(context.Background(), connectGroups, sharePercent); err != nil {
		t.Fatal(err)
	}
	return func() {
		RemoveProviderSlotKeepControl(context.Background())
	}
}

// Creates a top-level client of the network whose qualification failed at `now`
// and that is not connected.
func testingSlotKeepAwayClient(t testing.TB, ctx context.Context, networkId server.Id, now time.Time) server.Id {
	clientId := server.NewId()
	Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "synthetic", "synthetic")
	testingSetProviderIntentState(t, ctx, networkId, clientId, &ProviderIntentState{
		Status:      ProviderIntentStatusNormal,
		AttemptTime: now,
		CheckTime:   now.Add(DefaultProviderIntentSettings().AttemptAllowance),
	}, 0, now)
	return clientId
}

// An intent connection of a failed client at `now`. An admitted one registers
// the client for longer than any synthetic timeline of these tests.
func testingSlotKeepConnect(t testing.TB, ctx context.Context, networkId server.Id, clientId server.Id, now time.Time) (admitted bool) {
	t.Helper()
	state := testingProviderIntentConnectFrom(t, ctx, networkId, clientId, testingProviderIntentSharedSiteAddress(0), 10*time.Minute, now)
	switch state.Status {
	case ProviderIntentStatusNormal:
		AddNetworkProviderPeer(ctx, networkId, clientId, 24*time.Hour)
		return true
	case ProviderIntentStatusOverLimit:
		return false
	default:
		t.Fatalf("not a failed client: %+v", state)
		return false
	}
}

// The end of a client's one connection at `now`, as its handler ends it.
func testingSlotKeepDisconnect(t testing.TB, ctx context.Context, networkId server.Id, clientId server.Id, now time.Time) (kept bool) {
	t.Helper()
	RemoveNetworkProviderPeer(ctx, networkId, clientId)
	return keepProviderIntentSlotAt(ctx, networkId, clientId, testingProviderIntentAddressGroup(t, testingProviderIntentSharedSiteAddress(0)), testingProviderIntentConnectGroup, now)
}

// A host's failed providers hold every normal slot of their network while as
// many other failed providers wait. The host restarts and the others dial
// first. With kept slots the host's providers find their slots again and the
// others stay over the limit. Without them, as before, the others have taken
// the slots and the whole host is over the limit.
func TestProviderSlotKeepARestartedHostFindsItsSlots(t *testing.T) {
	for _, keep := range []bool{true, false} {
		t.Run(fmt.Sprintf("keep=%t", keep), func(t *testing.T) {
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				ctx := t.Context()
				slotCount := 5
				defer Testing_SetEnforceConcurrentClients(true)()
				defer Testing_SetConcurrentClientsLimit(slotCount, slotCount)()
				RemoveProviderSlotKeepControl(ctx)
				if keep {
					defer testingAllowProviderSlotKeep(t, testingProviderIntentConnectGroup, 100)()
				}
				networkId := testingProviderIntentNetwork(ctx)
				now := server.NowUtc()

				hostIds, waitingIds := []server.Id{}, []server.Id{}
				for range slotCount {
					hostIds = append(hostIds, testingSlotKeepAwayClient(t, ctx, networkId, now))
					waitingIds = append(waitingIds, testingSlotKeepAwayClient(t, ctx, networkId, now))
				}
				for i, clientId := range hostIds {
					if !testingSlotKeepConnect(t, ctx, networkId, clientId, now) {
						t.Fatalf("host provider %d found no slot", i)
					}
				}

				for _, clientId := range hostIds {
					connect.AssertEqual(t, testingSlotKeepDisconnect(t, ctx, networkId, clientId, now), keep)
				}
				now = now.Add(time.Minute)
				for i, clientId := range waitingIds {
					if admitted := testingSlotKeepConnect(t, ctx, networkId, clientId, now); admitted == keep {
						t.Fatalf("waiting provider %d: admitted %t", i, admitted)
					}
				}
				now = now.Add(time.Minute)
				for i, clientId := range hostIds {
					if admitted := testingSlotKeepConnect(t, ctx, networkId, clientId, now); admitted != keep {
						t.Fatalf("returning host provider %d: admitted %t", i, admitted)
					}
				}
				normalCount, _ := getNetworkConnectedClientCountsAt(ctx, networkId, now)
				connect.AssertEqual(t, normalCount, slotCount)
			})
		})
	}
}

// Keeping never adds a connected failed provider. The same four hours of
// restarts run twice, without and with kept slots: at every step some providers
// of a network leave for a while, and every provider that is present and not
// connected dials, in the same order. Without kept slots the dials fill every
// slot they can. With them there are never more connected, and the connected
// providers and the kept slots together stay within the limit.
func TestProviderSlotKeepNeverAddsAConnectedFailedProvider(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		slotCount, providerCount, stepCount := 5, 12, 120
		stepTimeout := 2 * time.Minute
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(slotCount, slotCount)()

		type step struct {
			// provider -> the steps it stays away from this one on
			awaySteps map[int]int
			dialOrder []int
		}
		random := rand.New(rand.NewPCG(1, 2))
		steps := make([]step, stepCount)
		for i := range steps {
			steps[i] = step{awaySteps: map[int]int{}, dialOrder: random.Perm(providerCount)}
			for provider := range providerCount {
				if random.IntN(10) == 0 {
					// up to 40 minutes, so some absences outlast the kept slot
					steps[i].awaySteps[provider] = 1 + random.IntN(20)
				}
			}
		}

		run := func(keep bool) (connectedCounts []int, returnedToASlotCount int) {
			RemoveProviderSlotKeepControl(ctx)
			if keep {
				defer testingAllowProviderSlotKeep(t, testingProviderIntentConnectGroup, 100)()
			}
			networkId := testingProviderIntentNetwork(ctx)
			now := server.NowUtc()
			clientIds := make([]server.Id, providerCount)
			for i := range clientIds {
				clientIds[i] = testingSlotKeepAwayClient(t, ctx, networkId, now)
			}
			connected := make([]bool, providerCount)
			presentStep := make([]int, providerCount)
			for i, step := range steps {
				now = now.Add(stepTimeout)
				for provider, awaySteps := range step.awaySteps {
					if i < presentStep[provider] {
						continue
					}
					presentStep[provider] = i + awaySteps
					if connected[provider] {
						connected[provider] = false
						connect.AssertEqual(t, testingSlotKeepDisconnect(t, ctx, networkId, clientIds[provider], now), keep)
					}
				}
				presentCount := 0
				for _, provider := range step.dialOrder {
					if i < presentStep[provider] {
						continue
					}
					presentCount += 1
					if connected[provider] {
						continue
					}
					kept := providerIntentSlotKeptAt(ctx, networkId, clientIds[provider], now)
					connected[provider] = testingSlotKeepConnect(t, ctx, networkId, clientIds[provider], now)
					if kept {
						returnedToASlotCount += 1
						if !connected[provider] {
							t.Fatalf("step %d: provider %d lost its kept slot", i, provider)
						}
					}
				}

				connectedCount := 0
				keptCount := 0
				for provider := range providerCount {
					if connected[provider] {
						connectedCount += 1
					} else if providerIntentSlotKeptAt(ctx, networkId, clientIds[provider], now) {
						keptCount += 1
					}
				}
				normalCount, _ := getNetworkConnectedClientCountsAt(ctx, networkId, now)
				connect.AssertEqual(t, normalCount, connectedCount)
				if slotCount < connectedCount+keptCount {
					t.Fatalf("step %d: %d connected and %d kept slots over the limit of %d", i, connectedCount, keptCount, slotCount)
				}
				if !keep {
					connect.AssertEqual(t, connectedCount, min(slotCount, presentCount))
				}
				connectedCounts = append(connectedCounts, connectedCount)
			}
			return
		}

		without, returnedCount := run(false)
		connect.AssertEqual(t, returnedCount, 0)
		with, returnedCount := run(true)
		fewerCount := 0
		for i := range steps {
			if without[i] < with[i] {
				t.Fatalf("step %d: %d failed providers connected with kept slots, %d without", i, with[i], without[i])
			}
			if with[i] < without[i] {
				fewerCount += 1
			}
		}
		if returnedCount == 0 || fewerCount == 0 {
			t.Fatalf("the schedule kept nothing: %d returns to a kept slot, %d steps with fewer connected", returnedCount, fewerCount)
		}
	})
}

// A slot is kept only for a client that holds a normal one, where the control
// allows it and while the limit is enforced: not for a pending, qualified,
// exempt or over limit client, a removed one, one without a record, or an
// address group or connect group outside the control.
func TestProviderSlotKeepNeedsAHeldNormalSlot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc()
		addressGroup := testingProviderFailedExemptAddressGroup(providerFailedExemptLotCount / 2)
		client := func(state ProviderIntentState) server.Id {
			clientId := testingSlotKeepAwayClient(t, ctx, networkId, now)
			state.AttemptTime = now
			state.GraceEndTime = now.Add(time.Hour)
			state.CheckTime = now.Add(time.Hour)
			testingSetProviderIntentState(t, ctx, networkId, clientId, &state, 10*time.Minute, now)
			return clientId
		}
		normal := ProviderIntentState{Status: ProviderIntentStatusNormal}
		keep := func(clientId server.Id, addressGroup string, connectGroup string) bool {
			kept := keepProviderIntentSlotAt(ctx, networkId, clientId, addressGroup, connectGroup, now)
			connect.AssertEqual(t, providerIntentSlotKeptAt(ctx, networkId, clientId, now), kept)
			return kept
		}

		RemoveProviderSlotKeepControl(ctx)
		connect.AssertEqual(t, keep(client(normal), addressGroup, "g1"), false)

		defer testingAllowProviderSlotKeep(t, "g1", 51)()
		connect.AssertEqual(t, keep(client(normal), addressGroup, "g1"), true)
		connect.AssertEqual(t, keep(client(normal), addressGroup, "g2"), false)
		connect.AssertEqual(t, keep(client(normal), addressGroup, ""), false)
		connect.AssertEqual(t, keep(client(normal), "", "g1"), false)
		connect.AssertEqual(t, keep(client(normal), testingProviderFailedExemptAddressGroup(providerFailedExemptLotCount-1), "g1"), false)
		connect.AssertEqual(t, keep(client(ProviderIntentState{Status: ProviderIntentStatusPending}), addressGroup, "g1"), false)
		connect.AssertEqual(t, keep(client(ProviderIntentState{Status: ProviderIntentStatusQualified}), addressGroup, "g1"), false)
		connect.AssertEqual(t, keep(client(ProviderIntentState{Status: ProviderIntentStatusOverLimit}), addressGroup, "g1"), false)
		connect.AssertEqual(t, keep(client(ProviderIntentState{Status: ProviderIntentStatusNormal, GroupExempt: true, AddressGroup: addressGroup}), addressGroup, "g1"), false)
		connect.AssertEqual(t, keep(server.NewId(), addressGroup, "g1"), false)

		// a client removed from its network loses a kept slot, and a connection
		// that ends after the removal keeps none
		removedId := client(normal)
		connect.AssertEqual(t, keep(removedId, addressGroup, "g1"), true)
		releaseRemovedClientSlot(ctx, networkId, removedId)
		connect.AssertEqual(t, providerIntentSlotKeptAt(ctx, networkId, removedId, now), false)
		connect.AssertEqual(t, keep(removedId, addressGroup, "g1"), false)

		restore := Testing_SetEnforceConcurrentClients(false)
		connect.AssertEqual(t, keep(client(normal), addressGroup, "g1"), false)
		restore()
	})
}

// A kept slot ends after its timeout, and only failed providers wait for it: an
// ordinary client's count leaves it out, so its device takes the slot at once
// and the provider finds none when it returns.
func TestProviderSlotKeepEndsAndYieldsToOrdinaryClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		defer testingAllowProviderSlotKeep(t, testingProviderIntentConnectGroup, 100)()
		now := server.NowUtc()

		networkId := testingProviderIntentNetwork(ctx)
		holderId := testingSlotKeepAwayClient(t, ctx, networkId, now)
		waitingId := testingSlotKeepAwayClient(t, ctx, networkId, now)
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, holderId, now), true)
		connect.AssertEqual(t, testingSlotKeepDisconnect(t, ctx, networkId, holderId, now), true)
		last := now.Add(providerIntentSlotKeepTimeout - time.Millisecond)
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, waitingId, last), false)
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, waitingId, last.Add(time.Millisecond)), true)

		networkId = testingProviderIntentNetwork(ctx)
		holderId = testingSlotKeepAwayClient(t, ctx, networkId, now)
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, holderId, now), true)
		connect.AssertEqual(t, testingSlotKeepDisconnect(t, ctx, networkId, holderId, now), true)
		normalCount, _ := getNetworkConnectedClientCountsAt(ctx, networkId, now)
		connect.AssertEqual(t, normalCount, 0)
		testingProviderIntentConnectedClient(ctx, networkId)
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, holderId, now.Add(time.Minute)), false)
		connect.AssertEqual(t, providerIntentSlotKeptAt(ctx, networkId, holderId, now.Add(time.Minute)), false)
	})
}

// A client whose slot is kept while it is still registered counts once: its
// registration outlives its connection until it ages out, and another
// connection of it can be open. Its slot counts on when the registration goes.
func TestProviderSlotKeepCountsARegisteredClientOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(2, 2)()
		defer testingAllowProviderSlotKeep(t, testingProviderIntentConnectGroup, 100)()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc()
		addressGroup := testingProviderIntentAddressGroup(t, testingProviderIntentSharedSiteAddress(0))

		holderId := testingSlotKeepAwayClient(t, ctx, networkId, now)
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, holderId, now), true)
		connect.AssertEqual(t, keepProviderIntentSlotAt(ctx, networkId, holderId, addressGroup, testingProviderIntentConnectGroup, now), true)

		secondId := testingSlotKeepAwayClient(t, ctx, networkId, now)
		thirdId := testingSlotKeepAwayClient(t, ctx, networkId, now)
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, secondId, now), true)
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, thirdId, now), false)
		RemoveNetworkProviderPeer(ctx, networkId, holderId)
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, thirdId, now), false)
	})
}

// The slot of a provider that returned counts on until its connection is
// registered: a decision between the two finds no free slot. It ends with the
// connection's presence then.
func TestProviderSlotKeepCountsAReturnBeforeItsRegistration(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		defer testingAllowProviderSlotKeep(t, testingProviderIntentConnectGroup, 100)()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc()
		clientAddress := testingProviderIntentSharedSiteAddress(0)
		presenceTimeout := 6 * time.Minute

		holderId := testingSlotKeepAwayClient(t, ctx, networkId, now)
		otherId := testingSlotKeepAwayClient(t, ctx, networkId, now)
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, holderId, now), true)
		connect.AssertEqual(t, testingSlotKeepDisconnect(t, ctx, networkId, holderId, now), true)

		state := testingProviderIntentConnectFrom(t, ctx, networkId, holderId, clientAddress, presenceTimeout, now)
		connect.AssertEqual(t, state.Status, ProviderIntentStatusNormal)
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, otherId, now), false)
		connect.AssertEqual(t, providerIntentSlotKeptAt(ctx, networkId, holderId, now.Add(presenceTimeout-time.Millisecond)), true)
		connect.AssertEqual(t, providerIntentSlotKeptAt(ctx, networkId, holderId, now.Add(presenceTimeout)), false)
	})
}

// More kept slots than one command looks up are all counted.
func TestProviderSlotKeepCountsEveryBatch(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc()
		keptCount := 2*providerIntentKeptSlotBatchCount + 1
		members := make([]redis.Z, keptCount)
		for i := range members {
			members[i] = redis.Z{Score: float64(now.Add(time.Hour).UnixMilli()), Member: string(server.NewId().Bytes())}
		}
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.ZAdd(ctx, providerIntentKeptSlotKey(networkId), members...).Err())
		})
		clientId := testingSlotKeepAwayClient(t, ctx, networkId, now)
		restore := Testing_SetConcurrentClientsLimit(keptCount, keptCount)
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, clientId, now), false)
		restore()
		defer Testing_SetConcurrentClientsLimit(keptCount+1, keptCount+1)()
		connect.AssertEqual(t, testingSlotKeepConnect(t, ctx, networkId, clientId, now), true)
	})
}
