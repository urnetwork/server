package model

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A released exit was kept 90 days with its exact-address key and its place,
// usually in the user's own country. Now it is kept 25 hours, an hour past the
// day its provider stays excluded from the proxy's next draw, which reads it
// (owner decision, 2026-12-12: "25 h, key and place gone").
func TestUniqueExitReleasedRetentionCoversTheExclusionAndNoMore(t *testing.T) {
	settings := DefaultUniqueExitSettings()
	if settings.ReleasedRetention <= settings.ReleasedProviderExclusion {
		t.Fatalf("released exits are kept %s, no longer than the %s exclusion that reads them", settings.ReleasedRetention, settings.ReleasedProviderExclusion)
	}
	if want := settings.ReleasedProviderExclusion + time.Hour; settings.ReleasedRetention != want {
		t.Fatalf("released exits are kept %s, want %s", settings.ReleasedRetention, want)
	}
}

// One released assignment as stored.
type testReleasedExit struct {
	networkId, proxyClientId, providerClientId server.Id
	egressKey                                  []byte
	locationId                                 *server.Id
	countryCode                                string
	estimatedBytesPerSecond                    int64
	assignedAt                                 time.Time
	confirmedAt, releasedAt                    *time.Time
	releaseReason, state                       string
}

func testLoadExitAssignment(t testing.TB, ctx context.Context, assignmentId server.Id) *testReleasedExit {
	t.Helper()
	var exit *testReleasedExit
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					network_id, proxy_client_id, provider_client_id, egress_key, location_id, country_code,
					estimated_bytes_per_second, assigned_at, confirmed_at, released_at, release_reason, state
				FROM proxy_exit_assignment
				WHERE assignment_id = $1
			`,
			assignmentId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				exit = &testReleasedExit{}
				server.Raise(result.Scan(
					&exit.networkId, &exit.proxyClientId, &exit.providerClientId, &exit.egressKey, &exit.locationId, &exit.countryCode,
					&exit.estimatedBytesPerSecond, &exit.assignedAt, &exit.confirmedAt, &exit.releasedAt, &exit.releaseReason, &exit.state,
				))
			}
		})
	})
	return exit
}

func testSetReleasedAt(ctx context.Context, assignmentId server.Id, releasedAt time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE proxy_exit_assignment SET released_at = $2 WHERE assignment_id = $1`, assignmentId, releasedAt.UTC()))
	})
}

// A released exit keeps, from the sweep after its release, only its account,
// device, provider, times and reason: its key, place, throughput and last
// confirm go. It still excludes its provider from the proxy's draws for a day,
// and it is deleted 25 hours after its release. An exit released and put back
// in one transaction, as a replacement that finds every candidate taken puts
// it back, keeps all of it.
func TestSweepProxyExitsStripsAReleasedExitAndDeletesItAfter25Hours(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		rotateNow := server.NowUtc()
		defer Testing_SetUniqueExitRotateNow(func() time.Time { return rotateNow })()
		providers = testExitProviders(ctx, []string{"192.0.2.180", "192.0.2.181"}, 2)
		networkId, userSession := testUniqueExitProNetwork(ctx)
		proxyClientId := *testAuthUniqueExitProxy(t, userSession, "").ClientId
		first := loadLiveProxyExitAssignment(ctx, proxyClientId)
		connect.AssertEqual(t, ConfirmProxyExit(ctx, proxyClientId, first.AssignmentId, first.EgressKey, server.NowUtc()), ProxyExitConfirmMatch)

		// released and put back in one transaction: nothing is stripped
		server.Tx(ctx, func(tx server.PgTx) {
			live := loadLiveProxyExitAssignmentInTx(ctx, tx, proxyClientId)
			if !releaseProxyExitAssignmentInTx(ctx, tx, live, ProxyExitReasonRotate, server.NowUtc()) {
				t.Fatal("the exit was not released")
			}
			server.RaisePgResult(tx.Exec(ctx, `UPDATE proxy_exit_assignment SET state = $2, released_at = NULL, release_reason = '' WHERE assignment_id = $1`, live.AssignmentId, live.State))
		})
		SweepProxyExits(ctx, server.NowUtc(), DefaultUniqueExitSettings(), nil)
		restored := testLoadExitAssignment(t, ctx, first.AssignmentId)
		if restored.state != proxyExitAssignmentActive || !bytes.Equal(restored.egressKey, first.EgressKey) || restored.locationId == nil || restored.confirmedAt == nil {
			t.Fatalf("the exit put back lost its key, place or confirm: %+v", restored)
		}

		// rotated: the first exit is released, and the sweep strips it
		rotated, err := RotateProxyExit(&RotateProxyExitArgs{ClientId: proxyClientId}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, rotated.Error == nil, true)
		sweep := SweepProxyExits(ctx, server.NowUtc(), DefaultUniqueExitSettings(), nil)
		connect.AssertEqual(t, sweep.StrippedCount, 1)
		released := testLoadExitAssignment(t, ctx, first.AssignmentId)
		switch {
		case released.state != proxyExitAssignmentReleased:
			t.Fatalf("the rotated exit is %s", released.state)
		case len(released.egressKey) != 0 || released.locationId != nil || released.countryCode != "" || released.estimatedBytesPerSecond != 0 || released.confirmedAt != nil:
			t.Fatalf("the released exit keeps its key, place, throughput or confirm: %+v", released)
		case released.networkId != networkId || released.proxyClientId != proxyClientId || released.providerClientId != first.ProviderClientId ||
			!released.assignedAt.Equal(first.AssignedAt) || released.releasedAt == nil || released.releaseReason != ProxyExitReasonRotate:
			t.Fatalf("the released exit lost its account, device, provider, times or reason: %+v", released)
		}
		// the proxy's live exit keeps all of it
		second := loadLiveProxyExitAssignment(ctx, proxyClientId)
		if live := testLoadExitAssignment(t, ctx, second.AssignmentId); len(live.egressKey) == 0 || live.locationId == nil {
			t.Fatalf("the sweep stripped the live exit: %+v", live)
		}

		// at 23 hours the stripped row still excludes its provider
		now := server.NowUtc()
		testSetReleasedAt(ctx, first.AssignmentId, now.Add(-23*time.Hour))
		excluded := recentlyReleasedProviderIds(ctx, proxyClientId, now.Add(-DefaultUniqueExitSettings().ReleasedProviderExclusion))
		if len(excluded) != 1 || excluded[0] != first.ProviderClientId {
			t.Fatalf("23 hours after its release the provider is not excluded: %v", excluded)
		}

		// kept at 24h59m, deleted at 25h01m
		testSetReleasedAt(ctx, first.AssignmentId, now.Add(-(24*time.Hour + 59*time.Minute)))
		connect.AssertEqual(t, SweepProxyExits(ctx, now, DefaultUniqueExitSettings(), nil).DeletedCount, 0)
		if testLoadExitAssignment(t, ctx, first.AssignmentId) == nil {
			t.Fatal("the released exit was deleted before 25 hours")
		}
		testSetReleasedAt(ctx, first.AssignmentId, now.Add(-(25*time.Hour + time.Minute)))
		connect.AssertEqual(t, SweepProxyExits(ctx, now, DefaultUniqueExitSettings(), nil).DeletedCount, 1)
		if testLoadExitAssignment(t, ctx, first.AssignmentId) != nil {
			t.Fatal("the released exit is kept past 25 hours")
		}
	})
}

// A strict exit held while its provider is gone, a client removed or an
// account deleted, kept that provider's exact-address key for as long as the
// customer left it held. The sweep scrubs it: the exit stays held, and no
// check can reopen it, as nothing can answer from that provider again. A held
// exit whose provider is still a client keeps its key.
func TestSweepProxyExitsScrubsTheKeyOfAHeldExitWhoseProviderIsGone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		all := testExitProviders(ctx, []string{"192.0.2.182", "192.0.2.183", "192.0.2.184", "192.0.2.185"}, 2)
		// each exit draws from providers of its own
		providers = all[:2]
		gone := newTestStrictExit(t, ctx, providers, "")
		providers = all[2:]
		kept := newTestStrictExit(t, ctx, providers, "")
		providers = all

		signals.set(nil, map[server.Id]bool{gone.provider: true, kept.provider: true})
		gone.sweep(ctx)
		gone.assertHeld(t, ctx, ProxyExitReasonVerdict)
		kept.assertHeld(t, ctx, ProxyExitReasonVerdict)

		// the provider's client is removed
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, gone.provider))
		})
		connect.AssertEqual(t, gone.sweep(ctx).ScrubbedCount, 1)
		if held := testLoadExitAssignment(t, ctx, gone.assignment); held.state != proxyExitAssignmentReplacing || len(held.egressKey) != 0 {
			t.Fatalf("the held exit of a gone provider: %s with a %d-byte key, want held and keyless", held.state, len(held.egressKey))
		}
		if held := testLoadExitAssignment(t, ctx, kept.assignment); !bytes.Equal(held.egressKey, kept.key) {
			t.Fatal("the held exit of a provider that is still a client lost its key")
		}

		// the verdict clears: the exit whose provider is still a client
		// reopens at its check; the other stays held
		signals.set(nil, nil)
		connect.AssertEqual(t, kept.check(ctx), ProxyExitConfirmMatch)
		kept.assertAssigned(t, ctx)
		connect.AssertEqual(t, gone.check(ctx), ProxyExitConfirmStale)
		gone.assertHeld(t, ctx, ProxyExitReasonVerdict)
		gone.sweep(ctx)
		gone.assertHeld(t, ctx, ProxyExitReasonVerdict)
	})
}
