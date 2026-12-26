package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// Pure: the pending pin's hold is longer than a loaded device needs to have
// its pending exit decided, three times over, and the idle window is a day,
// against markers written at most once an hour. A device confirms at its
// first poll; one that cannot reports the exit unreachable after
// UnreachableConfirmFailures polls, each at most a poll interval, its jitter
// (a quarter of it) and the proxy's 20 s echo, and the sweep moves or holds it
// at its next pass once the grace has passed.
func TestUniqueExitIdleSupplyDefaults(t *testing.T) {
	settings := DefaultUniqueExitSettings()
	connect.AssertEqual(t, settings.PendingPinHold, 15*time.Minute)
	connect.AssertEqual(t, settings.IdleParkAfter, 24*time.Hour)
	connect.AssertEqual(t, settings.PendingPinHold, testPendingPinHold)
	connect.AssertEqual(t, settings.IdleParkAfter, testIdleParkAfter)

	echoTimeout := 20 * time.Second
	poll := settings.AssignmentPollInterval + max(time.Second, settings.AssignmentPollInterval/4) + echoTimeout
	decided := time.Duration(settings.UnreachableConfirmFailures)*poll + settings.ReplacementGrace + settings.SweepInterval
	if settings.PendingPinHold < 3*decided {
		t.Fatalf("a pending pin holds its slot %s, under three times the %s a loaded device's exit takes to be decided", settings.PendingPinHold, decided)
	}
	// the slowest first confirms seen on Main (2026-12-13)
	if settings.PendingPinHold < 3*(4*time.Minute) {
		t.Fatalf("a pending pin holds its slot %s, under three times the slowest confirms seen", settings.PendingPinHold)
	}
	// the markers of use are written at most once an hour
	connect.AssertEqual(t, 12*clientAuthTimeRefreshMinInterval <= settings.IdleParkAfter, true)
}

// Parks one idle auto proxy's exit, by its provider going offline past the
// grace, and returns the proxy, its parked exit and the time after.
func testParkedProxy(t testing.TB, ctx context.Context, providers []*testExitProvider, signals *testExitSignals, settings *UniqueExitSettings) (proxy server.Id, proxyId server.Id, parked *proxyExitAssignment, now time.Time) {
	_, userSession := testUniqueExitProNetwork(ctx)
	created := testAuthUniqueExitProxy(t, userSession, "")
	connect.AssertEqual(t, created.Error == nil, true)
	proxy = *created.ClientId
	proxyId = created.ProxyConfigResult.ProxyId
	first := loadLiveProxyExitAssignment(ctx, proxy)
	now = server.NowUtc()
	testSetProxyUse(ctx, proxy, now.Add(-settings.IdleParkAfter-time.Hour), nil)
	signals.set(map[server.Id]bool{first.ProviderClientId: true}, nil)
	SweepProxyExits(ctx, now, settings, nil)
	sweep := SweepProxyExits(ctx, now.Add(settings.ReplacementGrace+time.Second), settings, nil)
	connect.AssertEqual(t, sweep.ParkedCount, 1)
	parked = loadLiveProxyExitAssignment(ctx, proxy)
	connect.AssertEqual(t, parked.AssignmentId, first.AssignmentId)
	device := GetProxyExitForDevice(ctx, proxy)
	connect.AssertEqual(t, device.Parked, true)
	connect.AssertEqual(t, device.State, proxyExitAssignmentReplacing)
	return proxy, proxyId, parked, now.Add(settings.ReplacementGrace + time.Second)
}

// A parked proxy's device, as it loads, asks for its exit and gets a new one:
// drawn as the sweep would, its stored device config repinned, the parked exit
// released as parked, which no replacement cap counts. Asking again draws
// nothing: the proxy is no longer parked.
func TestAllocateParkedProxyExitMovesAParkedProxyWhenItsDeviceAsks(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		draws := &testCountingExitSource{}
		defer draws.install(func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.101", "192.0.2.102"}, 2)
		settings := DefaultUniqueExitSettings()
		proxy, proxyId, parked, now := testParkedProxy(t, ctx, providers, signals, settings)
		connect.AssertEqual(t, parked.ProviderClientId, providers[0].clientId)

		drawsBefore := draws.count()
		exit := AllocateParkedProxyExit(ctx, proxy, now.Add(time.Hour))
		connect.AssertEqual(t, draws.count() > drawsBefore, true)
		connect.AssertEqual(t, exit.Parked, false)
		connect.AssertEqual(t, exit.State, proxyExitAssignmentPending)
		connect.AssertEqual(t, exit.ProviderClientId, providers[1].clientId)
		connect.AssertEqual(t, exit.AssignmentId != parked.AssignmentId, true)
		connect.AssertEqual(t, testPinnedProvider(t, ctx, proxyId), providers[1].clientId)
		connect.AssertEqual(t, GetProxyExits(ctx, []server.Id{proxy})[proxy].State, ProxyExitStateAssigned)
		connect.AssertEqual(t, testReleaseReason(ctx, parked.AssignmentId), ProxyExitReasonParked)
		connect.AssertEqual(t, proxyExitFailuresSince(ctx, "proxy_client_id", proxy, now), 0)

		drawsBefore = draws.count()
		again := AllocateParkedProxyExit(ctx, proxy, now.Add(time.Hour+time.Minute))
		connect.AssertEqual(t, draws.count(), drawsBefore)
		connect.AssertEqual(t, again.AssignmentId, exit.AssignmentId)
	})
}

// A parked proxy used again where there is no other exit is held for supply,
// no longer parked, and its back-off starts again from then, not from the
// failure it was parked with an hour before, which would make its first wait
// the hour held so far (at most HeldNoSupplyRetryMaxInterval): the held lane
// searches for it after HeldRetryInterval.
func TestAllocateParkedProxyExitWithoutSupplyHoldsAndRestartsTheBackOff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.111"}, 2)
		settings := DefaultUniqueExitSettings()
		proxy, _, parked, now := testParkedProxy(t, ctx, providers, signals, settings)

		usedAt := now.Add(time.Hour)
		exit := AllocateParkedProxyExit(ctx, proxy, usedAt)
		connect.AssertEqual(t, exit.Parked, false)
		connect.AssertEqual(t, exit.AssignmentId, parked.AssignmentId)
		connect.AssertEqual(t, exit.FailingReason, ProxyExitReasonOffline)
		api := GetProxyExits(ctx, []server.Id{proxy})[proxy]
		connect.AssertEqual(t, api.State, ProxyExitStateNoSupply)
		config := loadProxyUniqueExitConfigs(ctx, []server.Id{proxy})[proxy]
		connect.AssertEqual(t, uniqueExitHeldRetryWait(config, loadLiveProxyExitAssignment(ctx, proxy), settings), settings.HeldRetryInterval)

		// in use, with supply back: the held lane moves it after the interval
		testSetProxyUse(ctx, proxy, usedAt, nil)
		providers = append(providers, testExitProviders(ctx, []string{"192.0.2.112"}, 2)...)
		connect.AssertEqual(t, RetryHeldProxyExits(ctx, usedAt.Add(settings.HeldRetryInterval-time.Second), settings, nil).HeldWaitingCount, 1)
		connect.AssertEqual(t, RetryHeldProxyExits(ctx, usedAt.Add(settings.HeldRetryInterval), settings, nil).ReplacedCount, 1)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, proxy).ProviderClientId, providers[1].clientId)
	})
}
