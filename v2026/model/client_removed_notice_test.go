package model

// The removal notices (client_removed_notice.go) without Redis: the channel of
// a client's notice, the order of its flag and its notice, what a moved channel
// does to a notice, who reads it and how often, and that a removal is found
// whatever order its flag, its notice and a subscription take. The channels are
// an in-memory shard broker's (internal/redisshardtest) inside a
// testing/synctest bubble: synctest.Wait is the barrier, and no wait is on the
// wall clock.

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/redisshardtest"
)

// The cluster slot of a key or channel with one hash tag.
func clientRemovedTestSlot(name string) int {
	tag := name[strings.Index(name, "{")+1 : strings.Index(name, "}")]
	var crc uint16
	for i := range len(tag) {
		crc ^= uint16(tag[i]) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return int(crc % 16384)
}

// Seeded, so that a failure repeats: a test's ids are not secrets.
func clientRemovedTestIds(seed uint64, count int) []server.Id {
	random := rand.New(rand.NewPCG(seed, 1204))
	clientIds := make([]server.Id, count)
	for i := range clientIds {
		for j := range clientIds[i] {
			clientIds[i][j] = byte(random.Uint32())
		}
	}
	return clientIds
}

// An id whose notices take the bucket's channel.
func clientRemovedTestIdInBucket(bucket int) server.Id {
	for {
		clientId := server.NewId()
		if clientRemovedNoticeBucket(clientId) == bucket {
			return clientId
		}
	}
}

func clientRemovedTestCount(counter prometheus.Counter) float64 {
	return testutil.ToFloat64(counter)
}

func clientRemovedTestSource(broker *redisshardtest.Broker) *server.RedisShardSubscriptionSource {
	return &server.RedisShardSubscriptionSource{
		Open: func(ctx context.Context, channel string) (server.RedisShardSubscription, error) {
			socket, err := broker.Open(ctx, channel)
			if err != nil {
				return nil, err
			}
			return socket, nil
		},
	}
}

// A removed flag store that a check reads, recording each batch.
type clientRemovedTestFlags struct {
	stateLock sync.Mutex
	removed   map[server.Id]bool
	unread    map[server.Id]bool
	reads     [][]server.Id
}

func newClientRemovedTestFlags() *clientRemovedTestFlags {
	return &clientRemovedTestFlags{
		removed: map[server.Id]bool{},
		unread:  map[server.Id]bool{},
	}
}

func (self *clientRemovedTestFlags) set(clientIds ...server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, clientId := range clientIds {
		self.removed[clientId] = true
	}
}

// A flag that cannot be read.
func (self *clientRemovedTestFlags) fail(clientIds ...server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, clientId := range clientIds {
		self.unread[clientId] = true
	}
}

func (self *clientRemovedTestFlags) read(_ context.Context, clientIds []server.Id) (removedClientIds []server.Id, failedCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.reads = append(self.reads, slices.Clone(clientIds))
	for _, clientId := range clientIds {
		if self.unread[clientId] {
			failedCount += 1
		} else if self.removed[clientId] {
			removedClientIds = append(removedClientIds, clientId)
		}
	}
	return
}

// Every client id read so far, and the sizes of the batches.
func (self *clientRemovedTestFlags) takeReads() (clientIds []server.Id, batchSizes []int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, read := range self.reads {
		clientIds = append(clientIds, read...)
		batchSizes = append(batchSizes, len(read))
	}
	self.reads = nil
	return
}

// One process: the clients it holds, each closed at most once, and every report
// of a removal that reached it.
type clientRemovedTestListener struct {
	stateLock sync.Mutex
	held      map[server.Id]bool
	closes    map[server.Id]int
	reports   map[server.Id][]ClientRemovedTrigger
	notices   *ClientRemovedNotices
}

func newClientRemovedTestListener(heldClientIds ...server.Id) *clientRemovedTestListener {
	listener := &clientRemovedTestListener{
		held:    map[server.Id]bool{},
		closes:  map[server.Id]int{},
		reports: map[server.Id][]ClientRemovedTrigger{},
	}
	for _, clientId := range heldClientIds {
		listener.held[clientId] = true
	}
	return listener
}

func (self *clientRemovedTestListener) removed(clientId server.Id, trigger ClientRemovedTrigger) ClientRemovedOutcome {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.reports[clientId] = append(self.reports[clientId], trigger)
	if !self.held[clientId] {
		return ClientRemovedNotHeld
	}
	if 0 < self.closes[clientId] {
		return ClientRemovedAlreadyClosed
	}
	self.closes[clientId] += 1
	return ClientRemovedClosed
}

func (self *clientRemovedTestListener) heldClientIds() []server.Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	clientIds := []server.Id{}
	for clientId := range self.held {
		clientIds = append(clientIds, clientId)
	}
	return clientIds
}

func (self *clientRemovedTestListener) handler() *ClientRemovedNoticeHandler {
	return &ClientRemovedNoticeHandler{
		Removed:       self.removed,
		HeldClientIds: self.heldClientIds,
	}
}

func (self *clientRemovedTestListener) reported(clientId server.Id) []ClientRemovedTrigger {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.reports[clientId])
}

func (self *clientRemovedTestListener) closeCount(clientId server.Id) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.closes[clientId]
}

func (self *clientRemovedTestListener) reportCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := 0
	for _, reports := range self.reports {
		count += len(reports)
	}
	return count
}

// Subscribes the listener on the broker, with the flags its checks read.
func (self *clientRemovedTestListener) start(ctx context.Context, broker *redisshardtest.Broker, flags *clientRemovedTestFlags) {
	settings := DefaultClientRemovedNoticeSettings()
	settings.SubscriptionSource = clientRemovedTestSource(broker)
	settings.ReadRemovedClientIds = flags.read
	self.notices = NewClientRemovedNotices(ctx, settings, self.handler())
}

// Runs the test in a bubble with a context that ends, and the notices with it,
// before the bubble does.
func clientRemovedTestBubble(t *testing.T, run func(t *testing.T, ctx context.Context)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer func() {
			cancel()
			synctest.Wait()
		}()
		run(t, ctx)
	})
}

// Publishes a client's notice as a sender does.
func clientRemovedTestPublish(broker *redisshardtest.Broker, clientId server.Id) int {
	return broker.Publish(clientRemovedNoticeChannel(clientId), clientId.String())
}

// The open socket of the bucket's channel.
func clientRemovedTestSocket(t *testing.T, broker *redisshardtest.Broker, bucket int) *redisshardtest.Socket {
	t.Helper()
	sockets := broker.LiveSockets(clientRemovedNoticeChannels[bucket])
	if len(sockets) != 1 {
		t.Fatalf("bucket %d has %d open sockets, want 1", bucket, len(sockets))
	}
	return sockets[0]
}

// The channels and the bucket of an id are the wire format between every sender
// and listener, pinned here. Each channel's slot is the middle of its own
// sixteenth of the cluster's slots, so even contiguous slot ranges over 16 or
// more nodes give no node two channels; on 48 nodes the tags 00 to 0f would
// have used nine nodes, one of them for three channels.
func TestClientRemovedNoticeChannels(t *testing.T) {
	const nodeCount = 48
	nodeChannels := map[int]string{}
	for bucket, channel := range clientRemovedNoticeChannels {
		if want := "client-removed:v1:{" + clientRemovedNoticeTags[bucket] + "}"; channel != want {
			t.Errorf("bucket %d takes channel %s, want %s", bucket, channel, want)
		}
		slot := clientRemovedTestSlot(channel)
		if want := bucket*1024 + 512; slot != want {
			t.Errorf("bucket %d takes slot %d, want %d", bucket, slot, want)
		}
		node := slot * nodeCount / 16384
		if other, ok := nodeChannels[node]; ok {
			t.Errorf("one node of %d serves %s and %s", nodeCount, other, channel)
		}
		nodeChannels[node] = channel
	}

	var clientId server.Id
	for last := range 256 {
		clientId[15] = byte(last)
		if bucket := clientRemovedNoticeBucket(clientId); bucket != last%16 {
			t.Errorf("an id that ends in %d takes bucket %d, want %d", last, bucket, last%16)
		}
	}

	// the fleet's ids spread over the channels
	counts := [clientRemovedNoticeBucketCount]int{}
	for range 16000 {
		counts[clientRemovedNoticeBucket(server.NewId())] += 1
	}
	for bucket, count := range counts {
		if count < 600 || 1400 < count {
			t.Errorf("bucket %d took %d of 16000 new ids, want about 1000", bucket, count)
		}
	}
}

// What one removal did, in order.
type clientRemovedTestSend struct {
	kind      string
	clientIds []server.Id
}

// A chunk's notices go out after all of its flags are written, and each client
// gets one flag and one notice. A process that a notice finds holding nothing
// can then rely on the flag it reads later.
func TestSetClientsRemovedSendsNoticesAfterFlags(t *testing.T) {
	clientIds := clientRemovedTestIds(1, 2500)
	sends := []clientRemovedTestSend{}
	record := func(kind string) func(context.Context, []server.Id, *ClientRemovedSendSettings) {
		return func(_ context.Context, clientIds []server.Id, _ *ClientRemovedSendSettings) {
			sends = append(sends, clientRemovedTestSend{kind: kind, clientIds: slices.Clone(clientIds)})
		}
	}
	setClientsRemoved(t.Context(), clientIds, DefaultClientRemovedSendSettings(), record("flags"), record("notices"))

	if len(sends) != 6 {
		t.Fatalf("%d calls for three chunks, want 6", len(sends))
	}
	offset := 0
	for i := 0; i < len(sends); i += 2 {
		flags, notices := sends[i], sends[i+1]
		if flags.kind != "flags" || notices.kind != "notices" {
			t.Fatalf("chunk %d ran %s and then %s", i/2, flags.kind, notices.kind)
		}
		want := clientIds[offset:min(offset+removeRedisCleanupChunkCount, len(clientIds))]
		if !slices.Equal(flags.clientIds, want) || !slices.Equal(notices.clientIds, want) {
			t.Fatalf("chunk %d wrote %d flags and sent %d notices, want each of its %d clients once", i/2, len(flags.clientIds), len(notices.clientIds), len(want))
		}
		offset += len(want)
	}
	if offset != len(clientIds) {
		t.Fatalf("%d of %d clients were reported", offset, len(clientIds))
	}
}

// A flag write that raises still sends the chunk's notices, since the removal
// has committed and the write may have set the other flags, and the raise goes
// on to the caller as before the notices.
func TestSetClientsRemovedSendsNoticesWhenAFlagWriteRaises(t *testing.T) {
	clientIds := clientRemovedTestIds(2, 1500)
	raised := errors.New("synthetic flag write failure")
	sends := []clientRemovedTestSend{}
	got := server.HandleError(func() {
		setClientsRemoved(
			t.Context(),
			clientIds,
			DefaultClientRemovedSendSettings(),
			func(context.Context, []server.Id, *ClientRemovedSendSettings) {
				panic(raised)
			},
			func(_ context.Context, clientIds []server.Id, _ *ClientRemovedSendSettings) {
				sends = append(sends, clientRemovedTestSend{kind: "notices", clientIds: slices.Clone(clientIds)})
			},
		)
	})
	if err, ok := got.(error); !ok || !errors.Is(err, raised) {
		t.Fatalf("the flag write's raise came out as %v", got)
	}
	if len(sends) != 1 || !slices.Equal(sends[0].clientIds, clientIds[:removeRedisCleanupChunkCount]) {
		t.Fatalf("%d notice calls after the first chunk's flag write raised, want its one", len(sends))
	}
}

// Only a notice that a moved channel refused is sent again, after the pause in
// which the slot map reloads. A notice that was sent, or that failed any other
// way, is not: it may have been delivered.
func TestPublishClientRemovedNoticesResendsOnlyMoved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clientIds := clientRemovedTestIds(3, 4)
		sent, failed, moved, movedTwice := clientIds[0], clientIds[1], clientIds[2], clientIds[3]
		settings := DefaultClientRemovedSendSettings()
		movedError := errors.New("MOVED 512 192.0.2.1:6379")

		sentBefore := clientRemovedTestCount(clientRemovedSentCounter)
		failedBefore := clientRemovedTestCount(clientRemovedSendFailedCounter)
		resentBefore := clientRemovedTestCount(clientRemovedResentCounter)
		deliveriesBefore := clientRemovedTestCount(clientRemovedNoticeDeliveriesCounter)

		start := time.Now()
		callTimes := []time.Duration{}
		calls := [][]server.Id{}
		publishClientRemovedNotices(t.Context(), clientRemovedBucketNotices(clientIds), settings, func(_ context.Context, notices []clientRemovedNotice) []clientRemovedPublication {
			callTimes = append(callTimes, time.Since(start))
			clientIds := []server.Id{}
			for _, notice := range notices {
				if notice.channel != clientRemovedNoticeChannel(notice.clientId) {
					t.Fatalf("a notice went on %s, not its bucket channel", notice.channel)
				}
				clientIds = append(clientIds, notice.clientId)
			}
			calls = append(calls, clientIds)
			publications := make([]clientRemovedPublication, len(clientIds))
			for i, clientId := range clientIds {
				switch {
				case clientId == failed:
					publications[i].err = errors.New("ERR synthetic refusal")
				case clientId == moved && len(calls) == 1, clientId == movedTwice && len(calls) <= 2:
					publications[i].err = movedError
				default:
					publications[i].receiverCount = 95
				}
			}
			return publications
		})

		wantCalls := [][]server.Id{{sent, failed, moved, movedTwice}, {moved, movedTwice}, {movedTwice}}
		if !slices.EqualFunc(calls, wantCalls, slices.Equal[[]server.Id]) {
			t.Fatalf("published %v, want %v", calls, wantCalls)
		}
		wantTimes := []time.Duration{0, settings.NoticeMovedTimeout, 2 * settings.NoticeMovedTimeout}
		if !slices.Equal(callTimes, wantTimes) {
			t.Fatalf("published at %v, want %v", callTimes, wantTimes)
		}
		for _, c := range []struct {
			name string
			got  float64
			want float64
		}{
			{"sent", clientRemovedTestCount(clientRemovedSentCounter) - sentBefore, 3},
			{"send_failed", clientRemovedTestCount(clientRemovedSendFailedCounter) - failedBefore, 1},
			{"resent", clientRemovedTestCount(clientRemovedResentCounter) - resentBefore, 3},
			{"deliveries", clientRemovedTestCount(clientRemovedNoticeDeliveriesCounter) - deliveriesBefore, 3 * 95},
		} {
			if c.got != c.want {
				t.Errorf("%s +%v, want +%v", c.name, c.got, c.want)
			}
		}
	})
}

// A channel that stays moved ends the sends at the context's deadline, and its
// notices count as failed.
func TestPublishClientRemovedNoticesEndsAtItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clientIds := clientRemovedTestIds(4, 3)
		settings := DefaultClientRemovedSendSettings()
		failedBefore := clientRemovedTestCount(clientRemovedSendFailedCounter)
		ctx, cancel := context.WithTimeout(t.Context(), settings.NoticeTimeout)
		defer cancel()
		start := time.Now()
		callCount := 0
		publishClientRemovedNotices(ctx, clientRemovedBucketNotices(clientIds), settings, func(_ context.Context, notices []clientRemovedNotice) []clientRemovedPublication {
			callCount += 1
			publications := make([]clientRemovedPublication, len(notices))
			for i := range publications {
				publications[i].err = errors.New("MOVED 512 192.0.2.1:6379")
			}
			return publications
		})
		if elapsed := time.Since(start); elapsed != settings.NoticeTimeout {
			t.Fatalf("the sends ended after %s, want %s", elapsed, settings.NoticeTimeout)
		}
		if most := int(settings.NoticeTimeout/settings.NoticeMovedTimeout) + 1; most < callCount {
			t.Fatalf("%d sends in %s, want at most %d", callCount, settings.NoticeTimeout, most)
		}
		if failed := clientRemovedTestCount(clientRemovedSendFailedCounter) - failedBefore; failed != float64(len(clientIds)) {
			t.Fatalf("send_failed +%v, want +%d", failed, len(clientIds))
		}
	})
}

// Each listening process reads each removal exactly once: one message and one
// report, whatever it holds. Only a client it holds is used, and the notices of
// the others are counted as ignored. A listener that got a removal twice, or a
// message more for each removal as the flag's key events were, fails here.
func TestClientRemovedNoticeReachesEachListenerOnce(t *testing.T) {
	clientRemovedTestBubble(t, func(t *testing.T, ctx context.Context) {
		const listenerCount = 5
		clientIds := clientRemovedTestIds(5, 400)
		broker := redisshardtest.NewBroker()
		flags := newClientRemovedTestFlags()
		receivedBefore := clientRemovedTestCount(clientRemovedReceivedCounter)
		usedBefore := clientRemovedTestCount(clientRemovedNoticeOutcomeCounters[ClientRemovedClosed])
		ignoredBefore := clientRemovedTestCount(clientRemovedNoticeOutcomeCounters[ClientRemovedNotHeld])
		duplicateBefore := clientRemovedTestCount(clientRemovedNoticeOutcomeCounters[ClientRemovedAlreadyClosed])

		listeners := []*clientRemovedTestListener{}
		for i := range listenerCount {
			// each client is held by one listener, or by none
			held := []server.Id{}
			for j, clientId := range clientIds {
				if j%(2*listenerCount) == i {
					held = append(held, clientId)
				}
			}
			listener := newClientRemovedTestListener(held...)
			listener.start(ctx, broker, flags)
			listeners = append(listeners, listener)
		}
		synctest.Wait()
		if count := broker.SubscriptionCount(); count != listenerCount*clientRemovedNoticeBucketCount {
			t.Fatalf("%d subscriptions, want %d", count, listenerCount*clientRemovedNoticeBucketCount)
		}

		for _, clientId := range clientIds {
			if receiverCount := clientRemovedTestPublish(broker, clientId); receiverCount != listenerCount {
				t.Fatalf("a notice reached %d sockets, want one for each of the %d listeners", receiverCount, listenerCount)
			}
		}
		synctest.Wait()

		heldCount := 0
		for i, listener := range listeners {
			heldCount += len(listener.heldClientIds())
			for _, clientId := range clientIds {
				if reports := listener.reported(clientId); !slices.Equal(reports, []ClientRemovedTrigger{ClientRemovedTriggerNotice}) {
					t.Fatalf("listener %d heard of a removal by %v, want one notice", i, reports)
				}
			}
			for _, clientId := range listener.heldClientIds() {
				if closes := listener.closeCount(clientId); closes != 1 {
					t.Fatalf("listener %d closed a held client %d times, want once", i, closes)
				}
			}
		}
		messageCount := 0
		for _, socket := range broker.Sockets() {
			messageCount += socket.DeliveryCount()
		}
		if want := listenerCount * len(clientIds); messageCount != want {
			t.Fatalf("%d messages for %d removals and %d listeners, want %d", messageCount, len(clientIds), listenerCount, want)
		}
		for _, c := range []struct {
			name string
			got  float64
			want int
		}{
			{"received", clientRemovedTestCount(clientRemovedReceivedCounter) - receivedBefore, listenerCount * len(clientIds)},
			{"used", clientRemovedTestCount(clientRemovedNoticeOutcomeCounters[ClientRemovedClosed]) - usedBefore, heldCount},
			{"ignored", clientRemovedTestCount(clientRemovedNoticeOutcomeCounters[ClientRemovedNotHeld]) - ignoredBefore, listenerCount*len(clientIds) - heldCount},
			{"duplicate", clientRemovedTestCount(clientRemovedNoticeOutcomeCounters[ClientRemovedAlreadyClosed]) - duplicateBefore, 0},
		} {
			if c.got != float64(c.want) {
				t.Errorf("%s +%v, want +%d", c.name, c.got, c.want)
			}
		}
	})
}

// A message that is not a client id is counted and dropped, and the channel
// goes on.
func TestClientRemovedNoticeIgnoresWhatIsNotANotice(t *testing.T) {
	clientRemovedTestBubble(t, func(t *testing.T, ctx context.Context) {
		const bucket = 7
		clientId := clientRemovedTestIdInBucket(bucket)
		broker := redisshardtest.NewBroker()
		listener := newClientRemovedTestListener(clientId)
		listener.start(ctx, broker, newClientRemovedTestFlags())
		synctest.Wait()
		socket := clientRemovedTestSocket(t, broker, bucket)
		invalidBefore := clientRemovedTestCount(clientRemovedInvalidCounter)
		for _, payload := range []string{"", "not-an-id", clientId.String() + "0", clientId.String()[1:]} {
			broker.Publish(clientRemovedNoticeChannels[bucket], payload)
		}
		synctest.Wait()
		if count := listener.reportCount(); count != 0 {
			t.Fatalf("%d removals reported from malformed notices", count)
		}
		if invalid := clientRemovedTestCount(clientRemovedInvalidCounter) - invalidBefore; invalid != 4 {
			t.Fatalf("invalid +%v, want +4", invalid)
		}
		clientRemovedTestPublish(broker, clientId)
		synctest.Wait()
		if closes := listener.closeCount(clientId); closes != 1 {
			t.Fatalf("a notice after the malformed ones closed the client %d times, want once", closes)
		}
		if clientRemovedTestSocket(t, broker, bucket) != socket {
			t.Fatal("malformed notices replaced the socket")
		}
	})
}

// The notices of a lost socket are gone. Each way a socket can be lost ends in
// a new subscription, whose check reads the flags of the clients held in that
// bucket, of no other bucket's, and closes the removed ones. The other buckets'
// notices go on meanwhile.
func TestClientRemovedNoticeResubscribeFindsWhatItMissed(t *testing.T) {
	for _, c := range []struct {
		name string
		lose func(broker *redisshardtest.Broker, socket *redisshardtest.Socket)
	}{
		{"a read error", func(broker *redisshardtest.Broker, socket *redisshardtest.Socket) {
			broker.Inject(socket, errors.New("synthetic connection lost"))
		}},
		{"a slot move", func(broker *redisshardtest.Broker, socket *redisshardtest.Socket) {
			broker.Migrate(socket.AnchorChannel())
		}},
		{"a silent node", func(broker *redisshardtest.Broker, socket *redisshardtest.Socket) {
			// no pong and no message: the incoming bound replaces the socket
			broker.SetAnswerPings(false)
		}},
	} {
		clientRemovedTestBubble(t, func(t *testing.T, ctx context.Context) {
			const bucket, otherBucket = 3, 11
			missedClientId := clientRemovedTestIdInBucket(bucket)
			liveClientId := clientRemovedTestIdInBucket(bucket)
			otherClientId := clientRemovedTestIdInBucket(otherBucket)
			broker := redisshardtest.NewBroker()
			flags := newClientRemovedTestFlags()
			listener := newClientRemovedTestListener(missedClientId, liveClientId, otherClientId)
			listener.start(ctx, broker, flags)
			synctest.Wait()
			if read, _ := flags.takeReads(); len(read) != 3 {
				t.Fatalf("%s: the first subscriptions' checks read %d flags, want each of the 3 held clients'", c.name, len(read))
			}
			checkUsedBefore := clientRemovedTestCount(clientRemovedCheckUsedCounter)

			lostSocket := clientRemovedTestSocket(t, broker, bucket)
			if c.name == "a silent node" {
				c.lose(broker, lostSocket)
				// every idle socket of a silent node goes; wait out the bound and
				// answer again before the replacements open
				for !lostSocket.Closed() {
					time.Sleep(100 * time.Millisecond)
					synctest.Wait()
				}
				broker.SetAnswerPings(true)
			} else {
				c.lose(broker, lostSocket)
				synctest.Wait()
			}
			if !lostSocket.Closed() {
				t.Fatalf("%s: the lost socket is open", c.name)
			}

			// removed while its channel has no subscription
			flags.set(missedClientId)
			if receiverCount := clientRemovedTestPublish(broker, missedClientId); receiverCount != 0 {
				t.Fatalf("%s: the notice reached %d sockets in the gap", c.name, receiverCount)
			}
			if c.name != "a silent node" {
				flags.set(otherClientId)
				clientRemovedTestPublish(broker, otherClientId)
				synctest.Wait()
				if closes := listener.closeCount(otherClientId); closes != 1 {
					t.Fatalf("%s: the other bucket's notice closed its client %d times in the gap, want once", c.name, closes)
				}
			}
			if closes := listener.closeCount(missedClientId); closes != 0 {
				t.Fatalf("%s: the missed removal closed its client in the gap", c.name)
			}
			flags.takeReads()

			time.Sleep(DefaultClientRemovedNoticeSettings().Subscription.MinReconnectTimeout)
			synctest.Wait()
			if closes := listener.closeCount(missedClientId); closes != 1 {
				t.Fatalf("%s: the resubscription closed the missed client %d times, want once", c.name, closes)
			}
			if reports := listener.reported(missedClientId); !slices.Equal(reports, []ClientRemovedTrigger{ClientRemovedTriggerCheck}) {
				t.Fatalf("%s: the missed removal was reported by %v, want the check", c.name, reports)
			}
			if closes := listener.closeCount(liveClientId); closes != 0 {
				t.Fatalf("%s: the check closed a client that was not removed", c.name)
			}
			if c.name != "a silent node" {
				read, _ := flags.takeReads()
				if len(read) != 2 || !slices.Contains(read, missedClientId) || !slices.Contains(read, liveClientId) {
					t.Fatalf("%s: the check read %d flags, want those of the 2 clients held in the bucket", c.name, len(read))
				}
			}
			if used := clientRemovedTestCount(clientRemovedCheckUsedCounter) - checkUsedBefore; used != 1 {
				t.Fatalf("%s: check_used +%v, want +1", c.name, used)
			}

			// the channel goes on
			clientRemovedTestPublish(broker, liveClientId)
			synctest.Wait()
			if closes := listener.closeCount(liveClientId); closes != 1 {
				t.Fatalf("%s: a notice after the resubscription closed its client %d times, want once", c.name, closes)
			}
		})
	}
}

// The four steps of a removal and a subscription, in every order they can take.
// With the flag written before the notice is sent, every order finds the
// removal and closes the client once. With the two swapped one order loses it
// (the notice, then the subscription, then the flag read, then the flag), which
// is why the sender writes the flag first.
func TestClientRemovalIsFoundInEveryOrder(t *testing.T) {
	const flag, notice, subscribe, read = "flag", "notice", "subscribe", "read"
	orders := [][]string{}
	var permute func(order []string, rest []string)
	permute = func(order []string, rest []string) {
		if len(rest) == 0 {
			// a subscription's check reads after it has applied
			if slices.Index(order, subscribe) < slices.Index(order, read) {
				orders = append(orders, slices.Clone(order))
			}
			return
		}
		for i := range rest {
			permute(append(slices.Clone(order), rest[i]), slices.Delete(slices.Clone(rest), i, i+1))
		}
	}
	permute(nil, []string{flag, notice, subscribe, read})
	if len(orders) != 12 {
		t.Fatalf("%d orders, want 12", len(orders))
	}

	flagFirstCount, lostOrders := 0, []string{}
	for _, order := range orders {
		flagFirst := slices.Index(order, flag) < slices.Index(order, notice)
		clientRemovedTestBubble(t, func(t *testing.T, ctx context.Context) {
			const bucket = 5
			clientId := clientRemovedTestIdInBucket(bucket)
			broker := redisshardtest.NewBroker()
			flags := newClientRemovedTestFlags()
			subscribeGate, readGate := make(chan struct{}), make(chan struct{})
			brokerSource := clientRemovedTestSource(broker)
			settings := DefaultClientRemovedNoticeSettings()
			settings.SubscriptionSource = &server.RedisShardSubscriptionSource{
				Open: func(ctx context.Context, channel string) (server.RedisShardSubscription, error) {
					if channel == clientRemovedNoticeChannels[bucket] {
						select {
						case <-subscribeGate:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return brokerSource.Open(ctx, channel)
				},
			}
			settings.ReadRemovedClientIds = func(ctx context.Context, clientIds []server.Id) ([]server.Id, int) {
				select {
				case <-readGate:
				case <-ctx.Done():
					return nil, len(clientIds)
				}
				return flags.read(ctx, clientIds)
			}
			listener := newClientRemovedTestListener(clientId)
			NewClientRemovedNotices(ctx, settings, listener.handler())
			synctest.Wait()

			for _, step := range order {
				switch step {
				case flag:
					flags.set(clientId)
				case notice:
					clientRemovedTestPublish(broker, clientId)
				case subscribe:
					close(subscribeGate)
				case read:
					close(readGate)
				}
				synctest.Wait()
			}

			closes := listener.closeCount(clientId)
			if flagFirst {
				flagFirstCount += 1
				if closes != 1 {
					t.Errorf("%v closed the client %d times, want once (reports %v)", order, closes, listener.reported(clientId))
				}
			} else if closes == 0 {
				lostOrders = append(lostOrders, strings.Join(order, " "))
			}
		})
	}
	if flagFirstCount != 6 {
		t.Fatalf("%d orders with the flag first, want 6", flagFirstCount)
	}
	if want := []string{"notice subscribe read flag"}; !slices.Equal(lostOrders, want) {
		t.Fatalf("with the notice first these orders lose the removal: %v, want %v", lostOrders, want)
	}
}

// A subscription that starts while a check is reading gets a check of its own:
// the flags the first read were read before it.
func TestClientRemovedCheckRunsAgainForASubscriptionDuringIt(t *testing.T) {
	clientRemovedTestBubble(t, func(t *testing.T, ctx context.Context) {
		const bucket = 9
		clientId := clientRemovedTestIdInBucket(bucket)
		broker := redisshardtest.NewBroker()
		flags := newClientRemovedTestFlags()
		reading := make(chan struct{}, 16)
		release := make(chan struct{})
		settings := DefaultClientRemovedNoticeSettings()
		// the bubble's clock does not run while the test holds the read
		settings.CheckTimeout = time.Hour
		settings.SubscriptionSource = clientRemovedTestSource(broker)
		settings.ReadRemovedClientIds = func(ctx context.Context, clientIds []server.Id) ([]server.Id, int) {
			removedClientIds, failedCount := flags.read(ctx, clientIds)
			reading <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return removedClientIds, failedCount
		}
		listener := newClientRemovedTestListener(clientId)
		NewClientRemovedNotices(ctx, settings, listener.handler())
		synctest.Wait()
		<-reading

		// removed, and its notice lost, after the held check read the flag
		broker.Inject(clientRemovedTestSocket(t, broker, bucket), errors.New("synthetic connection lost"))
		synctest.Wait()
		flags.set(clientId)
		clientRemovedTestPublish(broker, clientId)
		time.Sleep(settings.Subscription.MinReconnectTimeout)
		synctest.Wait()
		clientRemovedTestSocket(t, broker, bucket)
		if closes := listener.closeCount(clientId); closes != 0 {
			t.Fatal("a check ran beside the held one")
		}

		close(release)
		synctest.Wait()
		if closes := listener.closeCount(clientId); closes != 1 {
			t.Fatalf("the second check closed the client %d times, want once", closes)
		}
	})
}

// A check reads its flags in batches, and a flag that cannot be read hides no
// other: it counts as failed, and its client is left to the next subscription.
func TestClientRemovedCheckReadsInBatchesAndSurvivesFailedReads(t *testing.T) {
	clientRemovedTestBubble(t, func(t *testing.T, ctx context.Context) {
		const bucket = 2
		clientIds := []server.Id{}
		for range 23 {
			clientIds = append(clientIds, clientRemovedTestIdInBucket(bucket))
		}
		failedClientId, removedClientId := clientIds[4], clientIds[20]
		broker := redisshardtest.NewBroker()
		flags := newClientRemovedTestFlags()
		flags.set(failedClientId, removedClientId)
		flags.fail(failedClientId)
		readBefore := clientRemovedTestCount(clientRemovedCheckReadCounter)
		failedBefore := clientRemovedTestCount(clientRemovedCheckFailedCounter)

		settings := DefaultClientRemovedNoticeSettings()
		settings.CheckBatchSize = 5
		settings.SubscriptionSource = clientRemovedTestSource(broker)
		settings.ReadRemovedClientIds = flags.read
		listener := newClientRemovedTestListener(clientIds...)
		NewClientRemovedNotices(ctx, settings, listener.handler())
		synctest.Wait()

		read, batchSizes := flags.takeReads()
		slices.SortFunc(read, server.Id.Cmp)
		slices.SortFunc(clientIds, server.Id.Cmp)
		if !slices.Equal(read, clientIds) {
			t.Fatalf("the check read %d flags, want each of the %d held clients' once", len(read), len(clientIds))
		}
		if !slices.Equal(batchSizes, []int{5, 5, 5, 5, 3}) {
			t.Fatalf("the check read batches of %v", batchSizes)
		}
		if closes := listener.closeCount(removedClientId); closes != 1 {
			t.Fatalf("the removed client closed %d times, want once", closes)
		}
		if count := listener.reportCount(); count != 1 {
			t.Fatalf("%d removals reported, want 1", count)
		}
		if got := clientRemovedTestCount(clientRemovedCheckReadCounter) - readBefore; got != 22 {
			t.Errorf("check_read +%v, want +22", got)
		}
		if got := clientRemovedTestCount(clientRemovedCheckFailedCounter) - failedBefore; got != 1 {
			t.Errorf("check_failed +%v, want +1", got)
		}

		// the next subscription reads it again
		flags.stateLock.Lock()
		clear(flags.unread)
		flags.stateLock.Unlock()
		broker.Migrate(clientRemovedNoticeChannels[bucket])
		time.Sleep(settings.Subscription.MinReconnectTimeout)
		synctest.Wait()
		if closes := listener.closeCount(failedClientId); closes != 1 {
			t.Fatalf("the client whose flag could not be read closed %d times after the next subscription, want once", closes)
		}
	})
}

// A handler that raises for one client ends neither its channel's reader nor
// the checks, which serve every other client.
func TestClientRemovedNoticesSurviveAHandlerRaise(t *testing.T) {
	clientRemovedTestBubble(t, func(t *testing.T, ctx context.Context) {
		const bucket = 13
		raisingClientId, clientId, checkedClientId := clientRemovedTestIdInBucket(bucket), clientRemovedTestIdInBucket(bucket), clientRemovedTestIdInBucket(bucket)
		broker := redisshardtest.NewBroker()
		flags := newClientRemovedTestFlags()
		listener := newClientRemovedTestListener(raisingClientId, clientId, checkedClientId)
		settings := DefaultClientRemovedNoticeSettings()
		settings.SubscriptionSource = clientRemovedTestSource(broker)
		settings.ReadRemovedClientIds = flags.read
		handler := listener.handler()
		handler.Removed = func(clientId server.Id, trigger ClientRemovedTrigger) ClientRemovedOutcome {
			if clientId == raisingClientId {
				panic(errors.New("synthetic handler failure"))
			}
			return listener.removed(clientId, trigger)
		}
		NewClientRemovedNotices(ctx, settings, handler)
		synctest.Wait()
		socket := clientRemovedTestSocket(t, broker, bucket)
		clientRemovedTestPublish(broker, raisingClientId)
		clientRemovedTestPublish(broker, clientId)
		synctest.Wait()
		if closes := listener.closeCount(clientId); closes != 1 {
			t.Fatalf("the notice after the raise closed its client %d times, want once", closes)
		}
		if clientRemovedTestSocket(t, broker, bucket) != socket {
			t.Fatal("the raise replaced the channel's socket")
		}

		flags.set(raisingClientId, checkedClientId)
		broker.Migrate(clientRemovedNoticeChannels[bucket])
		time.Sleep(settings.Subscription.MinReconnectTimeout)
		synctest.Wait()
		if closes := listener.closeCount(checkedClientId); closes != 1 {
			t.Fatalf("a check past the raise closed its client %d times, want once", closes)
		}
	})
}

// The subscriptions end with the context: every socket closes and Done reports
// it.
func TestClientRemovedNoticesEndWithTheirContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		broker := redisshardtest.NewBroker()
		listener := newClientRemovedTestListener()
		listener.start(ctx, broker, newClientRemovedTestFlags())
		synctest.Wait()
		if count := broker.SubscriptionCount(); count != clientRemovedNoticeBucketCount {
			t.Fatalf("%d subscriptions, want %d", count, clientRemovedNoticeBucketCount)
		}
		select {
		case <-listener.notices.Done():
			t.Fatal("done before the context ended")
		default:
		}
		cancel()
		synctest.Wait()
		select {
		case <-listener.notices.Done():
		default:
			t.Fatal("not done after the context ended")
		}
		for _, socket := range broker.Sockets() {
			if !socket.Closed() {
				t.Fatalf("the socket of %s is open after the context ended", socket.AnchorChannel())
			}
		}
	})
}

// Settings that could not read a flag, and handlers that could not act, are
// refused when the process starts.
func TestClientRemovedNoticesRefuseInvalidSettings(t *testing.T) {
	listener := newClientRemovedTestListener()
	for i, c := range []struct {
		settings *ClientRemovedNoticeSettings
		handler  *ClientRemovedNoticeHandler
	}{
		{&ClientRemovedNoticeSettings{}, listener.handler()},
		{DefaultClientRemovedNoticeSettings(), &ClientRemovedNoticeHandler{Removed: listener.removed}},
		{DefaultClientRemovedNoticeSettings(), &ClientRemovedNoticeHandler{HeldClientIds: listener.heldClientIds}},
	} {
		if r := server.HandleError(func() {
			NewClientRemovedNotices(t.Context(), c.settings, c.handler)
		}); r == nil {
			t.Errorf("case %d was accepted", i)
		}
	}
	// each call has settings of its own
	settings := DefaultClientRemovedNoticeSettings()
	settings.CheckBatchSize = 1
	settings.Subscription.ReceiveTimeout = time.Minute
	if other := DefaultClientRemovedNoticeSettings(); other.CheckBatchSize == 1 || other.Subscription.ReceiveTimeout == time.Minute {
		t.Error("the default settings are shared")
	}
}
