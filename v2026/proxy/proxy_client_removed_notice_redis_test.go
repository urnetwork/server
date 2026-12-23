// The removal notices at the proxy on the test Redis.
package proxy

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/redisshardtest"
	"github.com/urnetwork/server/v2026/model"
)

// Settings whose flag reads find nothing, so that only a notice on the test
// Redis can close a device.
func clientRemovedTestNoticesOnlySettings() *ClientRemovedSettings {
	settings := DefaultClientRemovedSettings()
	settings.isClientRemoved = func(context.Context, server.Id) bool {
		return false
	}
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

// Notices published while a process had no subscription are gone. The next
// subscription reads the removed flags (on the test Redis) of the installed
// devices' clients, and closes the devices of the removed ones.
func TestClientRemovedResubscribeClosesDevicesRemovedWhileUnsubscribed(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// the broker stands for the cluster's sockets; the flags are Redis's
		broker := redisshardtest.NewBroker()
		broker.SetFailOpen(true)
		settings := DefaultClientRemovedSettings()
		// each opened device's own flag read, once it is over
		installReads := make(chan server.Id, 2)
		settings.isClientRemoved = func(ctx context.Context, clientId server.Id) bool {
			defer func() {
				installReads <- clientId
			}()
			return model.IsClientRemoved(ctx, clientId)
		}
		settings.Notices = clientRemovedTestNotices(broker, newClientRemovedTestFlags())
		settings.Notices.ReadRemovedClientIds = nil
		settings.Notices.Subscription.MinReconnectTimeout = 10 * time.Millisecond
		settings.Notices.Subscription.MaxReconnectTimeout = 10 * time.Millisecond
		fixture := newClientRemovedTestFixture(t, ctx, settings)
		defer fixture.close()
		clientA, clientB := server.NewId(), server.NewId()
		a1 := fixture.open(server.NewId(), clientA)
		b1 := fixture.open(server.NewId(), clientB)
		// every read of the live flags ends before the removal, so that only
		// the next subscription's can find it
		for range cap(installReads) {
			<-installReads
		}
		startClientRemovedTestSubscriptions(t, broker, 2)

		broker.SetFailOpen(true)
		broker.Migrate(clientRemovedTestChannels(broker)...)
		for 0 < broker.SubscriptionCount() {
			time.Sleep(time.Millisecond)
		}
		// its notice goes to Redis, where this process listens to nothing
		model.SetClientsRemoved(ctx, []server.Id{clientA})
		fixture.requireLive(a1)

		broker.SetFailOpen(false)
		fixture.waitClosed(a1)
		fixture.requireLive(b1)
	})
}
