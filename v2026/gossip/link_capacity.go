package gossip

// How many links one replica holds before its connection manager closes any.
//
// Every member and every extender keeps one link to the operator, and redials
// about a second after it loses it. So closing a link that works frees
// nothing: the same peer is back at once, for a handshake on both sides, and a
// replica whose watermarks are under what its peers want closes and accepts
// the same links in a loop. The watermarks therefore are no estimate of how
// many peers there are. They are what the process can carry, taken from its
// own memory limit, and they follow that limit without a setting of their own.
//
// What links may hold is bounded first, and the number of links follows from
// it. The receive windows of all links together take at most half of the
// process's memory limit. The other half is for everything else: the links
// themselves, the directory and the collector.

import (
	"math"
	"runtime/debug"

	connectgossip "github.com/urnetwork/connect/v2026/gossip"
)

type LinkCapacitySettings struct {
	// The receive windows set aside for one link, in bytes: the high watermark
	// is the windows of the whole process divided by it. yamux reserves the 256
	// KiB opening window of every stream, whether or not it carries anything,
	// and a link keeps two topic streams open, one each way: 512 KiB. The
	// default is twice that, for the short streams of links that arrive
	// together and for windows that grow. A window may grow only while less
	// than half of the windows are reserved, so growth never takes the room
	// that opening windows need. Must be positive.
	LinkWindowByteCount int64
	// The share of the process's memory limit that the receive windows of all
	// links together may reserve, over 0 and at most a half.
	WindowMemoryShare float64
	// The connections the replica accepts, as a multiple of the high
	// watermark: over 1, so links that arrive together are accepted before the
	// next trim, and little over it, so its memory follows the watermark.
	ConnShare float64
	// The low watermark's share of the high one, over 0 and under 1. A replica
	// over its high watermark closes the links above its low one, so a share
	// near 1 costs few of the working links.
	LowWaterShare float64
}

// A new instance on every call.
func DefaultLinkCapacitySettings() *LinkCapacitySettings {
	return &LinkCapacitySettings{
		LinkWindowByteCount: 1024 * 1024,
		WindowMemoryShare:   0.5,
		ConnShare:           1.25,
		LowWaterShare:       0.875,
	}
}

// What one replica holds: the watermarks its connection manager trims at, and
// the resource manager's limits for that many links.
type linkCapacity struct {
	lowWater       int
	highWater      int
	resourceLimits *connectgossip.NodeResourceLimits
}

// The capacity of a process under `memoryLimit` bytes.
func newLinkCapacity(settings *LinkCapacitySettings, memoryLimit int64) *linkCapacity {
	windowByteCount := int64(float64(memoryLimit) * settings.WindowMemoryShare)
	// 16 links are what connect's limits take as the smallest node, and a
	// connection manager with a watermark of zero never trims
	highWater := max(int(windowByteCount/settings.LinkWindowByteCount), 16)
	resourceLimits := connectgossip.DefaultNodeResourceLimits(highWater)
	resourceLimits.MemoryByteCount = windowByteCount
	resourceLimits.ConnCount = int(float64(highWater) * settings.ConnShare)
	return &linkCapacity{
		lowWater:       int(float64(highWater) * settings.LowWaterShare),
		highWater:      highWater,
		resourceLimits: resourceLimits,
	}
}

// The soft memory limit in effect, in bytes: the gossip service's own
// (ApplyRuntimeSettings) or the one its environment names. A process that runs
// without a limit is sized as the gossip service is by default. An operator
// with every service in one process has one limit for all of them, so a limit
// set there is not gossip's alone, and the windows of the links may take half
// of what the services share.
func processMemoryLimit() int64 {
	// a negative limit reads the limit without changing it
	memoryLimit := debug.SetMemoryLimit(-1)
	if memoryLimit <= 0 || memoryLimit == math.MaxInt64 {
		return DefaultRuntimeSettings().MemoryLimit
	}
	return memoryLimit
}
