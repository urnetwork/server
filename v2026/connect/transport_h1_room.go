package connect

import (
	"context"
	"net"
	"syscall"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// What one step of the h1 writer may take of the send buffer: twice the largest
// ready batch, which is connectH1WriteBatchDrainByteCount and one message of the
// largest size, or a speed test's chunk. The buffer counts whole pages and the
// system's own records, and the batch grows by its websocket and tls headers.
const connectH1WriteStepByteCount = ByteCount(64 * 1024)

// The room in the socket of a client's h1 connection.
//
// connect.TcpSocketRoom takes the system's answer, whether the socket is
// writable. Linux calls it so only while a third of the send buffer is free,
// and the buffer also holds what is on its way to the client. So on a path that
// needs the whole buffer each round trip, a writer that waits for that answer
// never uses the last third, and the client gets that much less.
//
// This one looks for itself first. There is room while little is unsent, at the
// same point as in the system's answer, and the buffer takes one more step of
// the writer, so a write still doesn't start on a full socket. Without room, or
// when the system doesn't tell, TcpSocketRoom has the question and the wait. Its
// question also marks the socket as full, which the wakeup needs, and the
// growth of a buffer that the system sizes.
type connectH1SocketRoom struct {
	system *connect.TcpSocketRoom
	raw    syscall.RawConn
	// the answer to the last question, and the question as raw takes it, kept
	// so that asking allocates nothing
	found bool
	ask   func(fd uintptr)
}

// The room in the socket below conn, the connection as the upgrade took it over.
// Always room without an unsentByteCount, and for a connection that is not over
// the system's own TCP socket.
func newConnectH1Room(conn net.Conn, unsentByteCount ByteCount) connectH1Room {
	system := connect.TcpSocketBufferSettings{UnsentByteCount: unsentByteCount}.Room(conn)
	tcpConn := connectH1TcpConn(conn)
	if system == nil || tcpConn == nil {
		return system
	}
	raw, err := tcpConn.SyscallConn()
	if err != nil {
		return system
	}
	room := &connectH1SocketRoom{system: system, raw: raw}
	room.ask = func(fd uintptr) {
		use, ok := readConnectH1SocketUse(fd)
		room.found = ok && use.hasRoom(unsentByteCount)
	}
	return room
}

// True at once while the socket has room, or as soon as it has. False when ctx
// ends first, or when there was no room for maxWait.
func (self *connectH1SocketRoom) Wait(ctx context.Context, maxWait time.Duration) bool {
	if err := self.raw.Control(self.ask); err == nil && self.found {
		return true
	}
	return self.system.Wait(ctx, maxWait)
}

// The TCP socket below what the front puts on a connection, or nil.
func connectH1TcpConn(conn net.Conn) *net.TCPConn {
	for {
		switch above := conn.(type) {
		case *net.TCPConn:
			return above
		case interface{ NetConn() net.Conn }:
			conn = above.NetConn()
		default:
			return nil
		}
	}
}

// What a socket holds of what was written to it, in bytes.
type connectH1SocketUse struct {
	// not sent yet
	unsent ByteCount
	// unsent and unacknowledged together, as the send buffer counts them, and
	// the size of that buffer
	queued     ByteCount
	sendBuffer ByteCount
}

// Little is unsent below half the limit, where Linux calls a socket writable
// too. An ordinary batch then fits below the limit. A write of a larger one
// waits at the limit, as it does after the system's answer.
func (self connectH1SocketUse) hasRoom(unsentByteCount ByteCount) bool {
	return 2*self.unsent < unsentByteCount && self.queued+connectH1WriteStepByteCount <= self.sendBuffer
}
