package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// What the api reports for a live assignment. A strict proxy's device carries
// traffic only through a confirmed exit with no failing reason, so a strict
// exit reads assigned only then: pending before its first confirm, and held
// (replacing, with the failure) from the moment it is marked failing, before
// the sweeper's grace ends. The api reported both as assigned, so the
// Proxies list showed the exit's place while the proxy refused every
// connection. Auto and manual proxies have no gate and read as before.
func TestProxyExitApiStateReportsAStrictExitThatCarriesNoTraffic(t *testing.T) {
	type state struct {
		state  string
		reason string
	}
	for _, test := range []struct {
		name            string
		replaceMode     string
		proxyState      string
		proxyReason     string
		assignmentState string
		failingReason   string
		expected        state
	}{
		{"strict, never confirmed", UniqueExitReplaceStrict, ProxyExitStateAssigned, "", proxyExitAssignmentPending, "", state{ProxyExitStatePending, ""}},
		{"strict, confirmed", UniqueExitReplaceStrict, ProxyExitStateAssigned, "", proxyExitAssignmentActive, "", state{ProxyExitStateAssigned, ""}},
		{"strict, unreachable in the grace", UniqueExitReplaceStrict, ProxyExitStateAssigned, "", proxyExitAssignmentActive, ProxyExitReasonUnreachable, state{ProxyExitStateReplacing, ProxyExitReasonUnreachable}},
		{"strict, offline in the grace", UniqueExitReplaceStrict, ProxyExitStateAssigned, "", proxyExitAssignmentActive, ProxyExitReasonOffline, state{ProxyExitStateReplacing, ProxyExitReasonOffline}},
		{"strict, address changed before the sweep", UniqueExitReplaceStrict, ProxyExitStateAssigned, "", proxyExitAssignmentActive, ProxyExitReasonIpChanged, state{ProxyExitStateReplacing, ProxyExitReasonIpChanged}},
		{"strict, first confirm failed", UniqueExitReplaceStrict, ProxyExitStateAssigned, "", proxyExitAssignmentPending, ProxyExitReasonUnreachable, state{ProxyExitStateReplacing, ProxyExitReasonUnreachable}},
		{"strict, held by the sweeper", UniqueExitReplaceStrict, ProxyExitStateReplacing, ProxyExitReasonOffline, proxyExitAssignmentReplacing, ProxyExitReasonOffline, state{ProxyExitStateReplacing, ProxyExitReasonOffline}},
		{"manual, never confirmed", UniqueExitReplaceManual, ProxyExitStateAssigned, "", proxyExitAssignmentPending, "", state{ProxyExitStateAssigned, ""}},
		{"manual, offline in the grace", UniqueExitReplaceManual, ProxyExitStateAssigned, "", proxyExitAssignmentActive, ProxyExitReasonOffline, state{ProxyExitStateAssigned, ""}},
		{"manual, held by the sweeper", UniqueExitReplaceManual, ProxyExitStateReplacing, ProxyExitReasonManual, proxyExitAssignmentReplacing, ProxyExitReasonOffline, state{ProxyExitStateReplacing, ProxyExitReasonManual}},
		{"auto, never confirmed", UniqueExitReplaceAuto, ProxyExitStateAssigned, "", proxyExitAssignmentPending, "", state{ProxyExitStateAssigned, ""}},
		{"auto, offline in the grace", UniqueExitReplaceAuto, ProxyExitStateAssigned, "", proxyExitAssignmentActive, ProxyExitReasonOffline, state{ProxyExitStateAssigned, ""}},
		{"auto, waiting over a cap", UniqueExitReplaceAuto, ProxyExitStateReplacing, ProxyExitReasonCap, proxyExitAssignmentReplacing, ProxyExitReasonOffline, state{ProxyExitStateReplacing, ProxyExitReasonCap}},
		{"auto, without supply", UniqueExitReplaceAuto, ProxyExitStateNoSupply, ProxyExitReasonNoSupply, proxyExitAssignmentReplacing, ProxyExitReasonOffline, state{ProxyExitStateNoSupply, ProxyExitReasonNoSupply}},
		{"auto, replacing with no proxy reason", UniqueExitReplaceAuto, ProxyExitStateReplacing, "", proxyExitAssignmentReplacing, ProxyExitReasonVerdict, state{ProxyExitStateReplacing, ProxyExitReasonVerdict}},
	} {
		actualState, actualReason := proxyExitApiState(test.replaceMode, test.proxyState, test.proxyReason, test.assignmentState, test.failingReason)
		connect.AssertEqual(t, state{actualState, actualReason}, test.expected)
	}
}

// Through the api's reads: a strict proxy's created exit and its listed exit
// read pending until the device confirms it, and held from the device's
// unreachable report, before any sweep, until the pinned address answers
// again. A manual proxy in the same grace still reads assigned.
func TestStrictUniqueExitReadsPendingUntilConfirmedAndHeldWhileFailing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.230", "192.0.2.231"}, 2)
		keyOf := map[server.Id][]byte{}
		for _, provider := range providers {
			keyOf[provider.clientId] = UniqueExitEgressKey(provider.ip)
		}

		_, strictSession := testUniqueExitProNetwork(ctx)
		created := testAuthConfiguredProxy(t, strictSession, &ProxyConfig{UniqueExit: true, UniqueExitReplace: UniqueExitReplaceStrict})
		connect.AssertEqual(t, created.Error == nil, true)
		connect.AssertEqual(t, created.ProxyConfigResult.Exit.State, ProxyExitStatePending)
		connect.AssertEqual(t, created.ProxyConfigResult.Exit.StateReason, "")
		strict := *created.ClientId
		first := loadLiveProxyExitAssignment(ctx, strict)
		pending := GetProxyExits(ctx, []server.Id{strict})[strict]
		connect.AssertEqual(t, pending.State, ProxyExitStatePending)
		connect.AssertEqual(t, *pending.ExitId, first.AssignmentId)

		now := server.NowUtc()
		connect.AssertEqual(t, ConfirmProxyExit(ctx, strict, first.AssignmentId, keyOf[first.ProviderClientId], now), ProxyExitConfirmMatch)
		connect.AssertEqual(t, GetProxyExits(ctx, []server.Id{strict})[strict].State, ProxyExitStateAssigned)

		// the device's confirms fail: its gate closes at once, before the
		// sweeper's grace ends
		ReportProxyExitFailing(ctx, strict, first.AssignmentId, ProxyExitReasonUnreachable, now.Add(time.Minute))
		held := GetProxyExits(ctx, []server.Id{strict})[strict]
		connect.AssertEqual(t, held.State, ProxyExitStateReplacing)
		connect.AssertEqual(t, held.StateReason, ProxyExitReasonUnreachable)
		connect.AssertEqual(t, *held.ExitId, first.AssignmentId)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, strict).State, proxyExitAssignmentActive)

		// the pinned address answers again within the grace
		connect.AssertEqual(t, ConfirmProxyExit(ctx, strict, first.AssignmentId, keyOf[first.ProviderClientId], now.Add(90*time.Second)), ProxyExitConfirmMatch)
		reopened := GetProxyExits(ctx, []server.Id{strict})[strict]
		connect.AssertEqual(t, reopened.State, ProxyExitStateAssigned)
		connect.AssertEqual(t, reopened.StateReason, "")

		_, manualSession := testUniqueExitProNetwork(ctx)
		manualCreated := testAuthConfiguredProxy(t, manualSession, &ProxyConfig{UniqueExit: true, UniqueExitReplace: UniqueExitReplaceManual})
		connect.AssertEqual(t, manualCreated.Error == nil, true)
		connect.AssertEqual(t, manualCreated.ProxyConfigResult.Exit.State, ProxyExitStateAssigned)
		manual := *manualCreated.ClientId
		manualFirst := loadLiveProxyExitAssignment(ctx, manual)
		ReportProxyExitFailing(ctx, manual, manualFirst.AssignmentId, ProxyExitReasonUnreachable, now.Add(time.Minute))
		manualExit := GetProxyExits(ctx, []server.Id{manual})[manual]
		connect.AssertEqual(t, manualExit.State, ProxyExitStateAssigned)
		connect.AssertEqual(t, manualExit.StateReason, "")
	})
}
