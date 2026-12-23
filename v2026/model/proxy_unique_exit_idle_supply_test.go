package model

// Idle proxies hoarding unique-exit supply (2026-12-13): pending pins that no
// device ever confirmed held their providers' slots forever, and the sweep
// re-pinned idle auto proxies onto new exits every time one failed. On Main,
// all 105 pins on the full reachable US residential providers belonged to
// unlocked auto proxies, nearly all idle for over a day and never confirmed,
// each placed by the sweep after a failure. These tests use only what the
// model had before the fix, with the new defaults as literals, so they run
// against it unchanged: a pending pin holds its slot for 15 minutes, and an
// auto proxy with no traffic and no connect for a day is idle.

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// UniqueExitSettings.PendingPinHold and IdleParkAfter, the defaults the tests
// below are written against
const (
	testPendingPinHold = 15 * time.Minute
	testIdleParkAfter  = 24 * time.Hour
)

// Moves the assignments' assigned_at, as time passing does.
func testSetAssignedAt(ctx context.Context, assignmentIds []server.Id, assignedAt time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE proxy_exit_assignment SET assigned_at = $2 WHERE assignment_id = ANY($1)`,
			assignmentIds,
			assignedAt.UTC(),
		))
	})
}

// Sets the markers of a proxy's use: its last connect (auth_time) and its last
// traffic (contract_time, nil for never).
func testSetProxyUse(ctx context.Context, proxyClientId server.Id, authTime time.Time, contractTime *time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_client SET auth_time = $2, contract_time = $3 WHERE client_id = $1`,
			proxyClientId,
			authTime.UTC(),
			contractTime,
		))
	})
}

// A candidate source over the providers that counts the draws made of it.
type testCountingExitSource struct {
	mutex sync.Mutex
	draws int
}

func (self *testCountingExitSource) install(providers func() []*testExitProvider) func() {
	source := testExitSource(providers)
	return Testing_SetUniqueExitCandidateSource(func(clientSession *session.ClientSession, specs []*ProviderSpec, excludeClientIds []server.Id, count int, exitClass string) ([]*FindProvidersProvider, error) {
		self.mutex.Lock()
		self.draws += 1
		self.mutex.Unlock()
		return source(clientSession, specs, excludeClientIds, count, exitClass)
	})
}

func (self *testCountingExitSource) count() int {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.draws
}

func testNoUniqueSupply(result *AuthNetworkClientResult) bool {
	return result.Error != nil && result.Error.NoUniqueSupply
}

// A provider's three slots taken by proxies whose devices never load hold
// only for the pending pin's hold: past it, unconfirmed, the pins take no
// slot, and a fourth network gets the provider. Before the fix a pin counted
// toward the cap whether pending or active, forever, so a provider pinned by
// idle proxies stayed full. A confirmed pin keeps its slot however old.
func TestUniqueExitUnconfirmedPinsFreeTheirSlotPastTheirHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		providers = testExitProviders(ctx, []string{"192.0.2.31"}, 2)
		provider := providers[0]
		pinsPerProvider := DefaultUniqueExitSettings().PinsPerProvider

		proxyIds := []server.Id{}
		pins := []server.Id{}
		for range pinsPerProvider {
			_, userSession := testUniqueExitProNetwork(ctx)
			created := testAuthUniqueExitProxy(t, userSession, "")
			connect.AssertEqual(t, created.Error == nil, true)
			proxyIds = append(proxyIds, *created.ClientId)
			pins = append(pins, loadLiveProxyExitAssignment(ctx, *created.ClientId).AssignmentId)
		}
		_, fourthSession := testUniqueExitProNetwork(ctx)
		connect.AssertEqual(t, testNoUniqueSupply(testAuthUniqueExitProxy(t, fourthSession, "")), true)

		// within the hold the pins keep their slots: a device can take minutes
		// to load and confirm
		now := server.NowUtc()
		testSetAssignedAt(ctx, pins, now.Add(-testPendingPinHold+time.Minute))
		connect.AssertEqual(t, testNoUniqueSupply(testAuthUniqueExitProxy(t, fourthSession, "")), true)

		// past it, never confirmed, they hold none
		testSetAssignedAt(ctx, pins, now.Add(-testPendingPinHold-time.Minute))
		fourth := testAuthUniqueExitProxy(t, fourthSession, "")
		connect.AssertEqual(t, fourth.Error == nil, true)
		fourthPin := loadLiveProxyExitAssignment(ctx, *fourth.ClientId)
		connect.AssertEqual(t, fourthPin.ProviderClientId, provider.clientId)
		// the aged pins are still their proxies' exits: nothing was released
		for i, proxyId := range proxyIds {
			live := loadLiveProxyExitAssignment(ctx, proxyId)
			connect.AssertEqual(t, live.AssignmentId, pins[i])
			connect.AssertEqual(t, live.State, proxyExitAssignmentPending)
		}

		// a device that confirms its aged pin takes a free slot, and an active
		// pin keeps it however old; the fourth's pin is past its hold too now,
		// so the provider holds one slot, and takes two more networks
		connect.AssertEqual(t, ConfirmProxyExit(ctx, proxyIds[0], pins[0], UniqueExitEgressKey(provider.ip), now), ProxyExitConfirmMatch)
		testSetAssignedAt(ctx, append(append([]server.Id{}, pins...), fourthPin.AssignmentId), now.Add(-30*24*time.Hour))
		for range pinsPerProvider - 1 {
			_, userSession := testUniqueExitProNetwork(ctx)
			connect.AssertEqual(t, testAuthUniqueExitProxy(t, userSession, "").Error == nil, true)
		}
		_, lastSession := testUniqueExitProNetwork(ctx)
		connect.AssertEqual(t, testNoUniqueSupply(testAuthUniqueExitProxy(t, lastSession, "")), true)
	})
}

// A device's own unique exit (client_unique_exit_model.go) is never confirmed
// through a tunnel, so it stays pending while the device uses it: it keeps
// its provider's slot past the pending pin's hold.
func TestUniqueExitDeviceExitsKeepTheirSlotWhilePending(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		providers = testExitProviders(ctx, []string{"192.0.2.35"}, 2)

		pins := []server.Id{}
		for range DefaultUniqueExitSettings().PinsPerProvider {
			networkId, _ := testUniqueExitProNetwork(ctx)
			_, deviceSession := testClientExitDevice(ctx, networkId)
			result, err := SetClientExit(&ClientExitArgs{}, deviceSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Error == nil, true)
			pins = append(pins, result.Exit.ExitId)
		}
		testSetAssignedAt(ctx, pins, server.NowUtc().Add(-30*24*time.Hour))
		_, userSession := testUniqueExitProNetwork(ctx)
		connect.AssertEqual(t, testNoUniqueSupply(testAuthUniqueExitProxy(t, userSession, "")), true)
	})
}

// A pending pin past its hold holds no slot, so its provider can fill. Its
// device's first confirm then finds no slot: the exit is lost (failing cap)
// rather than activated over the cap, and the sweep moves an auto proxy at
// once. Before the fix every confirm activated its pin.
func TestUniqueExitConfirmPastTheHoldOnAFullProviderMovesAnAutoProxy(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.51", "192.0.2.52"}, 2)
		full, other := providers[0], providers[1]

		_, userSession := testUniqueExitProNetwork(ctx)
		proxy := *testAuthUniqueExitProxy(t, userSession, "").ClientId
		late := loadLiveProxyExitAssignment(ctx, proxy)
		connect.AssertEqual(t, late.ProviderClientId, full.clientId)
		now := server.NowUtc()
		testSetAssignedAt(ctx, []server.Id{late.AssignmentId}, now.Add(-testPendingPinHold-time.Minute))
		for range DefaultUniqueExitSettings().PinsPerProvider {
			_, otherSession := testUniqueExitProNetwork(ctx)
			created := testAuthUniqueExitProxy(t, otherSession, "")
			connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, *created.ClientId).ProviderClientId, full.clientId)
		}

		outcome := ConfirmProxyExit(ctx, proxy, late.AssignmentId, UniqueExitEgressKey(full.ip), now)
		connect.AssertEqual(t, outcome != ProxyExitConfirmMatch, true)
		lost := loadLiveProxyExitAssignment(ctx, proxy)
		connect.AssertEqual(t, lost.State, proxyExitAssignmentPending)
		connect.AssertEqual(t, lost.FailingReason, ProxyExitReasonCap)

		// the proxy is in use (its device just confirmed): moved at once
		sweep := SweepProxyExits(ctx, now, DefaultUniqueExitSettings(), nil)
		connect.AssertEqual(t, sweep.ReplacedCount, 1)
		moved := loadLiveProxyExitAssignment(ctx, proxy)
		connect.AssertEqual(t, moved.ProviderClientId, other.clientId)
	})
}

// A strict proxy's pending pin past its hold, confirmed once its provider was
// full, is held with the reason, its device's gate closed, and reopens on the
// same exit once a slot frees; it is never moved.
func TestUniqueExitConfirmPastTheHoldOnAFullProviderHoldsAStrictProxy(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.55", "192.0.2.56"}, 2)
		full := providers[0]

		_, userSession := testUniqueExitProNetwork(ctx)
		created := testAuthConfiguredProxy(t, userSession, &ProxyConfig{UniqueExit: true, UniqueExitReplace: UniqueExitReplaceStrict})
		connect.AssertEqual(t, created.Error == nil, true)
		proxy := *created.ClientId
		late := loadLiveProxyExitAssignment(ctx, proxy)
		connect.AssertEqual(t, late.ProviderClientId, full.clientId)
		now := server.NowUtc()
		testSetAssignedAt(ctx, []server.Id{late.AssignmentId}, now.Add(-testPendingPinHold-time.Minute))
		// three networks' proxies in use, their exits confirmed, fill it
		key := UniqueExitEgressKey(full.ip)
		otherSessions := []*session.ClientSession{}
		otherProxies := []server.Id{}
		for range DefaultUniqueExitSettings().PinsPerProvider {
			_, otherSession := testUniqueExitProNetwork(ctx)
			otherProxy := *testAuthUniqueExitProxy(t, otherSession, "").ClientId
			otherPin := loadLiveProxyExitAssignment(ctx, otherProxy)
			connect.AssertEqual(t, otherPin.ProviderClientId, full.clientId)
			connect.AssertEqual(t, ConfirmProxyExit(ctx, otherProxy, otherPin.AssignmentId, key, now), ProxyExitConfirmMatch)
			otherSessions = append(otherSessions, otherSession)
			otherProxies = append(otherProxies, otherProxy)
		}

		connect.AssertEqual(t, ConfirmProxyExit(ctx, proxy, late.AssignmentId, key, now) != ProxyExitConfirmMatch, true)
		exit := GetProxyExits(ctx, []server.Id{proxy})[proxy]
		connect.AssertEqual(t, exit.State, ProxyExitStateReplacing)
		connect.AssertEqual(t, exit.StateReason, ProxyExitReasonCap)
		settings := DefaultUniqueExitSettings()
		SweepProxyExits(ctx, now, settings, nil)
		RetryHeldProxyExits(ctx, now.Add(time.Hour), settings, nil)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, proxy).State, proxyExitAssignmentReplacing)
		connect.AssertEqual(t, ConfirmProxyExit(ctx, proxy, late.AssignmentId, key, now.Add(time.Hour)) != ProxyExitConfirmMatch, true)

		// one of the others is removed and its exit released: a slot is free,
		// and the next confirm reopens the same exit
		testRemoveClient(t, otherSessions[0], otherProxies[0])
		SweepProxyExits(ctx, now.Add(time.Hour), settings, nil)
		connect.AssertEqual(t, ConfirmProxyExit(ctx, proxy, late.AssignmentId, key, now.Add(time.Hour+time.Minute)), ProxyExitConfirmMatch)
		reopened := loadLiveProxyExitAssignment(ctx, proxy)
		connect.AssertEqual(t, reopened.AssignmentId, late.AssignmentId)
		connect.AssertEqual(t, reopened.State, proxyExitAssignmentActive)
		connect.AssertEqual(t, GetProxyExits(ctx, []server.Id{proxy})[proxy].State, ProxyExitStateAssigned)
	})
}

// An idle auto proxy's failed exit is parked, not re-pinned: the sweep holds
// it with the failure as its reason and draws nothing, so it takes no slot,
// and the held lane leaves it so while it stays idle. A proxy that carried
// traffic within the day is replaced as before. Before the fix the sweep drew
// the idle proxy a new exit on every failure, the pin was never confirmed, and
// the held lane searched again and again for an idle proxy held for supply.
func TestSweepProxyExitsParksAnIdleAutoProxysFailedExit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		draws := &testCountingExitSource{}
		defer draws.install(func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.61", "192.0.2.62", "192.0.2.63", "192.0.2.64"}, 2)
		_, userSession := testUniqueExitProNetwork(ctx)
		settings := DefaultUniqueExitSettings()
		idle := *testAuthUniqueExitProxy(t, userSession, "").ClientId
		used := *testAuthUniqueExitProxy(t, userSession, "").ClientId
		idleFirst := loadLiveProxyExitAssignment(ctx, idle)
		usedFirst := loadLiveProxyExitAssignment(ctx, used)
		now := server.NowUtc()
		// nobody has used the first for over a day; the second carried
		// traffic an hour ago
		testSetProxyUse(ctx, idle, now.Add(-testIdleParkAfter-time.Hour), nil)
		lastTraffic := now.Add(-time.Hour)
		testSetProxyUse(ctx, used, now.Add(-testIdleParkAfter-time.Hour), &lastTraffic)

		signals.set(map[server.Id]bool{idleFirst.ProviderClientId: true}, nil)
		SweepProxyExits(ctx, now, settings, nil)
		drawsBefore := draws.count()
		sweep := SweepProxyExits(ctx, now.Add(settings.ReplacementGrace+time.Second), settings, nil)
		connect.AssertEqual(t, sweep.ReplacedCount, 0)
		connect.AssertEqual(t, draws.count(), drawsBefore)
		parked := loadLiveProxyExitAssignment(ctx, idle)
		connect.AssertEqual(t, parked.AssignmentId, idleFirst.AssignmentId)
		connect.AssertEqual(t, parked.State, proxyExitAssignmentReplacing)
		exit := GetProxyExits(ctx, []server.Id{idle})[idle]
		connect.AssertEqual(t, exit.State, ProxyExitStateReplacing)
		connect.AssertEqual(t, exit.StateReason, ProxyExitReasonOffline)

		// the held lane, an hour on and a day on, searches nothing for it
		for _, after := range []time.Duration{time.Hour, 23 * time.Hour} {
			RetryHeldProxyExits(ctx, now.Add(after), settings, nil)
			connect.AssertEqual(t, draws.count(), drawsBefore)
			connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, idle).AssignmentId, idleFirst.AssignmentId)
		}

		// the proxy in use is replaced as before
		signals.set(map[server.Id]bool{idleFirst.ProviderClientId: true, usedFirst.ProviderClientId: true}, nil)
		SweepProxyExits(ctx, now.Add(time.Hour), settings, nil)
		sweep = SweepProxyExits(ctx, now.Add(time.Hour+settings.ReplacementGrace+time.Second), settings, nil)
		connect.AssertEqual(t, sweep.ReplacedCount, 1)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, used).ProviderClientId != usedFirst.ProviderClientId, true)
	})
}

// An idle auto proxy already held for supply, as about 10,500 were on Main
// (2026-12-13), each searched for every 5 to 30 minutes, is parked by the held
// lane at its next retry, with no search, even once supply appears.
func TestRetryHeldProxyExitsParksAnIdleProxyHeldForSupply(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		draws := &testCountingExitSource{}
		defer draws.install(func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.71"}, 2)
		_, userSession := testUniqueExitProNetwork(ctx)
		settings := DefaultUniqueExitSettings()
		proxy := *testAuthUniqueExitProxy(t, userSession, "").ClientId
		first := loadLiveProxyExitAssignment(ctx, proxy)
		now := server.NowUtc()

		// a verdict on the only provider: held for supply while in use
		signals.set(nil, map[server.Id]bool{first.ProviderClientId: true})
		connect.AssertEqual(t, SweepProxyExits(ctx, now, settings, nil).HeldCount, 1)
		connect.AssertEqual(t, GetProxyExits(ctx, []server.Id{proxy})[proxy].State, ProxyExitStateNoSupply)

		// nobody uses it any more, and supply appears
		testSetProxyUse(ctx, proxy, now.Add(-testIdleParkAfter-time.Hour), nil)
		providers = append(providers, testExitProviders(ctx, []string{"192.0.2.72"}, 2)...)
		drawsBefore := draws.count()
		sweep := RetryHeldProxyExits(ctx, now.Add(time.Hour), settings, nil)
		connect.AssertEqual(t, sweep.ReplacedCount, 0)
		connect.AssertEqual(t, draws.count(), drawsBefore)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, proxy).AssignmentId, first.AssignmentId)
		exit := GetProxyExits(ctx, []server.Id{proxy})[proxy]
		connect.AssertEqual(t, exit.State, ProxyExitStateReplacing)
		connect.AssertEqual(t, exit.StateReason, ProxyExitReasonVerdict)
		RetryHeldProxyExits(ctx, now.Add(2*time.Hour), settings, nil)
		connect.AssertEqual(t, draws.count(), drawsBefore)
	})
}

// A parked proxy gets its new exit as soon as it is used again: its markers
// move (a connect of its device's clients, or its traffic), and the held lane
// moves it at its next pass, with no wait and without the replacement caps,
// which the failure it was parked with never spent. Before the fix there was
// nothing to resume: the sweep had re-pinned the idle proxy.
func TestRetryHeldProxyExitsMovesAParkedProxyUsedAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.81", "192.0.2.82"}, 2)
		_, userSession := testUniqueExitProNetwork(ctx)
		settings := DefaultUniqueExitSettings()
		// no automatic replacement is allowed: moving a parked proxy used
		// again is not one
		settings.MaxReplacementsPerProxyPerHour = 0
		created := testAuthUniqueExitProxy(t, userSession, "")
		proxy := *created.ClientId
		first := loadLiveProxyExitAssignment(ctx, proxy)
		now := server.NowUtc()
		testSetProxyUse(ctx, proxy, now.Add(-testIdleParkAfter-time.Hour), nil)
		signals.set(map[server.Id]bool{first.ProviderClientId: true}, nil)
		SweepProxyExits(ctx, now, settings, nil)
		SweepProxyExits(ctx, now.Add(settings.ReplacementGrace+time.Second), settings, nil)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, proxy).AssignmentId, first.AssignmentId)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, proxy).State, proxyExitAssignmentReplacing)

		// its device connects again
		testSetProxyUse(ctx, proxy, now.Add(time.Hour), nil)
		RetryHeldProxyExits(ctx, now.Add(time.Hour), settings, nil)
		moved := loadLiveProxyExitAssignment(ctx, proxy)
		connect.AssertEqual(t, moved.AssignmentId != first.AssignmentId, true)
		connect.AssertEqual(t, moved.ProviderClientId, providers[1].clientId)
		connect.AssertEqual(t, moved.State, proxyExitAssignmentPending)
		connect.AssertEqual(t, GetProxyExits(ctx, []server.Id{proxy})[proxy].State, ProxyExitStateAssigned)
		connect.AssertEqual(t, testPinnedProvider(t, ctx, created.ProxyConfigResult.ProxyId), providers[1].clientId)
	})
}

// An idle strict or manual proxy keeps its exit: a confirmed exit keeps its
// slot however long its proxy is unused, and one that fails is held, never
// parked or moved, and reopens (strict) on the same exit when its provider is
// back. Nothing is drawn for either.
func TestSweepProxyExitsKeepsIdleStrictAndManualExits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		draws := &testCountingExitSource{}
		defer draws.install(func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.91", "192.0.2.92", "192.0.2.93"}, 2)
		_, userSession := testUniqueExitProNetwork(ctx)
		settings := DefaultUniqueExitSettings()
		strictCreated := testAuthConfiguredProxy(t, userSession, &ProxyConfig{UniqueExit: true, UniqueExitReplace: UniqueExitReplaceStrict})
		connect.AssertEqual(t, strictCreated.Error == nil, true)
		strict := *strictCreated.ClientId
		manual := *testAuthUniqueExitProxy(t, userSession, UniqueExitReplaceManual).ClientId
		strictExit := loadLiveProxyExitAssignment(ctx, strict)
		manualExit := loadLiveProxyExitAssignment(ctx, manual)
		now := server.NowUtc()
		strictKey := UniqueExitEgressKey(testExitProviderIp(providers, strictExit.ProviderClientId))
		manualKey := UniqueExitEgressKey(testExitProviderIp(providers, manualExit.ProviderClientId))
		connect.AssertEqual(t, ConfirmProxyExit(ctx, strict, strictExit.AssignmentId, strictKey, now), ProxyExitConfirmMatch)
		connect.AssertEqual(t, ConfirmProxyExit(ctx, manual, manualExit.AssignmentId, manualKey, now), ProxyExitConfirmMatch)

		// unused for a month: the confirmed exits keep their slots, so with the
		// cap at one their providers take no other network's proxy
		for _, proxy := range []server.Id{strict, manual} {
			testSetProxyUse(ctx, proxy, now.Add(-30*24*time.Hour), nil)
		}
		testSetAssignedAt(ctx, []server.Id{strictExit.AssignmentId, manualExit.AssignmentId}, now.Add(-30*24*time.Hour))
		onePin := DefaultUniqueExitSettings()
		onePin.PinsPerProvider = 1
		restore := Testing_SetUniqueExitSettings(onePin)
		_, otherSession := testUniqueExitProNetwork(ctx)
		other := testAuthUniqueExitProxy(t, otherSession, "")
		connect.AssertEqual(t, other.Error == nil, true)
		otherProvider := loadLiveProxyExitAssignment(ctx, *other.ClientId).ProviderClientId
		connect.AssertEqual(t, otherProvider != strictExit.ProviderClientId && otherProvider != manualExit.ProviderClientId, true)
		_, lastSession := testUniqueExitProNetwork(ctx)
		connect.AssertEqual(t, testNoUniqueSupply(testAuthUniqueExitProxy(t, lastSession, "")), true)
		restore()

		// both providers go offline: each exit is held with its mode's reason,
		// on the same exit, and nothing is drawn, by either lane
		drawsBefore := draws.count()
		signals.set(map[server.Id]bool{strictExit.ProviderClientId: true, manualExit.ProviderClientId: true}, nil)
		SweepProxyExits(ctx, now, settings, nil)
		SweepProxyExits(ctx, now.Add(settings.ReplacementGrace+time.Second), settings, nil)
		RetryHeldProxyExits(ctx, now.Add(time.Hour), settings, nil)
		connect.AssertEqual(t, draws.count(), drawsBefore)
		strictHeld := GetProxyExits(ctx, []server.Id{strict})[strict]
		connect.AssertEqual(t, strictHeld.State, ProxyExitStateReplacing)
		connect.AssertEqual(t, strictHeld.StateReason, ProxyExitReasonOffline)
		connect.AssertEqual(t, *strictHeld.ExitId, strictExit.AssignmentId)
		manualHeld := GetProxyExits(ctx, []server.Id{manual})[manual]
		connect.AssertEqual(t, manualHeld.State, ProxyExitStateReplacing)
		connect.AssertEqual(t, manualHeld.StateReason, ProxyExitReasonManual)
		connect.AssertEqual(t, *manualHeld.ExitId, manualExit.AssignmentId)

		// the strict provider is back: its exit reopens where it was
		signals.set(nil, nil)
		connect.AssertEqual(t, ConfirmProxyExit(ctx, strict, strictExit.AssignmentId, strictKey, now.Add(2*time.Hour)), ProxyExitConfirmMatch)
		reopened := loadLiveProxyExitAssignment(ctx, strict)
		connect.AssertEqual(t, reopened.AssignmentId, strictExit.AssignmentId)
		connect.AssertEqual(t, reopened.State, proxyExitAssignmentActive)
	})
}

// The slot count every allocation, confirm and reopen makes reads the provider
// indexes, the live one for pending and active pins and the held one for held
// exits, in a custom plan and in the generic plan a cached statement can
// switch to: never a scan of the table, which keeps a day of released
// assignments. Here 20,000 released and 3,000 live assignments sit on 1,000
// other providers, and the provider counted holds 3 confirmed pins, 2 pending
// pins within their hold, 4 past it on hosted proxies, 1 device's own exit, a
// strict proxy's confirmed exit held within the day, and 5 held exits that
// keep no slot: an auto one, a manual one, a strict one held past the day, a
// strict one never confirmed and one without a proxy row: 7 slots.
func TestProxyExitSlotCountsReadTheProviderIndexes(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		settings := DefaultUniqueExitSettings()
		provider := server.NewId()
		var keptAssignmentId server.Id
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO proxy_exit_assignment (assignment_id, network_id, proxy_client_id, provider_client_id, egress_key, state, assigned_at, released_at)
				SELECT gen_random_uuid(), gen_random_uuid(), gen_random_uuid(),
					(SELECT array_agg(gen_random_uuid()) FROM generate_series(1, 1000))[n % 1000 + 1],
					decode(md5(n::text), 'hex'),
					CASE WHEN n <= 20000 THEN 'released' ELSE (ARRAY['pending','active','replacing'])[n % 3 + 1] END,
					$1::timestamp - n * interval '1 second',
					CASE WHEN n <= 20000 THEN $1::timestamp END
				FROM generate_series(1, 23000) n`, now))
			// 20,000 other proxies' modes, two in a hundred strict
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO proxy_unique_exit (proxy_client_id, network_id, replace_mode, specs_json, state, create_time, update_time)
				SELECT gen_random_uuid(), gen_random_uuid(),
					CASE WHEN n % 50 = 0 THEN 'strict' WHEN n % 2 = 0 THEN 'manual' ELSE 'auto' END,
					'[]', 'assigned', $1, $1
				FROM generate_series(1, 20000) n`, now))
			pin := func(state string, assignedAt time.Time, hosted bool) {
				proxyClientId := server.NewId()
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO proxy_exit_assignment (assignment_id, network_id, proxy_client_id, provider_client_id, egress_key, state, assigned_at)
					VALUES ($1, $2, $3, $4, $5, $6, $7)`,
					server.NewId(), server.NewId(), proxyClientId, provider, proxyClientId.Bytes(), state, assignedAt.UTC()))
				if hosted {
					server.RaisePgResult(tx.Exec(ctx, `INSERT INTO proxy_device_config (proxy_id, client_id, instance_id, config_json) VALUES ($1, $2, $3, '{}')`,
						server.NewId(), proxyClientId, server.NewId()))
				}
			}
			// a held exit of a hosted proxy in replaceMode, empty for one
			// without a proxy row
			held := func(replaceMode string, confirmed bool, failingSince time.Time) (assignmentId server.Id) {
				assignmentId = server.NewId()
				proxyClientId := server.NewId()
				networkId := server.NewId()
				var confirmedAt *time.Time
				if confirmed {
					confirmedAt = &failingSince
				}
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO proxy_exit_assignment (assignment_id, network_id, proxy_client_id, provider_client_id, egress_key, state, assigned_at, confirmed_at, failing_since, failing_reason)
					VALUES ($1, $2, $3, $4, $5, 'replacing', $6, $7, $8, 'offline')`,
					assignmentId, networkId, proxyClientId, provider, proxyClientId.Bytes(), now.Add(-30*24*time.Hour).UTC(), confirmedAt, failingSince.UTC()))
				if replaceMode != "" {
					server.RaisePgResult(tx.Exec(ctx, `
						INSERT INTO proxy_unique_exit (proxy_client_id, network_id, replace_mode, specs_json, state, create_time, update_time)
						VALUES ($1, $2, $3, '[]', 'replacing', $4, $4)`,
						proxyClientId, networkId, replaceMode, now.UTC()))
				}
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO proxy_device_config (proxy_id, client_id, instance_id, config_json) VALUES ($1, $2, $3, '{}')`,
					server.NewId(), proxyClientId, server.NewId()))
				return
			}
			for range 3 {
				pin(proxyExitAssignmentActive, now.Add(-30*24*time.Hour), true)
			}
			for range 2 {
				pin(proxyExitAssignmentPending, now.Add(-settings.PendingPinHold+time.Minute), true)
			}
			for range 4 {
				pin(proxyExitAssignmentPending, now.Add(-settings.PendingPinHold-time.Minute), true)
			}
			pin(proxyExitAssignmentPending, now.Add(-30*24*time.Hour), false)
			keptAssignmentId = held(UniqueExitReplaceStrict, true, now.Add(-settings.StrictHeldReserve+time.Hour))
			held(UniqueExitReplaceAuto, true, now.Add(-time.Hour))
			held(UniqueExitReplaceManual, true, now.Add(-time.Hour))
			held(UniqueExitReplaceStrict, true, now.Add(-settings.StrictHeldReserve-time.Hour))
			held(UniqueExitReplaceStrict, false, now.Add(-time.Hour))
			held("", true, now.Add(-time.Hour))
		})
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `ANALYZE proxy_exit_assignment, proxy_unique_exit`))
			connect.AssertEqual(t, proxyExitSlotPinCountsInConn(ctx, conn, []server.Id{provider}, server.Id{}, settings, now)[provider], 7)
			// a reserve that is not positive keeps nothing
			noReserve := DefaultUniqueExitSettings()
			noReserve.StrictHeldReserve = 0
			connect.AssertEqual(t, proxyExitSlotPinCountsInConn(ctx, conn, []server.Id{provider}, server.Id{}, noReserve, now)[provider], 6)
		})
		// the count in a transaction is the same, and leaves out the exit
		// asked to be
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, proxyExitSlotPinCountInTx(ctx, tx, provider, server.Id{}, settings, now), 7)
			connect.AssertEqual(t, proxyExitSlotPinCountInTx(ctx, tx, provider, keptAssignmentId, settings, now), 6)
			connect.AssertEqual(t, proxyExitSlotPinCountInTx(ctx, tx, server.NewId(), server.Id{}, settings, now), 0)
		})

		heldSince := uniqueExitPendingPinHeldSince(settings, now).Format("2006-01-02 15:04:05.999999")
		reservedSince := uniqueExitStrictHeldReservedSince(settings, now).Format("2006-01-02 15:04:05.999999")
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			var raw []byte
			server.Db(ctx, func(conn server.PgConn) {
				defer func() {
					cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					defer cancel()
					_, _ = conn.Exec(cleanup, `DEALLOCATE slot_counts`)
					_, _ = conn.Exec(cleanup, `RESET plan_cache_mode`)
				}()
				server.RaisePgResult(conn.Exec(ctx, `SET plan_cache_mode = `+mode))
				server.RaisePgResult(conn.Exec(ctx, `PREPARE slot_counts(uuid[], uuid, timestamp, timestamp) AS `+proxyExitSlotCountsSql))
				execute := `EXECUTE slot_counts(ARRAY['` + provider.String() + `']::uuid[], '` + server.NewId().String() + `', '` + heldSince + `', '` + reservedSince + `')`
				server.Raise(conn.QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+execute, pgx.QueryExecModeSimpleProtocol).Scan(&raw))
			})
			indexes, _, scans := networkLiveExitPlan(raw)
			for _, index := range []string{"proxy_exit_assignment_provider_client_id_live", "proxy_exit_assignment_provider_client_id_held"} {
				if !indexes[index] {
					t.Fatalf("%s: the slot count read %v, want %s", mode, scans, index)
				}
			}
			for _, scan := range scans {
				if strings.HasPrefix(scan, "Seq Scan") {
					t.Fatalf("%s: the slot count scans the table: %v", mode, scans)
				}
			}
			// a held exit's proxy mode is read by its key: never every proxy's
			modeScans := testPlanScans(raw, "proxy_unique_exit")
			if len(modeScans) == 0 {
				t.Fatalf("%s: the slot count read no held exit's proxy mode", mode)
			}
			for _, scan := range modeScans {
				if scan != "Index Scan proxy_unique_exit_pkey" {
					t.Fatalf("%s: the slot count read the proxies' modes by %v, want proxy_unique_exit_pkey", mode, modeScans)
				}
			}
		}
	})
}

// The scans of relation in a plan of EXPLAIN (FORMAT JSON), each its node type
// and index, sub plans included.
func testPlanScans(raw []byte, relation string) (scans []string) {
	var plans []struct{ Plan networkLiveExitPlanNode }
	server.Raise(json.Unmarshal(raw, &plans))
	var visit func(node networkLiveExitPlanNode)
	visit = func(node networkLiveExitPlanNode) {
		if node.Relation == relation {
			scans = append(scans, strings.TrimSpace(node.NodeType+" "+node.Index))
		}
		for _, child := range node.Plans {
			visit(child)
		}
	}
	for _, plan := range plans {
		visit(plan.Plan)
	}
	return
}

// Pure: a strict proxy's held confirmed exit keeps its slot for a day from
// when it went down (owner decision, 2026-12-13: "Reserve for 24 h"), and a
// reserve that is not positive keeps nothing.
func TestUniqueExitStrictHeldReserveDefault(t *testing.T) {
	settings := DefaultUniqueExitSettings()
	connect.AssertEqual(t, settings.StrictHeldReserve, 24*time.Hour)
	connect.AssertEqual(t, settings.StrictHeldReserve, testStrictHeldReserve)
	now := server.NowUtc()
	connect.AssertEqual(t, *uniqueExitStrictHeldReservedSince(settings, now), now.Add(-24*time.Hour))
	settings.StrictHeldReserve = 0
	connect.AssertEqual(t, uniqueExitStrictHeldReservedSince(settings, now) == nil, true)
}
