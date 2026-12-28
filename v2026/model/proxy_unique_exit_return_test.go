package model

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A held auto proxy goes back to its exit when the exit's provider is back
// (reactivateHeldProxyExit). Nothing did that before 2026-12-22: the held lane
// only searched for another exit, always leaving out the held one's provider,
// and the proxy's device did not check a held exit. On Main 171 proxies in use
// were held for supply, half of them for over five hours, many with their old
// provider connected again. The tests in this file use only what the code
// before the fix had, so they build, and fail, on it.

// An auto proxy in a network of its own, on its one provider, held for supply.
type testHeldExit struct {
	networkId server.Id
	proxy     server.Id
	provider  *testExitProvider
	// the held exit
	held *proxyExitAssignment
	// when the exit failed, and the time the hold was made
	failedAt time.Time
	now      time.Time
}

// newTestHeldExit creates a proxy whose device confirmed its exit on provider,
// the one *providers offers, and holds it: the provider goes offline, and the
// sweep finds no other exit after the grace.
func newTestHeldExit(t testing.TB, ctx context.Context, providers *[]*testExitProvider, provider *testExitProvider, signals *testExitSignals) *testHeldExit {
	t.Helper()
	settings := DefaultUniqueExitSettings()
	*providers = []*testExitProvider{provider}
	networkId, userSession := testUniqueExitProNetwork(ctx)
	created := testAuthUniqueExitProxy(t, userSession, UniqueExitReplaceAuto)
	if created.Error != nil {
		t.Fatalf("create: %s", created.Error.Message)
	}
	proxy := *created.ClientId
	first := loadLiveProxyExitAssignment(ctx, proxy)
	failedAt := server.NowUtc().Truncate(time.Second)
	connect.AssertEqual(t, ConfirmProxyExit(ctx, proxy, first.AssignmentId, first.EgressKey, failedAt.Add(-time.Minute)), ProxyExitConfirmMatch)

	signals.set(map[server.Id]bool{provider.clientId: true}, nil)
	SweepProxyExits(ctx, failedAt, settings, nil)
	now := failedAt.Add(settings.ReplacementGrace)
	connect.AssertEqual(t, SweepProxyExits(ctx, now, settings, nil).HeldCount, 1)
	connect.AssertEqual(t, testProxyExitState(ctx, proxy), ProxyExitStateNoSupply)
	return &testHeldExit{
		networkId: networkId,
		proxy:     proxy,
		provider:  provider,
		held:      loadLiveProxyExitAssignment(ctx, proxy),
		failedAt:  failedAt,
		now:       now,
	}
}

func (self *testHeldExit) assertHeld(t testing.TB, ctx context.Context) {
	t.Helper()
	live := loadLiveProxyExitAssignment(ctx, self.proxy)
	if live == nil || live.AssignmentId != self.held.AssignmentId || live.State != proxyExitAssignmentReplacing {
		t.Fatalf("the exit is not held any more: %+v", live)
	}
	connect.AssertEqual(t, testProxyExitState(ctx, self.proxy), ProxyExitStateNoSupply)
}

func (self *testHeldExit) assertReturned(t testing.TB, ctx context.Context, key []byte) {
	t.Helper()
	live := loadLiveProxyExitAssignment(ctx, self.proxy)
	if live == nil || live.AssignmentId != self.held.AssignmentId || live.State != proxyExitAssignmentActive || live.FailingReason != "" || live.FailingSince != nil {
		t.Fatalf("the exit is not the proxy's again: %+v", live)
	}
	connect.AssertEqual(t, bytes.Equal(live.EgressKey, key), true)
	connect.AssertEqual(t, testProxyExitState(ctx, self.proxy), ProxyExitStateAssigned)
}

// The cause, pinned, for a proxy whose device is not loaded: its provider comes
// back, and is probed on the same address. The held lane's next run gives the
// proxy its exit back: the same exit id, no search, no wait and no cap.
func TestRetryHeldProxyExitsGivesAProxyItsExitBackWithItsProvider(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		draws := &testCountingExitSource{}
		defer draws.install(func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		provider := testExitProviders(ctx, []string{"192.0.2.200"}, 2)[0]
		held := newTestHeldExit(t, ctx, &providers, provider, signals)
		settings := DefaultUniqueExitSettings()
		// a proxy at its cap of replacements still goes back: it is not moved
		settings.MaxReplacementsPerProxyPerHour = 0

		// offline still
		RetryHeldProxyExits(ctx, held.now.Add(settings.SweepInterval), settings, nil)
		held.assertHeld(t, ctx)

		// back, and probed
		signals.set(nil, nil)
		probedAt := held.now.Add(40 * time.Second)
		SetProviderEgressKey(ctx, provider.clientId, provider.ip, probedAt)
		drawsBefore := draws.count()
		RetryHeldProxyExits(ctx, held.now.Add(time.Minute), settings, nil)
		held.assertReturned(t, ctx, UniqueExitEgressKey(provider.ip))
		connect.AssertEqual(t, draws.count(), drawsBefore)
		// the health pass has nothing against it
		SweepProxyExits(ctx, held.now.Add(2*time.Minute), settings, nil)
		held.assertReturned(t, ctx, UniqueExitEgressKey(provider.ip))
		connect.AssertEqual(t, len(testLiveExitKeys(ctx, held.networkId)), 1)
	})
}

// The cause, pinned, for a proxy in use: its device is still pinned to the held
// exit, and its check that finds the exit answering gives it back at once,
// whatever it was held for. An exit the device could not reach
// (unreachable) comes back no other way.
func TestConfirmProxyExitGivesAnAutoProxyItsHeldExitBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		pool := testExitProviders(ctx, []string{"192.0.2.201", "192.0.2.202"}, 2)

		for i, reason := range []string{ProxyExitReasonOffline, ProxyExitReasonUnreachable} {
			held := newTestHeldExit(t, ctx, &providers, pool[i], signals)
			if reason != ProxyExitReasonOffline {
				holdProxyExit(ctx, held.held, reason, ProxyExitStateNoSupply, ProxyExitReasonNoSupply, held.now)
			}

			// while the provider is offline by the sweep's reading, the exit
			// would only be held again
			connect.AssertEqual(t, ConfirmProxyExit(ctx, held.proxy, held.held.AssignmentId, held.held.EgressKey, held.now.Add(15*time.Second)), ProxyExitConfirmStale)
			held.assertHeld(t, ctx)

			signals.set(nil, nil)
			connect.AssertEqual(t, ConfirmProxyExit(ctx, held.proxy, held.held.AssignmentId, held.held.EgressKey, held.now.Add(30*time.Second)), ProxyExitConfirmMatch)
			held.assertReturned(t, ctx, held.held.EgressKey)
		}
	})
}

// A home that drops its line often comes back on a new address. The proxy keeps
// the exit with the new address, as it does when an address changes under a
// working exit, by its device's check or by a probe, unless another of the
// network's proxies has that address.
func TestHeldExitReturnsOnItsProvidersNewAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		settings := DefaultUniqueExitSettings()
		pool := testExitProviders(ctx, []string{"192.0.2.210", "192.0.2.211"}, 2)

		checked := newTestHeldExit(t, ctx, &providers, pool[0], signals)
		signals.set(nil, nil)
		moved := UniqueExitEgressKey(testExitProviders(ctx, []string{"198.51.100.210"}, 0)[0].ip)
		connect.AssertEqual(t, ConfirmProxyExit(ctx, checked.proxy, checked.held.AssignmentId, moved, checked.now.Add(15*time.Second)), ProxyExitConfirmChangedUnique)
		checked.assertReturned(t, ctx, moved)

		probed := newTestHeldExit(t, ctx, &providers, pool[1], signals)
		signals.set(nil, nil)
		newAddress := testExitProviders(ctx, []string{"198.51.100.211"}, 0)[0].ip
		SetProviderEgressKey(ctx, pool[1].clientId, newAddress, probed.now.Add(15*time.Second))
		RetryHeldProxyExits(ctx, probed.now.Add(30*time.Second), settings, nil)
		probed.assertReturned(t, ctx, UniqueExitEgressKey(newAddress))
	})
}

// A device can find its held exit answering while the held lane is searching
// for another one. The proxy keeps the exit it got back: the search neither
// moves it, when it found one, nor holds it again, when it found none.
func TestHeldExitReturnedDuringItsSearchIsKept(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		settings := DefaultUniqueExitSettings()
		pool := testExitProviders(ctx, []string{"192.0.2.220", "192.0.2.221", "192.0.2.222"}, 2)

		for i, found := range [][]*testExitProvider{{pool[2]}, nil} {
			held := newTestHeldExit(t, ctx, &providers, pool[i], signals)
			signals.set(nil, nil)

			clock := newTestSweepClock()
			networkPool := newTestNetworkExitPool()
			restore := testInstallNetworkDraws(clock, networkPool)
			networkPool.set(held.networkId, found)
			entered := make(chan struct{})
			release := make(chan struct{})
			networkPool.block(held.networkId, entered, release)
			done := make(chan struct{})
			go func() {
				defer close(done)
				RetryHeldProxyExits(ctx, held.now.Add(settings.HeldRetryInterval), settings, nil)
			}()
			select {
			case <-entered:
			case <-time.After(time.Minute):
				t.Fatalf("found %d: the held lane never searched", len(found))
			}
			outcome := ConfirmProxyExit(ctx, held.proxy, held.held.AssignmentId, held.held.EgressKey, held.now.Add(settings.HeldRetryInterval))
			close(release)
			<-done
			restore()

			connect.AssertEqual(t, outcome, ProxyExitConfirmMatch)
			held.assertReturned(t, ctx, held.held.EgressKey)
		}
	})
}
