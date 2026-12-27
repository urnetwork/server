package model

// A held strict exit keeps its slot (owner decision, 2026-12-13: "Reserve for
// 24 h"). A strict proxy whose exit goes down is held, and reopens only on the
// same address. Before the fix the held exit took no slot of its provider, so
// other networks' draws filled the provider while the exit was down, and when
// the same address answered again the proxy could not reopen. These tests use
// only what the model had before the fix, with the new default as a literal,
// so they run against it unchanged: a strict proxy's confirmed exit keeps its
// slot for 24 hours from when it went down.

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// UniqueExitSettings.StrictHeldReserve, the default the tests below are
// written against
const testStrictHeldReserve = 24 * time.Hour

// The cause, pinned: a strict proxy's provider goes offline, and its exit is
// held. The provider comes back, and before the proxy's device checks again
// two other networks' proxies take the provider's other slots. Before the fix
// the held exit took no slot: a third network got the strict proxy's slot, and
// the check that then saw the same address found the provider full and left
// the proxy closed. Now the held exit keeps its slot: the third network is
// refused, by its draw and by the insert's own count under the provider's
// lock, and the check reopens the proxy on the same exit.
func TestStrictUniqueExitHeldKeepsItsSlotForItsAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.150"}, 2)
		provider := providers[0]
		settings := DefaultUniqueExitSettings()
		strict := newTestStrictExit(t, ctx, providers, "")
		connect.AssertEqual(t, strict.provider, provider.clientId)

		// the provider goes offline: the sweep marks the exit, and holds it
		// past the grace
		signals.set(map[server.Id]bool{provider.clientId: true}, nil)
		connect.AssertEqual(t, strict.sweep(ctx).MarkedFailingCount, 1)
		connect.AssertEqual(t, strict.sweep(ctx).HeldCount, 1)
		strict.assertHeld(t, ctx, ProxyExitReasonOffline)

		// it is back, and other networks' proxies take its other slots
		signals.set(nil, nil)
		for range settings.PinsPerProvider - 1 {
			_, otherSession := testUniqueExitProNetwork(ctx)
			other := testAuthUniqueExitProxy(t, otherSession, "")
			connect.AssertEqual(t, other.Error == nil, true)
			connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, *other.ClientId).ProviderClientId, provider.clientId)
		}

		// the held exit's slot is kept: a third network is refused
		thirdNetworkId, thirdSession := testUniqueExitProNetwork(ctx)
		connect.AssertEqual(t, testNoUniqueSupply(testAuthUniqueExitProxy(t, thirdSession, "")), true)
		// and so is an insert whose draw read the provider before the exit was
		// held: the insert counts again, under the provider's lock
		var pinned *proxyExitAssignment
		server.Tx(ctx, func(tx server.PgTx) {
			pinned = insertProxyExitAssignmentInTx(ctx, tx, thirdNetworkId, server.NewId(), []*uniqueExitCandidate{{
				ProviderClientId: provider.clientId,
				EgressKey:        strict.key,
				CountryCode:      "us",
				Stable:           true,
			}}, settings, server.NowUtc())
		})
		connect.AssertEqual(t, pinned == nil, true)

		// the proxy's device checks, and sees the same address: the proxy
		// reopens on its exit
		connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmMatch)
		strict.assertAssigned(t, ctx)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, strict.proxy).AssignmentId, strict.assignment)
	})
}

// A held strict exit keeps its slot for a day from when it went down, and no
// longer. By a clock a day on, less a second, another network can neither draw
// the provider nor pin it; a second past the day it can do both, and the
// proxy, whose device then reaches its exit on the same address, finds the
// provider full and stays held, with its failure as the reason, until it is
// rotated. Before the fix the held exit kept no slot at any time.
func TestStrictUniqueExitHeldSlotFreesADayAfterTheExitWentDown(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.151"}, 2)
		provider := providers[0]
		settings := DefaultUniqueExitSettings()
		strict := newTestStrictExit(t, ctx, providers, "")
		// two other networks' proxies in use on the provider, confirmed: they
		// keep their slots however long
		for range settings.PinsPerProvider - 1 {
			_, otherSession := testUniqueExitProNetwork(ctx)
			other := *testAuthUniqueExitProxy(t, otherSession, "").ClientId
			otherPin := loadLiveProxyExitAssignment(ctx, other)
			connect.AssertEqual(t, otherPin.ProviderClientId, provider.clientId)
			connect.AssertEqual(t, ConfirmProxyExit(ctx, other, otherPin.AssignmentId, strict.key, strict.now), ProxyExitConfirmMatch)
		}

		// the proxy's device cannot reach its exit, and the sweep holds it past
		// the grace
		wentDown := strict.now
		ReportProxyExitFailing(ctx, strict.proxy, strict.assignment, ProxyExitReasonUnreachable, wentDown)
		connect.AssertEqual(t, strict.sweep(ctx).HeldCount, 1)
		strict.assertHeld(t, ctx, ProxyExitReasonUnreachable)

		// a fourth network's draw, and its insert, by the given clock. The
		// provider is probed through the day, so its key stays fresh
		fourthNetworkId, fourthSession := testUniqueExitProNetwork(ctx)
		fourthProxy := server.NewId()
		drawn := func(now time.Time) bool {
			SetProviderEgressKey(ctx, provider.clientId, provider.ip, now.Add(-time.Minute))
			candidates, err := drawUniqueExitCandidates(ctx, fourthSession, fourthNetworkId, []*ProviderSpec{{BestAvailable: true}}, nil, "", settings, now, 16)
			connect.AssertEqual(t, err, nil)
			return 0 < len(candidates)
		}
		pin := func(now time.Time) (pinned *proxyExitAssignment) {
			server.Tx(ctx, func(tx server.PgTx) {
				pinned = insertProxyExitAssignmentInTx(ctx, tx, fourthNetworkId, fourthProxy, []*uniqueExitCandidate{{
					ProviderClientId: provider.clientId,
					EgressKey:        strict.key,
					CountryCode:      "us",
					Stable:           true,
				}}, settings, now)
			})
			return
		}

		// the insert counts under the provider's lock, whatever its draw read
		within := wentDown.Add(testStrictHeldReserve - time.Second)
		connect.AssertEqual(t, pin(within) == nil, true)
		connect.AssertEqual(t, drawn(within), false)

		after := wentDown.Add(testStrictHeldReserve + time.Second)
		connect.AssertEqual(t, drawn(after), true)
		pinned := pin(after)
		connect.AssertEqual(t, pinned != nil, true)
		connect.AssertEqual(t, pinned.ProviderClientId, provider.clientId)

		// the proxy's device reaches its exit again, on the same address
		strict.now = after
		connect.AssertEqual(t, strict.check(ctx), ProxyExitConfirmStale)
		strict.assertHeld(t, ctx, ProxyExitReasonUnreachable)
		connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, strict.proxy).AssignmentId, strict.assignment)
	})
}

// Only a strict proxy's confirmed exit keeps its slot while it is held. A held
// manual or auto exit, and a held strict exit that its device never
// confirmed, keep none, as before: once all three are held, other networks
// take every slot of their provider.
func TestUniqueExitHeldManualAutoAndUnconfirmedStrictExitsKeepNoSlot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		providers = testExitProviders(ctx, []string{"192.0.2.153"}, 2)
		provider := providers[0]
		key := UniqueExitEgressKey(provider.ip)
		settings := DefaultUniqueExitSettings()
		now := server.NowUtc()

		create := func(replaceMode string) *proxyExitAssignment {
			_, userSession := testUniqueExitProNetwork(ctx)
			created := testAuthConfiguredProxy(t, userSession, &ProxyConfig{UniqueExit: true, UniqueExitReplace: replaceMode})
			connect.AssertEqual(t, created.Error == nil, true)
			pin := loadLiveProxyExitAssignment(ctx, *created.ClientId)
			connect.AssertEqual(t, pin.ProviderClientId, provider.clientId)
			return pin
		}
		manual := create(UniqueExitReplaceManual)
		auto := create(UniqueExitReplaceAuto)
		unconfirmed := create(UniqueExitReplaceStrict)
		for _, pin := range []*proxyExitAssignment{manual, auto} {
			connect.AssertEqual(t, ConfirmProxyExit(ctx, pin.ProxyClientId, pin.AssignmentId, key, now), ProxyExitConfirmMatch)
		}

		// each device reports its exit unreachable, and the sweep holds all
		// three past the grace: manual and strict hold, and auto finds no other
		// exit
		for _, pin := range []*proxyExitAssignment{manual, auto, unconfirmed} {
			ReportProxyExitFailing(ctx, pin.ProxyClientId, pin.AssignmentId, ProxyExitReasonUnreachable, now)
		}
		connect.AssertEqual(t, SweepProxyExits(ctx, now.Add(settings.ReplacementGrace+time.Second), settings, nil).HeldCount, 3)
		for _, pin := range []*proxyExitAssignment{manual, auto, unconfirmed} {
			live := loadLiveProxyExitAssignment(ctx, pin.ProxyClientId)
			connect.AssertEqual(t, live.AssignmentId, pin.AssignmentId)
			connect.AssertEqual(t, live.State, proxyExitAssignmentReplacing)
		}

		for range settings.PinsPerProvider {
			_, otherSession := testUniqueExitProNetwork(ctx)
			other := testAuthUniqueExitProxy(t, otherSession, "")
			connect.AssertEqual(t, other.Error == nil, true)
			connect.AssertEqual(t, loadLiveProxyExitAssignment(ctx, *other.ClientId).ProviderClientId, provider.clientId)
		}
		_, lastSession := testUniqueExitProNetwork(ctx)
		connect.AssertEqual(t, testNoUniqueSupply(testAuthUniqueExitProxy(t, lastSession, "")), true)
	})
}

// The usable supply gauge counts the slot a held strict exit keeps as taken,
// as a draw does: a provider with its other slots pinned and a strict exit
// held within the day reads full. A strict exit held past the day, a held
// manual exit and a held strict exit never confirmed keep nothing, so their
// providers read free. Before the fix all four read free.
func TestUniqueExitResidentialUsableSupplyCountsAKeptSlotAsTaken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		ohio := &Location{LocationType: LocationTypeCity, City: "Columbus", Region: "Ohio", Country: "United States", CountryCode: "us"}
		CreateLocation(ctx, ohio)
		now := server.NowUtc()
		settings := DefaultUniqueExitSettings()

		// a residential provider that a locked draw could take
		provider := func(address string) server.Id {
			clientId := server.NewId()
			SetProviderEgressLocation(ctx, &ProviderEgressLocation{
				ClientId:    clientId,
				LocationId:  ohio.LocationId,
				CountryCode: ohio.CountryCode,
				ObservedAt:  now,
			})
			for i := range 2 {
				SetProviderEgressKeyAndClass(ctx, clientId, netip.MustParseAddr(address), ProviderEgressClassResidential, 1_764_000_000, now.Add(time.Duration(i-2)*time.Minute))
			}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO network_client_location_reliability (
							client_id,
							update_block_number,
							country_location_id,
							client_address_hash_count,
							location_count,
							connected,
							arin_risk,
							arin_non_quality
						)
						VALUES ($1, 1, $2, 1, 1, true, false, false)
					`,
					clientId,
					ohio.CountryLocationId,
				))
			})
			return clientId
		}
		kept := provider("198.51.100.90")
		lapsed := provider("198.51.100.91")
		manual := provider("198.51.100.92")
		unconfirmed := provider("198.51.100.93")

		// a hosted proxy's exit: its assignment, its proxy's mode and its
		// hosted device
		exit := func(providerClientId server.Id, replaceMode string, state string, confirmedAt *time.Time, failingSince *time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				proxyClientId := server.NewId()
				networkId := server.NewId()
				failingReason := ""
				if failingSince != nil {
					failingReason = ProxyExitReasonUnreachable
				}
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO proxy_exit_assignment (
							assignment_id,
							network_id,
							proxy_client_id,
							provider_client_id,
							egress_key,
							state,
							assigned_at,
							confirmed_at,
							failing_since,
							failing_reason
						)
						VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
					`,
					server.NewId(),
					networkId,
					proxyClientId,
					providerClientId,
					proxyClientId.Bytes(),
					state,
					now.Add(-2*testStrictHeldReserve).UTC(),
					confirmedAt,
					failingSince,
					failingReason,
				))
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO proxy_unique_exit (proxy_client_id, network_id, replace_mode, specs_json, state, create_time, update_time)
						VALUES ($1, $2, $3, '[]', $4, $5, $5)
					`,
					proxyClientId,
					networkId,
					replaceMode,
					ProxyExitStateReplacing,
					now.UTC(),
				))
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO proxy_device_config (proxy_id, client_id, instance_id, config_json) VALUES ($1, $2, $3, '{}')`,
					server.NewId(),
					proxyClientId,
					server.NewId(),
				))
			})
		}
		confirmed := now.Add(-2 * testStrictHeldReserve)
		for _, providerClientId := range []server.Id{kept, lapsed, manual, unconfirmed} {
			for range settings.PinsPerProvider - 1 {
				exit(providerClientId, UniqueExitReplaceAuto, proxyExitAssignmentActive, &confirmed, nil)
			}
		}
		downWithinTheDay := now.Add(-time.Hour)
		downPastTheDay := now.Add(-testStrictHeldReserve - time.Hour)
		exit(kept, UniqueExitReplaceStrict, proxyExitAssignmentReplacing, &confirmed, &downWithinTheDay)
		exit(lapsed, UniqueExitReplaceStrict, proxyExitAssignmentReplacing, &confirmed, &downPastTheDay)
		exit(manual, UniqueExitReplaceManual, proxyExitAssignmentReplacing, &confirmed, &downWithinTheDay)
		exit(unconfirmed, UniqueExitReplaceStrict, proxyExitAssignmentReplacing, nil, &downWithinTheDay)

		passing := true
		defer Testing_SetUniqueExitSupplyDecisions(func(ctx context.Context, cohort []*uniqueExitResidentialSupplyProvider) map[server.Id]providerEgressDecision {
			decisions := map[server.Id]providerEgressDecision{}
			for _, member := range cohort {
				facts := providerEgressFacts{egressQuality: &passing, qualityRunsMet: true, speedRunsMet: true, modernOutcome: ProviderModernOutcomeModern}
				decisions[member.clientId] = decideProviderEgress(&facts, true)
			}
			return decisions
		})()
		defer Testing_SetUniqueExitProviderSignals(
			func(ctx context.Context, clientIds []server.Id, now time.Time) (map[server.Id]bool, error) {
				return map[server.Id]bool{}, nil
			},
			func(ctx context.Context, clientIds []server.Id) (map[server.Id]bool, error) {
				return map[server.Id]bool{}, nil
			},
		)()
		defer Testing_SetUniqueExitSlotLike(func(ctx context.Context, clientIds []server.Id, settings *UniqueExitSettings) map[server.Id]bool {
			return map[server.Id]bool{}
		})()

		setUniqueExitResidentialUsableGauge(ctx, now, settings)
		usable := func(slots string) float64 {
			return testutil.ToFloat64(proxyUniqueExitResidentialUsableKeys.WithLabelValues("us", "Ohio", slots))
		}
		connect.AssertEqual(t, usable(UniqueExitSupplySlotsFull), float64(1))
		connect.AssertEqual(t, usable(UniqueExitSupplySlotsFree), float64(3))
	})
}
