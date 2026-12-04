package connect

// A client's removal at a full connect process, on the test database and Redis,
// when it reaches the process only by its notice and only by its key event.

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	connectlib "github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/internal/redisshardtest"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The exchange of a full connect process, with a removal that reaches it one way
// only.
func testExchangeClosesRemovedClientOneWay(t *testing.T, oneWay func(settings *ExchangeSettings), afterStart func(env *peerDiscoveryEnv)) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		server.Testing_EnableKeyspaceNotifications(ctx)
		delivery := localDeliveryTestInProcess
		subscribedBefore := clientRemovedTestEventCounts(t)["subscribed"]
		env := testing_newPeerDiscoveryEnvWithSettings(ctx, t, delivery.after(func(settings *ExchangeSettings) {
			settings.KeyEventDelivery.Enabled = true
			settings.KeyEventDelivery.CorrectivePollInterval = 10 * time.Minute
			settings.KeyEventDelivery.ResyncSpreadTimeout = 1 * time.Second
			oneWay(settings)
		}))
		defer env.Close()
		if !waitFor(ctx, 20*time.Second, func() bool {
			return subscribedBefore+16 <= clientRemovedTestEventCounts(t)["subscribed"]
		}) {
			t.Fatal("the exchange did not subscribe its notice channels")
		}
		afterStart(env)

		removedClientId, byClientJwt := env.authClient(&model.AuthNetworkClientArgs{Description: "removed"})
		liveClientId, byLiveClientJwt := env.authClient(&model.AuthNetworkClientArgs{Description: "live"})
		instanceId := server.NewId()
		client := env.newClient(removedClientId)
		defer client.Close()
		transport := env.newTransport(byClientJwt, instanceId, client.RouteManager())
		defer transport.Close()
		ws, closeWs, err := dialSessionAdmissionWithInstance(ctx, env, instanceId, "h1plus", byClientJwt, "")
		if err != nil {
			t.Fatal(err)
		}
		defer closeWs()
		liveClient := env.newClient(liveClientId)
		defer liveClient.Close()
		liveTransport := env.newTransport(byLiveClientJwt, server.NewId(), liveClient.RouteManager())
		defer liveTransport.Close()
		if !waitFor(ctx, 10*time.Second, func() bool {
			connections, _ := env.exchange.testingHoldsClient(removedClientId)
			liveConnections, _ := env.exchange.testingHoldsClient(liveClientId)
			return 2 <= connections && 0 < liveConnections
		}) {
			t.Fatal("the clients are not connected")
		}

		removedAt := time.Now()
		result, err := model.RemoveNetworkClient(&model.RemoveNetworkClientArgs{ClientId: removedClientId}, env.userSession)
		if err != nil || result.Error != nil {
			t.Fatalf("remove client: %v", err)
		}
		want := uint32(session.AuthorizationRejectedCloseCode - 4000)
		_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
		for {
			_, message, err := ws.ReadMessage()
			if err != nil {
				t.Fatalf("the removed client's transport closed without a typed close: %v", err)
			}
			if len(message) == 5 && message[0] == connectlib.TransportControlClose {
				if got := binary.BigEndian.Uint32(message[1:]); got != want {
					t.Fatalf("the removed client's transport closed with %d, want %d", got, want)
				}
				break
			}
		}
		if session.AuthorizationRecheckInterval <= time.Since(removedAt) {
			t.Fatal("the close came no sooner than the lease recheck")
		}
		if connections, _ := env.exchange.testingHoldsClient(liveClientId); connections == 0 {
			t.Fatal("the removal closed another client")
		}
	})
}

// A removal closes the client's transports by its notice alone: the key event
// path is off, as in a listener of the build after this one.
func TestExchangeClosesRemovedClientByNoticeAlone(t *testing.T) {
	testExchangeClosesRemovedClientOneWay(t, func(*ExchangeSettings) {}, func(env *peerDiscoveryEnv) {
		env.exchange.keyEventSubscriber.SetClientRemoved(nil)
	})
}

// A removal closes the client's transports by its key event alone: no notice
// reaches the exchange, as from a sender before the notices.
func TestExchangeClosesRemovedClientByKeyEventAlone(t *testing.T) {
	broker := redisshardtest.NewBroker()
	testExchangeClosesRemovedClientOneWay(t, func(settings *ExchangeSettings) {
		// channels that nobody publishes to
		settings.ClientRemovedNotices.SubscriptionSource = &server.RedisShardSubscriptionSource{
			Open: func(ctx context.Context, channel string) (server.RedisShardSubscription, error) {
				socket, err := broker.Open(ctx, channel)
				if err != nil {
					return nil, fmt.Errorf("synthetic channel: %w", err)
				}
				return socket, nil
			},
		}
	}, func(*peerDiscoveryEnv) {})
}
