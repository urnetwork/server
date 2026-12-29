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
// Memory is what links use up first. A link is one descriptor, a handful of
// goroutines, and the state of its websocket, noise and yamux sessions and of
// its topic streams.

import (
	"math"
	"runtime/debug"

	connectgossip "github.com/urnetwork/connect/gossip"
)

type LinkCapacitySettings struct {
	// The process memory set aside for one link, in bytes: the high watermark
	// is the process's soft memory limit divided by it. The live heap and the
	// stacks of a link are about a third of the default; the rest is the
	// collector's headroom and everything else the process holds. Must be
	// positive.
	LinkMemoryByteCount int64
	// The stream windows the links may reserve together, in bytes per link of
	// the high watermark. yamux reserves the 256 KiB opening window of every
	// stream, whether or not it carries anything, and a link keeps two topic
	// streams open, one each way: 512 KiB. The default is twice that. A window
	// may grow only while less than half of the bound is reserved, so growth
	// never takes the room that opening windows need. Must be positive.
	LinkWindowByteCount int64
	// The high watermark of a process whose memory limit gives a lower one.
	// Non-positive sets no floor.
	MinHighWater int
	// The low watermark's share of the high one, over 0 and under 1. A replica
	// over its high watermark closes the links above its low one, so a share
	// near 1 costs few of the working links.
	LowWaterShare float64
}

// A new instance on every call.
func DefaultLinkCapacitySettings() *LinkCapacitySettings {
	return &LinkCapacitySettings{
		LinkMemoryByteCount: 512 * 1024,
		LinkWindowByteCount: 1024 * 1024,
		MinHighWater:        1024,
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
	highWater := max(int(memoryLimit/settings.LinkMemoryByteCount), settings.MinHighWater)
	// the counts scale with the high watermark; the windows are bounded here,
	// since connect's default sizes them for a node of a few links
	resourceLimits := connectgossip.DefaultNodeResourceLimits(highWater)
	resourceLimits.MemoryByteCount = int64(highWater) * settings.LinkWindowByteCount
	return &linkCapacity{
		lowWater:       int(float64(highWater) * settings.LowWaterShare),
		highWater:      highWater,
		resourceLimits: resourceLimits,
	}
}

// The soft memory limit in effect, in bytes: the gossip service's own
// (ApplyRuntimeSettings) or the one its environment names. A process that runs
// without a limit, such as an operator with every service in one process, is
// sized as the gossip service is by default.
func processMemoryLimit() int64 {
	// a negative limit reads the limit without changing it
	memoryLimit := debug.SetMemoryLimit(-1)
	if memoryLimit == math.MaxInt64 {
		return DefaultRuntimeSettings().MemoryLimit
	}
	return memoryLimit
}
