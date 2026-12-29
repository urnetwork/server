package connect

import (
	"context"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const connectH1RoomTestSendByteCount = 512 * 1024

// Writes to a client that reads nothing for as long as the room says so, and
// returns what the socket holds then.
func fillConnectH1Socket(t *testing.T, conn *net.TCPConn, room connectH1Room) connectH1SocketUse {
	t.Helper()
	message := make([]byte, 4096)
	for room.Wait(context.Background(), time.Nanosecond) {
		// a wait leaves its own deadline
		if err := conn.SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if n, err := conn.Write(message); err != nil || n != len(message) {
			t.Fatalf("a write with room wrote %d of %d bytes: %v", n, len(message), err)
		}
	}
	return requireConnectH1SocketUse(t, conn)
}

func requireConnectH1SocketUse(t *testing.T, conn *net.TCPConn) (use connectH1SocketUse) {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	ok := false
	if err := raw.Control(func(fd uintptr) { use, ok = readConnectH1SocketUse(fd) }); err != nil || !ok {
		t.Fatalf("the system doesn't tell what the socket holds: %v", err)
	}
	return use
}

// A writer that waits for room uses the send buffer up to one step of its own.
// The system's answer alone leaves the last third, and with it a third of the
// speed of a path that needs the whole buffer each round trip. The limit on
// unsent bytes is far above the buffer here, so that the buffer alone decides.
func TestClientRoomUsesTheWholeSendBuffer(t *testing.T) {
	accepted, _ := newClientWriterSocketPair(t)
	if err := accepted.SetWriteBuffer(connectH1RoomTestSendByteCount); err != nil {
		t.Fatal(err)
	}
	sendBuffer := requireConnectH1SocketUse(t, accepted).sendBuffer
	if sendBuffer < 6*connectH1WriteStepByteCount {
		t.Skipf("the system allows a send buffer of %d bytes, too small to tell", sendBuffer)
	}
	use := fillConnectH1Socket(t, accepted, newConnectH1Room(accepted, 64*connectH1RoomTestSendByteCount))
	if use.queued*4 < use.sendBuffer*3 {
		t.Errorf("the socket holds %d of %d bytes when the writer waits, want over three quarters", use.queued, use.sendBuffer)
	}
	if use.sendBuffer < use.queued {
		t.Errorf("the socket holds %d of %d bytes, so a write started on a full one", use.queued, use.sendBuffer)
	}
}

// The limit on unsent bytes ends the room long before the buffer is full, and
// the room comes back when the client reads on.
func TestClientRoomEndsAtTheUnsentLimit(t *testing.T) {
	const unsentByteCount = 32 * 1024
	accepted, client := newClientWriterSocketPair(t)
	if err := accepted.SetWriteBuffer(connectH1RoomTestSendByteCount); err != nil {
		t.Fatal(err)
	}
	room := newConnectH1Room(accepted, unsentByteCount)
	if use := fillConnectH1Socket(t, accepted, room); 2*use.unsent < unsentByteCount || unsentByteCount < use.unsent {
		t.Errorf("%d bytes are unsent when the writer waits, want at least half of %d and no more than it", use.unsent, unsentByteCount)
	}
	go func() {
		buffer := make([]byte, 64*1024)
		for {
			if _, err := client.Read(buffer); err != nil {
				return
			}
		}
	}()
	if !room.Wait(context.Background(), time.Minute) {
		t.Error("the room did not come back when the client read on")
	}
}

// A socket that doesn't tell never counts as room: the system's question and its
// wait take over, as before a connection that is closed.
func TestClientRoomLeavesAnUnknownSocketToTheSystem(t *testing.T) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if use, ok := readConnectH1SocketUse(uintptr(fd)); ok {
		t.Errorf("a socket that isn't TCP told %v", use)
	}
	accepted, _ := newClientWriterSocketPair(t)
	room := newConnectH1Room(accepted, 32*1024)
	accepted.Close()
	if room.Wait(context.Background(), time.Second) {
		t.Error("a closed connection has room")
	}
}
