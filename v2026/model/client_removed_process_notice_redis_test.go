package model

// A removal's notices to the connect processes its client is connected to, on
// the test Postgres and Redis: the routes the removal's transaction reads from
// the connection rows that ConnectNetworkClient writes, through process churn.

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Main 12-17 (CPUOPT20 item 5): an api removal's notice went on its client's
// bucket channel alone, which every connect process read. It now also goes on
// the channel of each connect process the client is connected to when the
// removal's transaction reads the connection rows, which each process writes
// under its own host, service and block: after a move, to the process the
// client is connected to now and not to the one it left; during a reconnect,
// to both. Fails before: nothing reached a process channel.
func TestRemoveNetworkClientNoticesFollowTheClientsConnections(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("removalroutes%s", server.NewId()), server.NewId())
		moved, reconnecting := server.NewId(), server.NewId()
		for _, clientId := range []server.Id{moved, reconnecting} {
			Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
		}
		handlerId := CreateNetworkClientHandler(ctx)

		// three synthetic connect processes, each writing its connection rows
		// under its own identity
		suffix := server.NewId().String()[24:]
		hosts := []string{"synthetic-routes-1-" + suffix, "synthetic-routes-2-" + suffix, "synthetic-routes-3-" + suffix}
		channels := []string{}
		for _, host := range hosts {
			channels = append(channels, ClientRemovedProcessChannel(host, "connect", "g1"))
		}
		connectOn := func(process int, clientId server.Id) server.Id {
			t.Setenv("WARP_HOST", hosts[process])
			t.Setenv("WARP_SERVICE", "connect")
			t.Setenv("WARP_BLOCK", "g1")
			connectionId, _, _, _, err := ConnectNetworkClient(ctx, clientId, "192.0.2.1:0", handlerId)
			if err != nil {
				t.Fatal(err)
			}
			return connectionId
		}
		// moved: from the first process to the second
		left := connectOn(0, moved)
		connectOn(1, moved)
		if err := DisconnectNetworkClient(ctx, left); err != nil {
			t.Fatal(err)
		}
		// reconnecting: on the second and the third at once
		connectOn(1, reconnecting)
		connectOn(2, reconnecting)

		type notice struct{ channel, payload string }
		notices := make(chan notice, 64)
		subscribed := map[string]bool{}
		for _, channel := range slices.Concat(channels, []string{clientRemovedNoticeChannel(moved), clientRemovedNoticeChannel(reconnecting)}) {
			if subscribed[channel] {
				continue
			}
			subscribed[channel] = true
			var pubsub *redis.PubSub
			server.Redis(ctx, func(r server.RedisClient) {
				pubsub = r.SSubscribe(ctx, channel)
			})
			defer pubsub.Close()
			if _, err := pubsub.Receive(ctx); err != nil {
				t.Fatal(err)
			}
			go func() {
				for {
					message, err := pubsub.ReceiveMessage(ctx)
					if err != nil {
						return
					}
					notices <- notice{message.Channel, message.Payload}
				}
			}()
		}

		ownerSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			UserId:    server.NewId(),
		})
		for _, clientId := range []server.Id{moved, reconnecting} {
			result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: clientId}, ownerSession)
			if err != nil || result == nil || result.Error != nil {
				t.Fatalf("remove client: %v", err)
			}
		}
		// a barrier on each channel after the removals' notices
		for channel := range subscribed {
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.SPublish(ctx, channel, "barrier").Err())
			})
		}
		got := map[notice]int{}
		for barriers := 0; barriers < len(subscribed); {
			select {
			case received := <-notices:
				switch received.payload {
				case "barrier":
					barriers += 1
				case moved.String(), reconnecting.String():
					got[received] += 1
				}
				// other removals on the shared test Redis are not counted
			case <-ctx.Done():
				t.Fatal("the barriers did not arrive")
			}
		}
		want := map[notice]int{
			{channels[1], moved.String()}:                                     1,
			{clientRemovedNoticeChannel(moved), moved.String()}:               1,
			{channels[1], reconnecting.String()}:                              1,
			{channels[2], reconnecting.String()}:                              1,
			{clientRemovedNoticeChannel(reconnecting), reconnecting.String()}: 1,
		}
		if !maps.Equal(got, want) {
			t.Fatalf("the removals sent %v, want %v", got, want)
		}
	})
}
