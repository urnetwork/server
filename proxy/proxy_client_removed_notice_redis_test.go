// The removal notices at the proxy on the test Redis: by the notice alone, by
// the flag's key event alone, as from a sender before the notices, and by both.
package proxy

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Settings whose key events and flag reads find nothing, so that only a notice
// on the test Redis can close a device.
func clientRemovedTestNoticesOnlySettings() *ClientRemovedSettings {
	settings := clientRemovedTestSettings(make(clientRemovedTestSubscriptions), func(context.Context, server.Id) bool {
		return false
	})
	settings.Notices = model.DefaultClientRemovedNoticeSettings()
	settings.Notices.ReadRemovedClientIds = func(context.Context, []server.Id) ([]server.Id, int) {
		return nil, 0
	}
	return settings
}

// The test Redis delivers a removal's notice to the proxy, which closes exactly
// the removed client's devices by it alone.
func TestClientRemovedNoticeOnRedisClosesClientDevices(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fixture := newClientRemovedTestFixture(t, ctx, clientRemovedTestNoticesOnlySettings())
		defer fixture.close()
		clientA, clientB := server.NewId(), server.NewId()
		proxyB1 := server.NewId()
		a1 := fixture.open(server.NewId(), clientA)
		a2 := fixture.open(server.NewId(), clientA)
		b1 := fixture.open(proxyB1, clientB)

		countsBefore := clientRemovedTestCloseCounts()
		fixture.removeUntilClosed(ctx, clientA, a1, a2)
		fixture.requireLive(b1)
		fixture.requireIndex(clientDeviceIndex{
			clientB: {proxyB1: b1},
		})
		if closed := clientRemovedTestCloseCounts()["notice"] - countsBefore["notice"]; closed != 2 {
			t.Fatalf("the notice closed %v devices, want 2", closed)
		}
	})
}

// A sender before the notices sets the flag and nothing else. A proxy of this
// build still closes the client's devices, on the flag's key event.
func TestClientRemovedFlagOfAnOlderSenderClosesClientDevices(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		server.Testing_EnableKeyspaceNotifications(ctx)
		settings := clientRemovedTestEventsOnlySettings()
		settings.Notices = model.DefaultClientRemovedNoticeSettings()
		settings.Notices.ReadRemovedClientIds = func(context.Context, []server.Id) ([]server.Id, int) {
			return nil, 0
		}
		fixture := newClientRemovedTestFixture(t, ctx, settings)
		defer fixture.close()
		clientA := server.NewId()
		a1 := fixture.open(server.NewId(), clientA)
		b1 := fixture.open(server.NewId(), server.NewId())

		countsBefore := clientRemovedTestCloseCounts()
		// the subscription may not be live when the first SET lands
		deadline := time.Now().Add(15 * time.Second)
		for closed := false; !closed; {
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.Set(ctx, clientRemovedTestKey(clientA), time.Now().UnixMilli(), time.Hour).Err())
			})
			select {
			case <-fixture.closedNotify(a1):
				closed = true
			case <-time.After(200 * time.Millisecond):
				if deadline.Before(time.Now()) {
					t.Fatal("the flag's key event did not close the device")
				}
			}
		}
		fixture.requireLive(b1)
		counts := clientRemovedTestCloseCounts()
		if counts["event"]-countsBefore["event"] != 1 || counts["notice"] != countsBefore["notice"] {
			t.Fatalf("the older sender's removal closed %v (before %v), want one device by its event", counts, countsBefore)
		}
	})
}

// A removal of this build's sender reaches the proxy both ways on the test
// Redis. Its devices close once, whichever comes first.
func TestClientRemovedBothWaysOnRedisClosesDevicesOnce(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		server.Testing_EnableKeyspaceNotifications(ctx)
		settings := DefaultClientRemovedSettings()
		settings.ResubscribeTimeout = 10 * time.Millisecond
		fixture := newClientRemovedTestFixture(t, ctx, settings)
		defer fixture.close()
		probeClientId := server.NewId()
		probe := fixture.open(server.NewId(), probeClientId)
		// the subscriptions are live once a removal closes the probe
		fixture.removeUntilClosed(ctx, probeClientId, probe)

		totalBefore := clientRemovedTestCloseTotal()
		clientIds, devices := []server.Id{}, []*ProxyDevice{}
		for range 64 {
			clientId := server.NewId()
			clientIds = append(clientIds, clientId)
			// without workers: a canceled device stays, so that the second report
			// finds it
			devices = append(devices, fixture.install(server.NewId(), clientId))
		}
		live := fixture.install(server.NewId(), server.NewId())
		model.SetClientsRemoved(ctx, clientIds)
		fixture.waitCanceled(devices...)
		// the other way's reports would follow at once
		time.Sleep(200 * time.Millisecond)
		fixture.requireLive(live)
		if total := clientRemovedTestCloseTotal() - totalBefore; total != float64(len(devices)) {
			t.Fatalf("the removals counted %v closed devices, want one for each of the %d", total, len(devices))
		}
	})
}
