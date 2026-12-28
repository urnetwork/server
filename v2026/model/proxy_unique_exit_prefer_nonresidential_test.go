package model

// Unlocked unique exits prefer non-residential exits (owner decision,
// 2026-12-13: "Prefer non-residential"). On Main (2026-12-13) every pin on the
// full reachable US residential providers belonged to an unlocked proxy: an
// unlocked draw is class-blind, and find-providers2 ranks residential natives
// first, so unlocked proxies took the few exits that residential-locked
// proxies can use, while thousands of other exits stayed free. These tests use
// only what the model had before the fix, so they run against it unchanged.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// The residential lock's read, admitting exactly the given providers.
func testResidentialExits(residentialClientIds ...server.Id) func() {
	residential := map[server.Id]bool{}
	for _, clientId := range residentialClientIds {
		residential[clientId] = true
	}
	return Testing_SetResidentialExitRead(func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
		admitted := map[server.Id]bool{}
		for _, clientId := range clientIds {
			if residential[clientId] {
				admitted[clientId] = true
			}
		}
		return admitted, nil
	})
}

// The cause, pinned: find-providers2 answers a residential exit first and a
// non-residential one after it, both free. Before the fix an unlocked create
// pinned the residential exit, the first in the draw's order; now it pins the
// other, and leaves the residential exit to the locked proxies.
func TestUniqueExitUnlockedDrawTakesANonResidentialExitFirst(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		providers = testExitProviders(ctx, []string{"192.0.2.160", "192.0.2.161"}, 2)
		residential, other := providers[0], providers[1]
		defer testResidentialExits(residential.clientId)()

		for _, replaceMode := range []string{UniqueExitReplaceAuto, UniqueExitReplaceStrict} {
			_, userSession := testUniqueExitProNetwork(ctx)
			created := testAuthConfiguredProxy(t, userSession, &ProxyConfig{UniqueExit: true, UniqueExitReplace: replaceMode})
			connect.AssertEqual(t, created.Error == nil, true)
			connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, *created.ClientId).ProviderClientId, other.clientId)
		}
	})
}

// find-providers2 ranks residential natives first, so a draw's first page can
// hold nothing else. An unlocked draw draws on, up to CandidateDraws, for the
// other exits. Before the fix it stopped at the first page, which had as many
// candidates as it wanted, all residential.
func TestUniqueExitUnlockedDrawLooksPastAPageOfResidentialExits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		providers = testExitProviders(ctx, []string{"192.0.2.162", "192.0.2.163", "192.0.2.164"}, 2)
		defer testResidentialExits(providers[0].clientId, providers[1].clientId)()
		settings := DefaultUniqueExitSettings()
		settings.CandidateCount = 2
		networkId, userSession := testUniqueExitProNetwork(ctx)

		candidates, err := drawUniqueExitCandidates(ctx, userSession, networkId, []*ProviderSpec{{BestAvailable: true}}, nil, "", settings, server.NowUtc(), 1)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(candidates), 1)
		connect.AssertEqual(t, candidates[0].ProviderClientId, providers[2].clientId)
	})
}

// An unlocked draw takes a residential exit when no other exit qualifies: none
// is drawn, or the others are at the pin cap.
func TestUniqueExitUnlockedDrawFallsBackToAResidentialExit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		residential := testExitProviders(ctx, []string{"192.0.2.165"}, 2)[0]
		other := testExitProviders(ctx, []string{"192.0.2.166"}, 2)[0]
		defer testResidentialExits(residential.clientId)()

		// only a residential exit
		providers = []*testExitProvider{residential}
		_, userSession := testUniqueExitProNetwork(ctx)
		created := testAuthUniqueExitProxy(t, userSession, "")
		connect.AssertEqual(t, created.Error == nil, true)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, *created.ClientId).ProviderClientId, residential.clientId)

		// the other exit is full
		providers = []*testExitProvider{other}
		for range DefaultUniqueExitSettings().PinsPerProvider {
			_, otherSession := testUniqueExitProNetwork(ctx)
			connect.AssertEqual(t, testAuthUniqueExitProxy(t, otherSession, "").Error == nil, true)
		}
		providers = []*testExitProvider{residential, other}
		_, lastSession := testUniqueExitProNetwork(ctx)
		last := testAuthUniqueExitProxy(t, lastSession, "")
		connect.AssertEqual(t, last.Error == nil, true)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, *last.ClientId).ProviderClientId, residential.clientId)
	})
}

// A residential-locked draw is unchanged: it takes the residential exit, the
// only kind it can, wherever the draw ranks the others.
func TestUniqueExitLockedDrawIsUnchangedByThePreference(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		providers = testExitProviders(ctx, []string{"192.0.2.167", "192.0.2.168"}, 2)
		residential := providers[1]
		defer testResidentialExits(residential.clientId)()

		_, userSession := testUniqueExitProNetwork(ctx)
		created := testAuthConfiguredProxy(t, userSession, &ProxyConfig{UniqueExit: true, ExitClass: ExitClassResidential})
		connect.AssertEqual(t, created.Error == nil, true)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, *created.ClientId).ProviderClientId, residential.clientId)
	})
}

// The proxy's own allocation, as a parked proxy's device loads
// (AllocateParkedProxyExit), draws as every allocation does: it moves the
// proxy to the non-residential exit. Before the fix it took the residential
// exit ranked first.
func TestUniqueExitParkedProxyMovesToANonResidentialExitFirst(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.169", "192.0.2.170", "192.0.2.171"}, 2)
		first, residential, other := providers[0], providers[1], providers[2]
		defer testResidentialExits(residential.clientId)()
		settings := DefaultUniqueExitSettings()

		proxy, _, parked, now := testParkedProxy(t, ctx, providers, signals, settings)
		connect.AssertEqual(t, parked.ProviderClientId, first.clientId)
		exit := AllocateParkedProxyExit(ctx, proxy, now)
		connect.AssertEqual(t, exit != nil, true)
		connect.AssertEqual(t, exit.ProviderClientId, other.clientId)
	})
}
