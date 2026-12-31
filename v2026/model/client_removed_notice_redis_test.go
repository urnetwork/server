package model

// The removal notices on the test Redis: each removal's notice, its order after
// the flag, the flags a check reads, and what one removal costs a listening
// process in messages, by the notice and by the flag's key events.
//
// Another user of the shared test Redis can kill every subscription, so a test
// that counts messages starts over when one of its own was lost.

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

const clientRemovedTestRedisAttempts = 5

// Polls the condition for up to 20 seconds.
func clientRemovedTestEventually(condition func() bool) bool {
	deadline := time.Now().Add(20 * time.Second)
	for !condition() {
		if deadline.Before(time.Now()) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// Every removal reaches a listener by one notice, and its flag is set by then:
// 32 single removals, and one of more clients than a Redis chunk holds.
func TestSetClientsRemovedNoticesOnRedis(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		run := func(last bool) (interrupted bool) {
			ctx, cancel := context.WithCancel(context.Background())
			listener := newClientRemovedTestListener()
			defer func() {
				cancel()
				<-listener.notices.Done()
			}()
			subscribedBefore := clientRemovedTestCount(clientRemovedSubscribedCounter)
			resubscribedBefore := clientRemovedTestCount(clientRemovedResubscribedCounter)
			sentBefore := clientRemovedTestCount(clientRemovedSentCounter)
			failedBefore := clientRemovedTestCount(clientRemovedSendFailedCounter)
			deliveriesBefore := clientRemovedTestCount(clientRemovedNoticeDeliveriesCounter)

			var unflaggedLock sync.Mutex
			unflaggedCount := 0
			listener.notices = NewClientRemovedNotices(ctx, DefaultClientRemovedNoticeSettings(), &ClientRemovedNoticeHandler{
				Removed: func(clientId server.Id, trigger ClientRemovedTrigger) ClientRemovedOutcome {
					if !IsClientRemoved(ctx, clientId) {
						unflaggedLock.Lock()
						defer unflaggedLock.Unlock()
						unflaggedCount += 1
					}
					return listener.removed(clientId, trigger)
				},
				HeldClientIds: listener.heldClientIds,
			})
			if !clientRemovedTestEventually(func() bool {
				return subscribedBefore+clientRemovedNoticeBucketCount <= clientRemovedTestCount(clientRemovedSubscribedCounter)
			}) {
				t.Fatal("the listener did not subscribe every channel")
			}

			clientIds := []server.Id{}
			for range 1200 {
				clientIds = append(clientIds, server.NewId())
			}
			for _, clientId := range clientIds[:32] {
				SetClientsRemoved(ctx, []server.Id{clientId})
			}
			SetClientsRemoved(ctx, clientIds[32:])

			arrived := clientRemovedTestEventually(func() bool {
				return !slices.ContainsFunc(clientIds, func(clientId server.Id) bool {
					return len(listener.reported(clientId)) == 0
				})
			})
			// a second message would follow the first at once
			time.Sleep(200 * time.Millisecond)
			if resubscribedBefore < clientRemovedTestCount(clientRemovedResubscribedCounter) && !last {
				return true
			}
			if !arrived {
				t.Fatal("a removal reached no one")
			}
			for _, clientId := range clientIds {
				if reports := listener.reported(clientId); !slices.Equal(reports, []ClientRemovedTrigger{ClientRemovedTriggerNotice}) {
					t.Fatalf("a removal was reported by %v, want one notice", reports)
				}
			}
			unflaggedLock.Lock()
			defer unflaggedLock.Unlock()
			if 0 < unflaggedCount {
				t.Fatalf("%d notices arrived before their flag was set", unflaggedCount)
			}
			if sent := clientRemovedTestCount(clientRemovedSentCounter) - sentBefore; sent != float64(len(clientIds)) {
				t.Fatalf("sent +%v, want +%d", sent, len(clientIds))
			}
			if failed := clientRemovedTestCount(clientRemovedSendFailedCounter) - failedBefore; failed != 0 {
				t.Fatalf("send_failed +%v, want none", failed)
			}
			// this listener, and any other process on the test Redis
			if deliveries := clientRemovedTestCount(clientRemovedNoticeDeliveriesCounter) - deliveriesBefore; deliveries < float64(len(clientIds)) {
				t.Fatalf("deliveries +%v, want at least +%d", deliveries, len(clientIds))
			}
			return false
		}
		for attempt := range clientRemovedTestRedisAttempts {
			if !run(attempt == clientRemovedTestRedisAttempts-1) {
				return
			}
		}
	})
}

// The flags a check reads: the removed clients, and no other. A read that could
// not run says so.
func TestGetRemovedClientIds(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientIds := []server.Id{}
		removedClientIds := []server.Id{}
		for i := range 300 {
			clientId := server.NewId()
			clientIds = append(clientIds, clientId)
			if i%3 == 0 {
				removedClientIds = append(removedClientIds, clientId)
			}
		}
		setClientRemovedFlags(ctx, removedClientIds, DefaultClientRemovedSendSettings())
		found, failedCount := getRemovedClientIds(ctx, clientIds)
		if failedCount != 0 || !slices.Equal(found, removedClientIds) {
			t.Fatalf("found %d removed clients with %d failed reads, want %d and 0", len(found), failedCount, len(removedClientIds))
		}

		endedCtx, end := context.WithCancel(ctx)
		end()
		if found, failedCount := getRemovedClientIds(endedCtx, clientIds); len(found) != 0 || failedCount != len(clientIds) {
			t.Fatalf("an ended read found %d with %d failed, want 0 and %d", len(found), failedCount, len(clientIds))
		}
	})
}

// What one process receives for some removals: the flags' key events by event,
// and the notices.
type clientRemovedTestMessages struct {
	stateLock   sync.Mutex
	keyEvents   map[string]int
	notices     int
	interrupted bool
}

// Removes the clients, with flags that expire within the test, and counts what
// a process receives that subscribes the pattern the listeners before the
// notices do, and every channel of the notices.
func countClientRemovedTestMessages(t testing.TB, clientCount int) *clientRemovedTestMessages {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	server.Testing_EnableKeyspaceNotifications(ctx)

	var pattern, channels *redis.PubSub
	server.Redis(ctx, func(r server.RedisClient) {
		// what the listeners before the notices subscribed
		pattern = r.PSubscribe(ctx, fmt.Sprintf("__keyspace@%d__:{*}%s", server.RedisDb(), clientRemovedKeySuffix))
		channels = r.SSubscribe(ctx, clientRemovedNoticeChannels[:]...)
	})
	acknowledge := func(subscription *redis.PubSub, count int) {
		for range count {
			if _, err := subscription.Receive(ctx); err != nil {
				t.Fatalf("subscribe: %v", err)
			}
		}
	}
	acknowledge(pattern, 1)
	acknowledge(channels, clientRemovedNoticeBucketCount)

	clientIds := map[server.Id]bool{}
	for range clientCount {
		clientIds[server.NewId()] = true
	}
	messages := &clientRemovedTestMessages{keyEvents: map[string]int{}}
	var readers sync.WaitGroup
	read := func(subscription *redis.PubSub, count func(message *redis.Message)) {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				event, err := subscription.Receive(ctx)
				if err != nil {
					return
				}
				messages.stateLock.Lock()
				if message, ok := event.(*redis.Message); ok {
					count(message)
				} else {
					// subscribed again: messages were lost
					messages.interrupted = true
				}
				messages.stateLock.Unlock()
			}
		}()
	}
	read(pattern, func(message *redis.Message) {
		if clientId, ok := parseClientKeyEvent(message.Channel, clientRemovedKeySuffix); ok && clientIds[clientId] {
			messages.keyEvents[message.Payload] += 1
		}
	})
	read(channels, func(message *redis.Message) {
		if clientId, err := server.ParseId(message.Payload); err == nil && clientIds[clientId] {
			messages.notices += 1
		}
	})

	settings := DefaultClientRemovedSendSettings()
	settings.FlagTtl = time.Second
	setClientsRemoved(ctx, slices.Collect(maps.Keys(clientIds)), settings, setClientRemovedFlags, sendClientRemovedNotices)

	// expired follows each ttl by at most the active expiry's delay
	clientRemovedTestEventually(func() bool {
		messages.stateLock.Lock()
		defer messages.stateLock.Unlock()
		return messages.interrupted || messages.keyEvents["expired"] == clientCount && messages.notices == clientCount
	})
	// more messages than the ones counted would follow at once
	time.Sleep(200 * time.Millisecond)
	_ = pattern.Close()
	_ = channels.Close()
	readers.Wait()
	return messages
}

// What one removal costs a listening process in messages: its notice is one,
// and the flag's key events are three, set and expire at once and expired when
// the flag's ttl ends. A second notice for a removal fails here.
func TestClientRemovalMessagesPerListener(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		const clientCount = 40
		for attempt := range clientRemovedTestRedisAttempts {
			messages := countClientRemovedTestMessages(t, clientCount)
			if messages.interrupted && attempt < clientRemovedTestRedisAttempts-1 {
				continue
			}
			if want := map[string]int{"set": clientCount, "expire": clientCount, "expired": clientCount}; !maps.Equal(messages.keyEvents, want) {
				t.Fatalf("the key events of %d removals at one listener: %v, want %v", clientCount, messages.keyEvents, want)
			}
			if messages.notices != clientCount {
				t.Fatalf("%d notices of %d removals at one listener, want one each", messages.notices, clientCount)
			}
			return
		}
	})
}
