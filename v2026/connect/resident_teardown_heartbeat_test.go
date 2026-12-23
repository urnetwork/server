package connect

// A resident's teardown removes its client's registration only once the
// resident's registration heartbeat has stopped.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The heartbeat runs on its own goroutine, and the teardown removed the
// registration without waiting for it. A heartbeat on its way when the
// resident ended landed after the removal and put a hosted proxy's
// registration back, and the client's slot of the network's concurrent client
// limit stayed taken until the registration's ttl (ExchangeResidentTtl, five
// minutes). Now the teardown waits for the heartbeat to stop, then removes the
// registration.
func TestResidentTeardownRemovesRegistrationAfterItsHeartbeatStops(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		exchangeSettings := DefaultExchangeSettings()
		exchangeSettings.KeyEventDelivery.Enabled = false
		exchangeSettings.EnableNetworkPeers = true
		// the first heartbeat comes a quarter ttl after the resident starts,
		// long before the resident could idle out at the full ttl
		exchangeSettings.ExchangeResidentTtl = 8 * time.Second
		exchange := NewExchange(
			ctx,
			"host0",
			"test",
			"test",
			map[int]int{},
			map[string]string{"host0": "127.0.0.1"},
			exchangeSettings,
		)
		defer func() {
			exchange.Close()
			if !exchange.WaitForIdle(ctx) {
				t.Error("the exchange did not join its residents")
			}
		}()

		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "residentTeardownHeartbeat", userId)
		clientId := server.NewId()
		model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "synthetic", "synthetic")
		// a hosted proxy: its heartbeat is its registration
		exchange.residentProfileForTest = func(context.Context, server.Id) (server.Id, bool, model.NetworkPeerCategory, *model.NetworkPeer, bool) {
			return networkId, true, model.NetworkPeerCategoryProxy, &model.NetworkPeer{ClientId: clientId}, true
		}

		heartbeatStarted := make(chan struct{})
		heartbeatLanded := make(chan struct{})
		joinStarted := make(chan struct{})
		torndown := make(chan struct{})
		var heartbeatOnce, joinOnce, teardownOnce sync.Once
		exchange.refreshResidentRegistrationForTest = func(*Resident) bool {
			heartbeatOnce.Do(func() { close(heartbeatStarted) })
			// the heartbeat's write was sent before the resident ended: it
			// lands once the teardown is done, or once the teardown waits for
			// the heartbeat
			select {
			case <-torndown:
			case <-joinStarted:
			case <-ctx.Done():
			}
			model.AddNetworkProxyPeer(context.Background(), networkId, clientId, exchangeSettings.ExchangeResidentTtl)
			close(heartbeatLanded)
			return false
		}
		exchange.beforeResidentRegistrationRefreshJoinForTest = func(*Resident) {
			joinOnce.Do(func() { close(joinStarted) })
		}
		exchange.afterResidentTeardownForTest = func(*Resident) {
			teardownOnce.Do(func() { close(torndown) })
		}
		wait := func(event <-chan struct{}, name string) {
			t.Helper()
			select {
			case <-event:
			case <-ctx.Done():
				t.Fatalf("%s never came", name)
			}
		}

		if !exchange.NominateLocalResidentWithContext(ctx, clientId, server.NewId(), nil) {
			t.Fatal("the client's resident was not nominated")
		}
		wait(heartbeatStarted, "the heartbeat")

		// the client leaves while its heartbeat is on its way
		exchange.stateLock.Lock()
		resident := exchange.residents[clientId]
		exchange.stateLock.Unlock()
		if resident == nil {
			t.Fatal("no local resident for the client")
		}
		resident.Cancel()
		wait(torndown, "the teardown")
		wait(heartbeatLanded, "the heartbeat's write")

		connect.AssertEqual(t, model.GetNetworkConnectedCount(ctx, networkId), 0)
	})
}
