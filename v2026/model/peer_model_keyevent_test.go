// Network peer key-event tests cover registry lifecycle and deterministic
// listener fanout behavior.
package model

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// TestNetworkPeerDeltaLoadsOnceAcrossListeners reproduces the live-delta
// fanout that multiplied one peer metadata read by every resident listener.
// All listeners contend on the same blocked loader, then must receive the
// update from exactly one completed load.
func TestNetworkPeerDeltaLoadsOnceAcrossListeners(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const listenerCount = 16
	networkId := server.NewId()
	clientId := server.NewId()
	peer := &NetworkPeer{
		ClientId:   clientId,
		DeviceName: "shared peer",
	}
	eventChans := make([]chan *NetworkPeerEvent, listenerCount)
	listeners := make([]*NetworkPeerListener, listenerCount)
	loadStarted := make(chan struct{})
	releaseLoad := make(chan struct{})
	var releaseOnce sync.Once
	var loadCount atomic.Int64
	defer func() {
		releaseOnce.Do(func() {
			close(releaseLoad)
		})
		for _, listener := range listeners {
			listener.CloseAndWait()
		}
	}()

	for i := range listenerCount {
		eventChans[i] = make(chan *NetworkPeerEvent, 4)
		listeners[i] = NewNetworkPeerListener(
			ctx,
			networkId,
			func(event *NetworkPeerEvent) {
				eventChans[i] <- event
			},
			10*time.Minute,
			0,
			nil,
		)
		listeners[i].ApplySnapshot(PrepareNetworkPeerSnapshot(41, nil))
	}
	for i := range listenerCount {
		select {
		case event := <-eventChans[i]:
			if event.NetworkPeerEventType != NetworkPeerEventTypeReset {
				t.Fatalf("listener %d initial event = %d; want reset", i, event.NetworkPeerEventType)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("listener %d did not apply its initial snapshot", i)
		}
	}

	delta := newNetworkPeerDelta(clientId, "set", func() networkPeerDeltaValue {
		if loadCount.Add(1) == 1 {
			close(loadStarted)
		}
		<-releaseLoad
		return networkPeerDeltaValue{
			peer:       peer,
			eventId:    42,
			hasEventId: true,
		}
	})
	for _, listener := range listeners {
		listener.ApplyDelta(delta)
	}

	select {
	case <-loadStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("shared delta loader did not start")
	}
	releaseOnce.Do(func() {
		close(releaseLoad)
	})

	for i := range listenerCount {
		select {
		case event := <-eventChans[i]:
			if event.NetworkPeerEventType != NetworkPeerEventTypeUpdated {
				t.Fatalf("listener %d event = %d; want updated", i, event.NetworkPeerEventType)
			}
			if event.EventId != 42 {
				t.Fatalf("listener %d event id = %d; want 42", i, event.EventId)
			}
			if len(event.Peers) != 1 || event.Peers[0] != peer {
				t.Fatalf("listener %d did not receive the shared peer: %+v", i, event.Peers)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("listener %d did not apply the shared delta", i)
		}
	}
	if got := loadCount.Load(); got != 1 {
		t.Fatalf("shared delta loader ran %d times; want 1", got)
	}
}

// TestNetworkPeerMemberKeys asserts the PEERSSTREAMS2 per-member key
// lifecycle alongside the registry writers: add writes the key with the
// registration ttl, refresh extends the ttl without rewriting, provide-mode
// updates rewrite preserving the ttl, a missing member forces a fresh re-add,
// remove deletes, and the delta read surfaces the registered peer.
func TestNetworkPeerMemberKeys(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		networkId := server.NewId()
		clientId := server.NewId()
		residentId := server.NewId()
		ttl := 60 * time.Second

		AddNetworkPeer(ctx, networkId, &NetworkPeer{
			ClientId:   clientId,
			DeviceName: "device a",
		}, residentId, ttl)

		memberTtl := func() time.Duration {
			var d time.Duration
			server.Redis(ctx, func(r server.RedisClient) {
				d = r.TTL(ctx, networkPeerMemberKey(networkId, clientId)).Val()
			})
			return d
		}

		// registered: the member key exists with the registration ttl
		d := memberTtl()
		connect.AssertEqual(t, 0 < d && d <= ttl, true)

		// the delta read surfaces the peer
		peer := GetNetworkPeerMember(ctx, networkId, clientId)
		connect.AssertNotEqual(t, peer, nil)
		connect.AssertEqual(t, peer.DeviceName, "device a")

		// refresh extends the ttl
		ok := RefreshNetworkPeer(ctx, networkId, clientId, residentId, 2*ttl)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, ttl < memberTtl(), true)

		// a provide-mode change rewrites the key preserving a ttl
		UpdateNetworkPeerProvideModes(ctx, clientId, map[ProvideMode]bool{})
		// (clientId has no network client record in this test, so the update
		// no-ops — assert the key survived untouched instead)
		connect.AssertEqual(t, ttl < memberTtl(), true)

		// A vanished member means the registration was lost. Refresh must not
		// restore metadata captured before a concurrent replacement; its caller
		// takes the false branch and re-adds with a fresh canonical profile.
		server.Redis(ctx, func(r server.RedisClient) {
			r.Del(ctx, networkPeerMemberKey(networkId, clientId))
		})
		ok = RefreshNetworkPeer(ctx, networkId, clientId, residentId, ttl)
		connect.AssertEqual(t, ok, false)
		connect.AssertEqual(t, memberTtl() < 0, true)
		AddNetworkPeer(ctx, networkId, &NetworkPeer{
			ClientId:   clientId,
			DeviceName: "device a",
		}, residentId, ttl)
		connect.AssertEqual(t, 0 < memberTtl(), true)

		// remove deletes the member key
		RemoveNetworkPeer(ctx, networkId, clientId, residentId)
		connect.AssertEqual(t, memberTtl() < 0, true) // -2 = missing key
		connect.AssertEqual(t, GetNetworkPeerMember(ctx, networkId, clientId), nil)
	})
}

func TestNetworkPeerProvideUpdateCannotResurrectMember(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		clientId := server.NewId()
		residentId := server.NewId()
		memberKey := networkPeerMemberKey(networkId, clientId)
		metaKey := networkPeerMetaKey(networkId)
		member := string(clientId.Bytes())

		AddNetworkPeer(ctx, networkId, &NetworkPeer{
			ClientId: clientId,
		}, residentId, time.Minute)
		updateNetworkPeerProvideModes(
			ctx,
			networkId,
			clientId,
			map[ProvideMode]bool{ProvideModePublic: true},
		)

		var registeredMeta []byte
		server.Redis(ctx, func(r server.RedisClient) {
			registeredMeta, _ = r.HGet(ctx, metaKey, member).Bytes()
			ttl := r.TTL(ctx, memberKey).Val()
			if ttl <= 0 {
				t.Fatalf("normal update lost member ttl: %s", ttl)
			}
		})

		// A remove/expiry between the metadata read and write must not be
		// converted into a persistent member by SET KEEPTTL.
		server.Redis(ctx, func(r server.RedisClient) {
			r.Del(ctx, memberKey)
		})
		updateNetworkPeerProvideModes(
			ctx,
			networkId,
			clientId,
			map[ProvideMode]bool{ProvideModeStream: true},
		)
		server.Redis(ctx, func(r server.RedisClient) {
			if r.Exists(ctx, memberKey).Val() != 0 {
				t.Fatal("provide update resurrected a missing member key")
			}
			got, _ := r.HGet(ctx, metaKey, member).Bytes()
			connect.AssertEqual(t, got, registeredMeta)
		})

		// Also refuse an already-corrupt persistent member rather than
		// preserving its missing TTL.
		server.Redis(ctx, func(r server.RedisClient) {
			r.Set(ctx, memberKey, registeredMeta, 0)
		})
		updateNetworkPeerProvideModes(
			ctx,
			networkId,
			clientId,
			map[ProvideMode]bool{ProvideModeStream: true},
		)
		server.Redis(ctx, func(r server.RedisClient) {
			connect.AssertEqual(t, r.TTL(ctx, memberKey).Val(), -1*time.Nanosecond)
			got, _ := r.HGet(ctx, metaKey, member).Bytes()
			connect.AssertEqual(t, got, registeredMeta)
		})
	})
}

// Main 12-17 (CPUOPT20 round 2, data 3): connect discarded about 900 keyspace
// expire events a second per process, ttl changes on the keys it subscribes.
// A provide-mode update rewrote a member key with SET PX of its own remaining
// ttl, which keeps the expiry but also sends an expire event to every connect
// process. The update keeps the ttl with KEEPTTL: one set event, no expire,
// and the member's expiry unchanged.
func TestNetworkPeerProvideUpdateSendsNoExpireEvent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		server.Testing_EnableKeyspaceNotifications(ctx)

		networkId := server.NewId()
		clientId := server.NewId()
		residentId := server.NewId()
		memberKey := networkPeerMemberKey(networkId, clientId)
		AddNetworkPeer(ctx, networkId, &NetworkPeer{
			ClientId: clientId,
		}, residentId, time.Minute)

		var subscription *redis.PubSub
		server.Redis(ctx, func(r server.RedisClient) {
			subscription = r.PSubscribe(ctx, fmt.Sprintf("__keyspace@%d__:%s", server.RedisDb(), memberKey))
		})
		defer subscription.Close()
		if _, err := subscription.Receive(ctx); err != nil {
			t.Fatalf("subscribe: %v", err)
		}
		// the member's absolute expiry, in unix milliseconds
		memberExpireTime := func() time.Duration {
			var expireTime time.Duration
			server.Redis(ctx, func(r server.RedisClient) {
				expireTime = r.PExpireTime(ctx, memberKey).Val()
			})
			if expireTime <= 0 {
				t.Fatalf("member key has no expiry: %d", expireTime)
			}
			return expireTime
		}
		before := memberExpireTime()

		updateNetworkPeerProvideModes(
			ctx,
			networkId,
			clientId,
			map[ProvideMode]bool{ProvideModePublic: true},
		)
		connect.AssertEqual(t, memberExpireTime(), before)
		// the remove's del ends the events of the update
		RemoveNetworkPeer(ctx, networkId, clientId, residentId)

		events := []string{}
		for {
			event, err := subscription.Receive(ctx)
			if err != nil {
				t.Fatalf("receive after %v: %v", events, err)
			}
			message, ok := event.(*redis.Message)
			if !ok {
				t.Fatalf("subscribed again after %v", events)
			}
			events = append(events, message.Payload)
			if message.Payload == "del" {
				break
			}
		}
		connect.AssertEqual(t, events, []string{"set", "del"})
	})
}

func TestNetworkPeerCorrectiveReadRepairsMissedExpiry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		networkId := server.NewId()
		clientId := server.NewId()
		AddNetworkPeer(
			ctx,
			networkId,
			&NetworkPeer{ClientId: clientId, DeviceName: "expiring"},
			server.NewId(),
			500*time.Millisecond,
		)
		eventIdBefore := GetNetworkPeerEventId(ctx, networkId)

		events := make(chan *NetworkPeerEvent, 8)
		listener := NewNetworkPeerListener(
			ctx,
			networkId,
			func(event *NetworkPeerEvent) { events <- event },
			100*time.Millisecond,
			1, // authoritative corrective read every tick
			nil,
		)
		defer listener.CloseAndWait()
		listener.Resync()

		select {
		case event := <-events:
			if len(event.Peers) != 1 || event.Peers[0].DisconnectTime != nil {
				t.Fatalf("unexpected initial peers: %+v", event.Peers)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for initial peer snapshot")
		}

		// No key-event delta is delivered to this listener. Expiry also does
		// not bump the registry version, so only state-based reconciliation
		// can repair it.
		select {
		case event := <-events:
			if event.NetworkPeerEventType != NetworkPeerEventTypeReset ||
				len(event.Peers) != 1 ||
				event.Peers[0].DisconnectTime == nil {
				t.Fatalf("unexpected expiry repair: %+v", event)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("corrective read did not repair missed peer expiry")
		}
		connect.AssertEqual(t, GetNetworkPeerEventId(ctx, networkId), eventIdBefore)
	})
}

// TestNetworkPeerListenerDeltas drives the listener's key-event inputs
// directly: a `set` delta delivers a single-peer Updated event, `del`
// delivers a disconnect marker, and Resync forces a full-read Reset even
// when the version counter did not move.
func TestNetworkPeerListenerDeltas(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		networkId := server.NewId()
		clientId := server.NewId()
		residentId := server.NewId()

		events := make(chan *NetworkPeerEvent, 16)
		listener := NewNetworkPeerListener(
			ctx,
			networkId,
			func(event *NetworkPeerEvent) {
				events <- event
			},
			// the corrective poll is far out of the test window: any delivery
			// below must come from the delta/resync inputs (after first sync)
			10*time.Minute,
			0,
			nil,
		)
		defer listener.CloseAndWait()

		// force the first sync now instead of waiting a poll interval
		listener.Resync()
		select {
		case event := <-events:
			connect.AssertEqual(t, event.NetworkPeerEventType, NetworkPeerEventTypeReset)
		case <-time.After(10 * time.Second):
			t.Fatal("timeout waiting for the first sync")
		}

		AddNetworkPeer(ctx, networkId, &NetworkPeer{
			ClientId:   clientId,
			DeviceName: "device a",
		}, residentId, 60*time.Second)

		// a `set` delta delivers the single peer
		listener.Delta(clientId, "set")
		select {
		case event := <-events:
			connect.AssertEqual(t, event.NetworkPeerEventType, NetworkPeerEventTypeUpdated)
			connect.AssertEqual(t, len(event.Peers), 1)
			connect.AssertEqual(t, event.Peers[0].ClientId, clientId)
			connect.AssertEqual(t, event.Peers[0].DeviceName, "device a")
		case <-time.After(10 * time.Second):
			t.Fatal("timeout waiting for the set delta")
		}

		// a `del` delta delivers a disconnect marker
		RemoveNetworkPeer(ctx, networkId, clientId, residentId)
		listener.Delta(clientId, "del")
		select {
		case event := <-events:
			connect.AssertEqual(t, event.NetworkPeerEventType, NetworkPeerEventTypeRemoved)
			connect.AssertEqual(t, len(event.Peers), 1)
			connect.AssertEqual(t, event.Peers[0].ClientId, clientId)
			connect.AssertNotEqual(t, event.Peers[0].DisconnectTime, nil)
		case <-time.After(10 * time.Second):
			t.Fatal("timeout waiting for the del delta")
		}

		// a `set` delta for an unregistered peer degrades to a marker
		listener.Delta(clientId, "set")
		select {
		case event := <-events:
			connect.AssertEqual(t, event.NetworkPeerEventType, NetworkPeerEventTypeRemoved)
		case <-time.After(10 * time.Second):
			t.Fatal("timeout waiting for the raced-set delta")
		}

		// resync full-reads even though the counter is unchanged since the
		// deltas above already reflected every write
		listener.Resync()
		select {
		case event := <-events:
			connect.AssertEqual(t, event.NetworkPeerEventType, NetworkPeerEventTypeReset)
		case <-time.After(10 * time.Second):
			t.Fatal("timeout waiting for the resync reset")
		}
	})
}

// TestNetworkPeerKeyEventParse round-trips the keyspace channel names.
func TestNetworkPeerKeyEventParse(t *testing.T) {
	networkId := server.NewId()
	clientId := server.NewId()

	channel := "__keyspace@0__:" + networkPeerMemberKey(networkId, clientId)
	parsedNetworkId, parsedClientId, ok := ParseNetworkPeerKeyEvent(channel)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, parsedNetworkId, networkId)
	connect.AssertEqual(t, parsedClientId, clientId)

	_, _, ok = ParseNetworkPeerKeyEvent("__keyspace@0__:{np_" + networkId.String() + "}meta")
	connect.AssertEqual(t, ok, false)

	hopChannel := "__keyspace@0__:" + clientStreamHopsKey(clientId)
	parsedClientId, ok = ParseStreamHopsKeyEvent(hopChannel)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, parsedClientId, clientId)
	_, ok = ParseStreamHopsKeyEvent(channel)
	connect.AssertEqual(t, ok, false)
}

func TestNetworkPeerSnapshotStateFingerprint(t *testing.T) {
	clientId := server.NewId()
	firstDisconnect := time.Unix(100, 0)
	secondDisconnect := time.Unix(200, 0)

	first := PrepareNetworkPeerSnapshot(1, []*NetworkPeer{{
		ClientId:       clientId,
		DisconnectTime: &firstDisconnect,
	}})
	second := PrepareNetworkPeerSnapshot(2, []*NetworkPeer{{
		ClientId:       clientId,
		DisconnectTime: &secondDisconnect,
	}})
	if first.stateHash != second.stateHash {
		t.Fatal("disconnect marker timestamp changed the logical snapshot fingerprint")
	}

	connected := PrepareNetworkPeerSnapshot(3, []*NetworkPeer{{
		ClientId:   clientId,
		DeviceName: "device a",
	}})
	changed := PrepareNetworkPeerSnapshot(4, []*NetworkPeer{{
		ClientId:   clientId,
		DeviceName: "device b",
	}})
	if connected.stateHash == changed.stateHash {
		t.Fatal("peer metadata change did not change the snapshot fingerprint")
	}
}
