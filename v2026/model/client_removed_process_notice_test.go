package model

// A connect process's own removal channel (ClientRemovedProcessChannel), in
// the in-memory shard broker of client_removed_notice_test.go.

import (
	"context"
	"errors"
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
