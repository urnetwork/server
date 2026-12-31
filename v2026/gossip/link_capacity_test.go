// The links a replica holds (link_capacity.go). No sockets and no clock: the
// connection manager is the real one, under the settings the operator node is
// built with, and its links are stubs.

package gossip

import (
	"context"
	"fmt"
	"math"
	"runtime/debug"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/net/connmgr"

	"github.com/urnetwork/connect/v2026"
	connectgossip "github.com/urnetwork/connect/v2026/gossip"
)

// One member's link, as far as the connection manager looks at it.
type testLink struct {
	network.Conn
	peerId     peer.ID
	closeCount int
	closed     func(link *testLink)
}

func (self *testLink) RemotePeer() peer.ID {
	return self.peerId
}

func (self *testLink) Stat() network.ConnStats {
	return network.ConnStats{
		Stats:      network.Stats{Direction: network.DirInbound},
		NumStreams: 2,
	}
}

func (self *testLink) CloseWithError(network.ConnErrorCode) error {
	self.closeCount += 1
	self.closed(self)
	return nil
}

// The operator node's settings in a process under `memoryLimit` bytes.
func testOperatorNodeSettings(memoryLimit int64) *connectgossip.NodeSettings {
	return newNodeSettings(
		&operatorConfig{},
		(*connect.ExtenderDirectory)(nil),
		nil,
		newLinkCapacity(DefaultLinkCapacitySettings(), memoryLimit),
	)
}

// Links `linkCount` members to a connection manager with the node's
// watermarks, every link past its grace period, and returns how many one trim
// closes.
func trimmedLinkCount(t *testing.T, settings *connectgossip.NodeSettings, linkCount int) int {
	t.Helper()
	connManager, err := connmgr.NewConnManager(
		settings.ConnManagerLowWater,
		settings.ConnManagerHighWater,
		connmgr.WithGracePeriod(0),
		// the trim below is the only one
		connmgr.WithSilencePeriod(24*time.Hour),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer connManager.Close()
	notifiee := connManager.Notifee()
	links := []*testLink{}
	for i := range linkCount {
		link := &testLink{
			peerId: peer.ID(fmt.Sprintf("member-%d", i)),
			closed: func(link *testLink) {
				notifiee.Disconnected(nil, link)
			},
		}
		links = append(links, link)
		notifiee.Connected(nil, link)
	}
	connManager.TrimOpenConns(context.Background())
	closeCount := 0
	for _, link := range links {
		closeCount += link.closeCount
	}
	return closeCount
}

// A replica closes no link that its memory carries. A link it closes is
// redialed at once, so watermarks under what the process can carry make a loop
// of closes and handshakes out of links that work.
func TestGossipOperatorKeepsTheLinksItsMemoryCarries(t *testing.T) {
	settings := testOperatorNodeSettings(DefaultRuntimeSettings().MemoryLimit)
	const linkCount = 3500
	if closeCount := trimmedLinkCount(t, settings, linkCount); closeCount != 0 {
		t.Fatalf("the replica closed %d of %d working links (watermarks %d/%d)",
			closeCount, linkCount, settings.ConnManagerLowWater, settings.ConnManagerHighWater)
	}
}

// Over its high watermark a replica still trims, so its memory stays bounded,
// and it keeps seven of eight links rather than half of them.
func TestGossipOperatorTrimsOnlyTheExcess(t *testing.T) {
	settings := testOperatorNodeSettings(DefaultRuntimeSettings().MemoryLimit)
	linkCount := settings.ConnManagerHighWater + 100
	closeCount := trimmedLinkCount(t, settings, linkCount)
	if want := linkCount - settings.ConnManagerLowWater; closeCount != want {
		t.Fatalf("the replica closed %d of %d links, want %d", closeCount, linkCount, want)
	}
	if most := settings.ConnManagerHighWater/8 + 100; most < closeCount {
		t.Fatalf("the replica closed %d of %d links, want at most %d", closeCount, linkCount, most)
	}
}

// The watermarks follow the process's memory limit.
func TestGossipLinkCapacityFollowsTheMemoryLimit(t *testing.T) {
	const mib = int64(1024 * 1024)
	settings := DefaultLinkCapacitySettings()
	for _, c := range []struct {
		memoryLimit int64
		lowWater    int
		highWater   int
	}{
		{memoryLimit: 1 * mib, lowWater: 14, highWater: 16},
		{memoryLimit: 512 * mib, lowWater: 224, highWater: 256},
		{memoryLimit: 2 * 1024 * mib, lowWater: 896, highWater: 1024},
		{memoryLimit: 4 * 1024 * mib, lowWater: 1792, highWater: 2048},
		{memoryLimit: 8 * 1024 * mib, lowWater: 3584, highWater: 4096},
		{memoryLimit: 16 * 1024 * mib, lowWater: 7168, highWater: 8192},
	} {
		capacity := newLinkCapacity(settings, c.memoryLimit)
		if capacity.lowWater != c.lowWater || capacity.highWater != c.highWater {
			t.Errorf("%d bytes: watermarks %d/%d, want %d/%d",
				c.memoryLimit, capacity.lowWater, capacity.highWater, c.lowWater, c.highWater)
		}
	}
}

// Whatever the limit, the windows of all links take at most half of the
// process's memory, and the replica accepts at most a quarter more connections
// than it keeps.
func TestGossipLinkCapacityLeavesHalfOfTheMemory(t *testing.T) {
	const mib = int64(1024 * 1024)
	for _, memoryLimit := range []int64{
		64 * mib, 512 * mib, 1000 * mib, 1024 * mib, 2 * 1024 * mib, 3*1024*mib + 12345, 4 * 1024 * mib,
		8 * 1024 * mib, 10 * 1024 * mib, 64 * 1024 * mib,
	} {
		settings := testOperatorNodeSettings(memoryLimit)
		highWater := settings.ConnManagerHighWater
		limits := settings.ResourceLimits
		if memoryLimit/2 < limits.MemoryByteCount {
			t.Errorf("%d bytes: the windows may take %d, over half", memoryLimit, limits.MemoryByteCount)
		}
		if highWater+highWater/4 < limits.ConnCount {
			t.Errorf("%d bytes: %d connections for %d links", memoryLimit, limits.ConnCount, highWater)
		}
		if limits.ConnCount <= highWater {
			t.Errorf("%d bytes: %d connections leave no room over %d links", memoryLimit, limits.ConnCount, highWater)
		}
	}
}

// The resource manager lets a full replica hold every link's two topic
// streams, with half of the windows left, so no link up to the high watermark
// is refused a stream.
func TestGossipLinkCapacityHoldsEveryLinksStreams(t *testing.T) {
	const topicStreamCount = 2
	// what yamux reserves for a stream when it opens
	const openingWindowByteCount = int64(256 * 1024)
	for _, memoryLimit := range []int64{1 << 27, 1 << 31, 1 << 32, 1 << 33, 1 << 34} {
		settings := testOperatorNodeSettings(memoryLimit)
		highWater := settings.ConnManagerHighWater
		limits := settings.ResourceLimits
		if limits.InboundStreamCount <= highWater || limits.OutboundStreamCount <= highWater {
			t.Errorf("%d bytes: %d/%d streams for %d links",
				memoryLimit, limits.InboundStreamCount, limits.OutboundStreamCount, highWater)
		}
		openingByteCount := int64(highWater) * topicStreamCount * openingWindowByteCount
		if limits.MemoryByteCount < 2*openingByteCount {
			t.Errorf("%d bytes: %d window bytes, want at least twice the %d of the opening windows",
				memoryLimit, limits.MemoryByteCount, openingByteCount)
		}
	}
}

// The limit in effect sizes the replica; a process without one is sized as the
// gossip service is by default.
func TestGossipProcessMemoryLimit(t *testing.T) {
	keepRuntimeSettings(t)
	debug.SetMemoryLimit(3 << 30)
	if memoryLimit := processMemoryLimit(); memoryLimit != 3<<30 {
		t.Errorf("memory limit = %d, want the %d in effect", memoryLimit, int64(3<<30))
	}
	for _, none := range []int64{math.MaxInt64, 0} {
		debug.SetMemoryLimit(none)
		if memoryLimit := processMemoryLimit(); memoryLimit != DefaultRuntimeSettings().MemoryLimit {
			t.Errorf("memory limit with %d in effect = %d, want %d", none, memoryLimit, DefaultRuntimeSettings().MemoryLimit)
		}
	}
}
