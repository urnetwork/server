package server

import (
	"github.com/urnetwork/connect/v2026"
)

// The free-list allowance of the message pools of a server process that runs
// no packet path of its own: the api, the taskworker, gossip and mcp. Connect
// (16 GiB, server/connect) and proxy (8 GiB, cli/proxy) size theirs from their
// own budgets by the same split.
//
// The library's default is 2 MiB, which keeps 256 full-MTU buffers. The
// taskworkers took 65,000 buffers a second at that default and allocated 1,050
// to 1,480 new ones a second (2% of their takes, measured 2026-12-21): every
// buffer returned to a full free list went to the collector. 256 MiB is a
// ceiling, not a reservation: a free list grows only when a buffer comes back
// while the list is below the ceiling, so a process that never holds more
// buffers at once than the default keeps retains what it did.
const ServiceMessagePoolByteCount connect.ByteCount = 256 * 1024 * 1024

// Gives the process's message pools one free-list allowance of totalByteCount:
// a third to the packet classes and the rest to the large-object classes, the
// split of the pools' initial allowance. ResizeMessagePools' one-argument form
// gives its byte count to the packet classes and again to each large-object
// class. Buffers held by their owners are untouched. A service command calls
// this once at start, before it serves.
func ResizeServiceMessagePools(totalByteCount connect.ByteCount) {
	packetByteCount := totalByteCount / 3
	connect.ResizeMessagePools(packetByteCount, totalByteCount-packetByteCount)
}
