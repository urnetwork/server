package model

// A connect process's own removal channel (ClientRemovedProcessChannel), in
// the in-memory shard broker of client_removed_notice_test.go.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/redisshardtest"
)

// Subscribes the listener on the broker to its process channel, and to the
// bucket channels when readBuckets, with the flags its checks read.
func (self *clientRemovedTestListener) startProcess(ctx context.Context, broker *redisshardtest.Broker, flags *clientRemovedTestFlags, processChannel string, readBuckets bool) {
	settings := DefaultClientRemovedNoticeSettings()
	settings.SubscriptionSource = clientRemovedTestSource(broker)
	settings.ReadRemovedClientIds = flags.read
	settings.ProcessChannel = processChannel
	settings.ReadBucketChannels = readBuckets
	self.notices = NewClientRemovedNotices(ctx, settings, self.handler())
}

// The process channel's name is the wire format between every sender and
// connect, pinned here: the process's host, service and block, as its
// transports' connection rows name them, under one hash tag.
func TestClientRemovedProcessChannel(t *testing.T) {
	channel := ClientRemovedProcessChannel("synthetic-host-3", "connect", "g2")
	if want := "client-removed:v2:{synthetic-host-3.connect.g2}"; channel != want {
		t.Fatalf("the process channel is %s, want %s", channel, want)
	}
	if ClientRemovedProcessChannel("synthetic-host-3", "connect", "g3") == channel {
		t.Fatal("two blocks of a host share a channel")
	}
	for _, bucketChannel := range clientRemovedNoticeChannels {
		if bucketChannel == channel {
			t.Fatal("a process channel is a bucket channel")
		}
	}
	if !DefaultClientRemovedNoticeSettings().ReadBucketChannels || DefaultClientRemovedNoticeSettings().ProcessChannel != "" {
		t.Fatal("the default settings do not read the bucket channels alone, as a proxy does")
	}
}

// A process's channel is named by the identity its transports' connection rows
// record, the process environment's host, service and block, which a sender
// reads back from those rows.
func TestClientRemovedProcessChannelOfThisProcess(t *testing.T) {
	t.Setenv("WARP_HOST", "synthetic-host-4")
	t.Setenv("WARP_SERVICE", "connect")
	t.Setenv("WARP_BLOCK", "g3")
	if host, service, block := connectionProcessIdentity(); host != "synthetic-host-4" || service != "connect" || block != "g3" {
		t.Fatalf("the connection rows record %s, %s, %s", host, service, block)
	}
	if channel := ClientRemovedProcessChannelOfThisProcess(); channel != ClientRemovedProcessChannel("synthetic-host-4", "connect", "g3") {
		t.Fatalf("this process reads %s", channel)
	}
}

// A notice on a process's channel reaches that process alone, and a listener
// of the bucket channels does not hear it. A notice for a client the process
// does not hold closes nothing.
func TestClientRemovedProcessNoticeReachesOnlyItsProcess(t *testing.T) {
	clientRemovedTestBubble(t, func(t *testing.T, ctx context.Context) {
		broker := redisshardtest.NewBroker()
		flags := newClientRemovedTestFlags()
		clientIds := clientRemovedTestIds(21, 3)
		channels := []string{
			ClientRemovedProcessChannel("synthetic-host-1", "connect", "g1"),
			ClientRemovedProcessChannel("synthetic-host-1", "connect", "g2"),
		}
		first, second, buckets := newClientRemovedTestListener(clientIds[0]), newClientRemovedTestListener(clientIds[1]), newClientRemovedTestListener(clientIds...)
		first.startProcess(ctx, broker, flags, channels[0], false)
		second.startProcess(ctx, broker, flags, channels[1], false)
		buckets.start(ctx, broker, flags)
		synctest.Wait()
		if count := broker.SubscriptionCount(); count != 2+clientRemovedNoticeBucketCount {
			t.Fatalf("%d subscriptions, want one for each process and the bucket listener's %d", count, clientRemovedNoticeBucketCount)
		}

		if receiverCount := broker.Publish(channels[0], clientIds[0].String()); receiverCount != 1 {
			t.Fatalf("the notice reached %d sockets, want the first process's", receiverCount)
		}
		// a client the first process does not hold
		broker.Publish(channels[0], clientIds[2].String())
		synctest.Wait()
		if reports := first.reported(clientIds[0]); !slices.Equal(reports, []ClientRemovedTrigger{ClientRemovedTriggerNotice}) || first.closeCount(clientIds[0]) != 1 {
			t.Fatalf("the first process heard of its client's removal by %v", reports)
		}
		if reports := first.reported(clientIds[2]); len(reports) != 1 || first.closeCount(clientIds[2]) != 0 {
			t.Fatalf("a notice for a client the first process does not hold: %v", reports)
		}
		if count := second.reportCount() + buckets.reportCount(); count != 0 {
			t.Fatalf("the other listeners heard %d reports of the first process's notices", count)
		}
	})
}

// The process channel covers every client the process holds, so the start of
// its subscription, first or after a loss, reads the flag of every held client
// whatever its bucket: a removal sent to the process while it had no
// subscription is found.
func TestClientRemovedProcessSubscriptionChecksEveryHeldClient(t *testing.T) {
	clientRemovedTestBubble(t, func(t *testing.T, ctx context.Context) {
		broker := redisshardtest.NewBroker()
		flags := newClientRemovedTestFlags()
		held := []server.Id{}
		for bucket := range clientRemovedNoticeBucketCount {
			held = append(held, clientRemovedTestIdInBucket(bucket))
		}
		channel := ClientRemovedProcessChannel("synthetic-host-2", "connect", "g4")
		listener := newClientRemovedTestListener(held...)
		listener.startProcess(ctx, broker, flags, channel, false)
		synctest.Wait()
		if read, _ := flags.takeReads(); len(read) != len(held) {
			t.Fatalf("the first subscription's check read %d flags, want each of the %d held clients'", len(read), len(held))
		}

		sockets := broker.LiveSockets(channel)
		if len(sockets) != 1 {
			t.Fatalf("the process channel has %d sockets, want 1", len(sockets))
		}
		broker.Inject(sockets[0], errors.New("synthetic connection lost"))
		synctest.Wait()
		missed := held[5]
		flags.set(missed)
		if receiverCount := broker.Publish(channel, missed.String()); receiverCount != 0 {
			t.Fatalf("the notice reached %d sockets in the gap", receiverCount)
		}
		time.Sleep(DefaultClientRemovedNoticeSettings().Subscription.MinReconnectTimeout)
		synctest.Wait()
		if reports := listener.reported(missed); !slices.Equal(reports, []ClientRemovedTrigger{ClientRemovedTriggerCheck}) {
			t.Fatalf("the missed removal was heard of by %v, want the check", reports)
		}
		if read, _ := flags.takeReads(); len(read) != len(held) {
			t.Fatalf("the resubscription's check read %d flags, want each of the %d held clients'", len(read), len(held))
		}
	})
}

// A process reads nothing at all only by mistake.
func TestClientRemovedNoticesRefuseNoChannel(t *testing.T) {
	settings := DefaultClientRemovedNoticeSettings()
	settings.ReadBucketChannels = false
	defer func() {
		if recover() == nil {
			t.Fatal("settings that read no channel were taken")
		}
	}()
	NewClientRemovedNotices(t.Context(), settings, newClientRemovedTestListener().handler())
}

// Publishes notices on the broker as the sender's pipeline does.
func clientRemovedTestBrokerPublish(broker *redisshardtest.Broker) func(context.Context, []clientRemovedNotice) []clientRemovedPublication {
	return func(_ context.Context, notices []clientRemovedNotice) []clientRemovedPublication {
		publications := make([]clientRemovedPublication, len(notices))
		for i, notice := range notices {
			publications[i].receiverCount = int64(broker.Publish(notice.channel, notice.clientId.String()))
		}
		return publications
	}
}

// Main 12-14 (CPUOPT20 connect 6, proxy 4): every removal went on the bucket
// channels, so every connect process and every proxy read it, though only the
// processes a client was connected to, and the proxy holding it as a device,
// act on it; about half were a hosted proxy's retirements of its own window
// clients, which no proxy holds. A removal now goes to the connect processes
// its client is connected to, and an api removal also on the bucket channels:
// a window-client retirement reaches its connect process and no proxy, an api
// retirement still reaches every proxy, and a retirement of a client with no
// connection sends nothing.
func TestClientRemovedRoutesReachOnlyTheProcessesThatNeedThem(t *testing.T) {
	clientRemovedTestBubble(t, func(t *testing.T, ctx context.Context) {
		broker := redisshardtest.NewBroker()
		flags := newClientRemovedTestFlags()
		clientIds := clientRemovedTestIds(22, 3)
		window, device, idle := clientIds[0], clientIds[1], clientIds[2]
		channels := []string{
			ClientRemovedProcessChannel("synthetic-host-1", "connect", "g1"),
			ClientRemovedProcessChannel("synthetic-host-2", "connect", "g1"),
		}
		// the first connect process holds the window client and the device's
		// client; connect still reads the bucket channels in this build
		first, second, proxy := newClientRemovedTestListener(window, device), newClientRemovedTestListener(), newClientRemovedTestListener(device)
		first.startProcess(ctx, broker, flags, channels[0], true)
		second.startProcess(ctx, broker, flags, channels[1], true)
		proxy.start(ctx, broker, flags)
		synctest.Wait()

		processChannels := map[server.Id][]string{window: {channels[0]}, device: {channels[0]}}
		send := func(routes *ClientRemovedRoutes, clientIds ...server.Id) {
			publishClientRemovedNotices(ctx, routes.notices(clientIds), DefaultClientRemovedSendSettings(), clientRemovedTestBrokerPublish(broker))
			synctest.Wait()
		}
		send(clientRemovedRoutesOf(WithClientRemovedOwnRetirement(ctx), processChannels), window, idle)
		if reports := first.reported(window); !slices.Equal(reports, []ClientRemovedTrigger{ClientRemovedTriggerNotice}) || first.closeCount(window) != 1 {
			t.Fatalf("the window client's connect process heard of its retirement by %v", reports)
		}
		if count := second.reportCount() + proxy.reportCount(); count != 0 {
			t.Fatalf("a window-client retirement reached another connect process or a proxy %d times", count)
		}
		if count := len(first.reported(idle)); count != 0 {
			t.Fatalf("the retirement of a client with no connection was sent %d times", count)
		}

		send(clientRemovedRoutesOf(ctx, processChannels), device)
		if first.closeCount(device) != 1 || len(first.reported(device)) != 2 {
			t.Fatalf("the device's connect process closed it %d times on %d reports, want once on its channel's and its bucket's", first.closeCount(device), len(first.reported(device)))
		}
		if reports := proxy.reported(device); !slices.Equal(reports, []ClientRemovedTrigger{ClientRemovedTriggerNotice}) || proxy.closeCount(device) != 1 {
			t.Fatalf("the proxy heard of an api removal by %v", reports)
		}
		if reports := second.reported(device); len(reports) != 1 {
			t.Fatalf("another connect process heard of an api removal %d times on the bucket channel, want once", len(reports))
		}
	})
}

// A synthetic fleet: connect processes that read their own channel and, with
// connectReadsBuckets (before build C), the bucket channels; proxies that read
// the bucket channels.
type clientRemovedTestFleet struct {
	broker         *redisshardtest.Broker
	flags          *clientRemovedTestFlags
	connects       []*clientRemovedTestListener
	connectChannel []string
	proxies        []*clientRemovedTestListener
}

func newClientRemovedTestFleet(ctx context.Context, connectHeld [][]server.Id, proxyHeld [][]server.Id, connectReadsBuckets bool) *clientRemovedTestFleet {
	fleet := &clientRemovedTestFleet{
		broker: redisshardtest.NewBroker(),
		flags:  newClientRemovedTestFlags(),
	}
	for i, held := range connectHeld {
		channel := ClientRemovedProcessChannel(fmt.Sprintf("synthetic-host-%d", i+1), "connect", "g1")
		listener := newClientRemovedTestListener(held...)
		listener.startProcess(ctx, fleet.broker, fleet.flags, channel, connectReadsBuckets)
		fleet.connects = append(fleet.connects, listener)
		fleet.connectChannel = append(fleet.connectChannel, channel)
	}
	for _, held := range proxyHeld {
		listener := newClientRemovedTestListener(held...)
		listener.start(ctx, fleet.broker, fleet.flags)
		fleet.proxies = append(fleet.proxies, listener)
	}
	synctest.Wait()
	return fleet
}

// Sends the notices as the sender's pipeline does, and returns the sockets
// they reached: the receipts every process reads.
func (self *clientRemovedTestFleet) send(ctx context.Context, notices []clientRemovedNotice) (receipts int) {
	publish := clientRemovedTestBrokerPublish(self.broker)
	publishClientRemovedNotices(ctx, notices, DefaultClientRemovedSendSettings(), func(ctx context.Context, notices []clientRemovedNotice) []clientRemovedPublication {
		publications := publish(ctx, notices)
		for _, publication := range publications {
			receipts += int(publication.receiverCount)
		}
		return publications
	})
	synctest.Wait()
	return
}

// What each process read and closed.
type clientRemovedTestFleetCount struct {
	receipts      int
	connectReads  []int
	proxyReads    []int
	connectCloses int
	proxyCloses   int
}

func (self *clientRemovedTestFleet) count(receipts int, clientIds []server.Id) *clientRemovedTestFleetCount {
	count := &clientRemovedTestFleetCount{receipts: receipts}
	for _, listener := range self.connects {
		count.connectReads = append(count.connectReads, listener.reportCount())
		for _, clientId := range clientIds {
			count.connectCloses += listener.closeCount(clientId)
		}
	}
	for _, listener := range self.proxies {
		count.proxyReads = append(count.proxyReads, listener.reportCount())
		for _, clientId := range clientIds {
			count.proxyCloses += listener.closeCount(clientId)
		}
	}
	return count
}

// Main 12-17 (CPUOPT20 item 5, n2): every removal went on the bucket channels,
// which every proxy and every connect process reads, though only the processes
// that hold the client act on it: the 70 proxies read 27.5k notices a second
// and used 15. About half of all removals are a hosted proxy's retirements of
// its own window clients, which no proxy holds. Over one synthetic fleet (3
// connect processes, 4 proxies) and one mix of removals (8 window-client
// retirements, 4 api removals of devices, 2 api removals of clients with no
// connection), this counts what each process reads with the bucket notices the
// senders sent before this build (clientRemovedBucketNotices, what
// SetClientsRemoved sends) and with this build's routes: each proxy reads 6
// notices instead of 14, and every client is closed where it is held, once,
// as before. The connect processes read their clients' notices twice until
// build C stops them reading the bucket channels (connect's
// exchangeClientRemovedNoticeSettings); then each reads its own clients'
// alone, and the receipts are 36.
func TestClientRemovedRoutesCountWhatEachProcessReads(t *testing.T) {
	clientIds := clientRemovedTestIds(23, 14)
	windows, devices, unconnected := clientIds[:8], clientIds[8:12], clientIds[12:]
	connectHeld := make([][]server.Id, 3)
	proxyHeld := make([][]server.Id, 4)
	processOf := map[server.Id]int{}
	for i, clientId := range windows {
		connectHeld[i%3] = append(connectHeld[i%3], clientId)
		processOf[clientId] = i % 3
	}
	for i, clientId := range devices {
		connectHeld[i%3] = append(connectHeld[i%3], clientId)
		processOf[clientId] = i % 3
		// a hosted device's client, held by a proxy
		proxyHeld[i%4] = append(proxyHeld[i%4], clientId)
	}
	apiRemoved := append(slices.Clone(devices), unconnected...)

	run := func(connectReadsBuckets bool, notices func(fleet *clientRemovedTestFleet, ctx context.Context) []clientRemovedNotice) (count *clientRemovedTestFleetCount) {
		clientRemovedTestBubble(t, func(t *testing.T, ctx context.Context) {
			fleet := newClientRemovedTestFleet(ctx, connectHeld, proxyHeld, connectReadsBuckets)
			count = fleet.count(fleet.send(ctx, notices(fleet, ctx)), clientIds)
		})
		return
	}
	before := run(true, func(fleet *clientRemovedTestFleet, ctx context.Context) []clientRemovedNotice {
		return clientRemovedBucketNotices(clientIds)
	})
	routed := func(fleet *clientRemovedTestFleet, ctx context.Context) []clientRemovedNotice {
		// what the removals' transactions read: each connected client's process
		processChannels := map[server.Id][]string{}
		for clientId, process := range processOf {
			processChannels[clientId] = []string{fleet.connectChannel[process]}
		}
		return append(
			clientRemovedRoutesOf(WithClientRemovedOwnRetirement(ctx), processChannels).notices(windows),
			clientRemovedRoutesOf(ctx, processChannels).notices(apiRemoved)...,
		)
	}
	after := run(true, routed)
	afterC := run(false, routed)
	t.Logf("receipts before %d after %d after C %d; a proxy reads %v -> %v -> %v, a connect process %v -> %v -> %v", before.receipts, after.receipts, afterC.receipts, before.proxyReads, after.proxyReads, afterC.proxyReads, before.connectReads, after.connectReads, afterC.connectReads)

	if !slices.Equal(before.proxyReads, []int{14, 14, 14, 14}) || !slices.Equal(before.connectReads, []int{14, 14, 14}) || before.receipts != 7*14 {
		t.Fatalf("before: every process reads every removal: proxies %v, connect %v, %d receipts", before.proxyReads, before.connectReads, before.receipts)
	}
	// the proxies read the api removals alone
	if !slices.Equal(after.proxyReads, []int{6, 6, 6, 6}) {
		t.Fatalf("after: the proxies read %v notices, want the 6 api removals each", after.proxyReads)
	}
	// connect: the 6 api removals on the buckets, and on its own channel its
	// windows' retirements and its devices' removals
	if !slices.Equal(after.connectReads, []int{6 + 3 + 2, 6 + 3 + 1, 6 + 2 + 1}) {
		t.Fatalf("after: the connect processes read %v notices, want [11 10 9]", after.connectReads)
	}
	if after.receipts != 4*6+11+10+9 {
		t.Fatalf("after: %d receipts, want %d", after.receipts, 4*6+11+10+9)
	}
	// build C: connect reads its own channel alone
	if !slices.Equal(afterC.proxyReads, []int{6, 6, 6, 6}) || !slices.Equal(afterC.connectReads, []int{3 + 2, 3 + 1, 2 + 1}) || afterC.receipts != 4*6+5+4+3 {
		t.Fatalf("after C: the proxies read %v, the connect processes %v, %d receipts; want [6 6 6 6], [5 4 3] and 36", afterC.proxyReads, afterC.connectReads, afterC.receipts)
	}
	// what is held of each client closes once, where it is held, every way
	for _, count := range []*clientRemovedTestFleetCount{before, after, afterC} {
		if count.connectCloses != len(windows)+len(devices) || count.proxyCloses != len(devices) {
			t.Fatalf("closed %d at connect and %d at the proxies, want %d and %d", count.connectCloses, count.proxyCloses, len(windows)+len(devices), len(devices))
		}
	}
}

// A removal's routes are the connect processes its client is connected to as
// the removal's transaction reads them, so they follow the client through the
// churn of processes. With the routes alone (a window-client retirement, which
// has no bucket notice): a client that moved is closed by the process it moved
// to and not heard of by the one it left; a client connected to two processes
// during a reconnect is closed by both; a process that restarted under the same
// host, service and block reads its predecessor's channel; a removal sent while
// no process read the channel is found by the next process's first check; and
// a route to a process that is gone reaches no one, fails nothing, and does not
// hold back the other routes.
func TestClientRemovedRoutesFollowTheClientAcrossConnectProcesses(t *testing.T) {
	clientRemovedTestBubble(t, func(t *testing.T, ctx context.Context) {
		broker := redisshardtest.NewBroker()
		flags := newClientRemovedTestFlags()
		clientIds := clientRemovedTestIds(24, 5)
		moved, reconnecting, restarted, missed, stale := clientIds[0], clientIds[1], clientIds[2], clientIds[3], clientIds[4]
		channels := []string{
			ClientRemovedProcessChannel("synthetic-host-1", "connect", "g1"),
			ClientRemovedProcessChannel("synthetic-host-2", "connect", "g1"),
			ClientRemovedProcessChannel("synthetic-host-3", "connect", "g1"),
		}
		type process struct {
			listener *clientRemovedTestListener
			stop     context.CancelFunc
		}
		start := func(channel string, held ...server.Id) *process {
			processCtx, stop := context.WithCancel(ctx)
			listener := newClientRemovedTestListener(held...)
			listener.startProcess(processCtx, broker, flags, channel, false)
			synctest.Wait()
			return &process{listener: listener, stop: stop}
		}
		exit := func(p *process) {
			p.stop()
			<-p.listener.notices.Done()
			synctest.Wait()
		}
		send := func(processChannels map[server.Id][]string, clientIds ...server.Id) {
			flags.set(clientIds...)
			publishClientRemovedNotices(ctx, clientRemovedRoutesOf(WithClientRemovedOwnRetirement(ctx), processChannels).notices(clientIds), DefaultClientRemovedSendSettings(), clientRemovedTestBrokerPublish(broker))
			synctest.Wait()
		}
		closedByNotice := func(p *process, clientId server.Id) bool {
			return slices.Equal(p.listener.reported(clientId), []ClientRemovedTrigger{ClientRemovedTriggerNotice}) && p.listener.closeCount(clientId) == 1
		}

		// moved from the first process to the second
		first, second := start(channels[0], reconnecting), start(channels[1], moved, reconnecting)
		send(map[server.Id][]string{moved: {channels[1]}}, moved)
		if !closedByNotice(second, moved) || first.listener.reportCount() != 0 {
			t.Fatalf("a moved client: its process heard %v, the process it left %d reports", second.listener.reported(moved), first.listener.reportCount())
		}

		// connected to two processes during a reconnect
		send(map[server.Id][]string{reconnecting: {channels[0], channels[1]}}, reconnecting)
		if !closedByNotice(first, reconnecting) || !closedByNotice(second, reconnecting) {
			t.Fatalf("a reconnecting client: closed %d and %d times", first.listener.closeCount(reconnecting), second.listener.closeCount(reconnecting))
		}

		// the second process restarts under its host, service and block
		exit(second)
		secondAgain := start(channels[1], restarted, stale)
		send(map[server.Id][]string{restarted: {channels[1]}}, restarted)
		if !closedByNotice(secondAgain, restarted) || len(second.listener.reported(restarted)) != 0 {
			t.Fatalf("after a restart: the new process heard %v, the old one %v", secondAgain.listener.reported(restarted), second.listener.reported(restarted))
		}

		// the first process exits; a removal is sent before its successor reads
		exit(first)
		send(map[server.Id][]string{missed: {channels[0]}}, missed)
		firstAgain := start(channels[0], missed)
		if reports := firstAgain.listener.reported(missed); !slices.Equal(reports, []ClientRemovedTrigger{ClientRemovedTriggerCheck}) || firstAgain.listener.closeCount(missed) != 1 {
			t.Fatalf("a removal sent while no process read the channel was heard of by %v, want the first check", reports)
		}

		// a route to a process that is gone (the third), beside a live one
		failedBefore := clientRemovedTestCount(clientRemovedSendFailedCounter)
		send(map[server.Id][]string{stale: {channels[2], channels[1]}}, stale)
		if !closedByNotice(secondAgain, stale) {
			t.Fatalf("a route beside a gone process's: heard %v", secondAgain.listener.reported(stale))
		}
		if failed := clientRemovedTestCount(clientRemovedSendFailedCounter) - failedBefore; failed != 0 {
			t.Fatalf("a route to a gone process counted %v failed sends", failed)
		}
		if count := broker.Subscribers(channels[2]); count != 0 {
			t.Fatalf("the gone process's channel has %d subscribers", count)
		}
	})
}
