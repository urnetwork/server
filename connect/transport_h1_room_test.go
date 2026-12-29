package connect

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestClientRoomIsLittleUnsentAndOneStepOfTheWriter(t *testing.T) {
	const unsentByteCount = 32 * 1024
	const sendBuffer = 1024 * 1024
	for _, c := range []struct {
		name string
		use  connectH1SocketUse
		want bool
	}{
		{"an empty socket", connectH1SocketUse{0, 0, sendBuffer}, true},
		{"nearly all on its way to the client", connectH1SocketUse{0, sendBuffer - connectH1WriteStepByteCount, sendBuffer}, true},
		{"less than a step left", connectH1SocketUse{0, sendBuffer - connectH1WriteStepByteCount + 1, sendBuffer}, false},
		{"a full socket", connectH1SocketUse{0, sendBuffer, sendBuffer}, false},
		{"just under half the limit unsent", connectH1SocketUse{unsentByteCount/2 - 1, unsentByteCount, sendBuffer}, true},
		{"half the limit unsent", connectH1SocketUse{unsentByteCount / 2, unsentByteCount, sendBuffer}, false},
	} {
		if got := c.use.hasRoom(unsentByteCount); got != c.want {
			t.Errorf("%s: room %t, want %t", c.name, got, c.want)
		}
	}
}

// What the writer writes in one step takes at most half of what it wants free of
// the send buffer, which leaves the rest to the system's overhead.
func TestClientWriterStepsFitTheirRoom(t *testing.T) {
	settings := DefaultConnectHandlerSettings()
	for name, byteCount := range map[string]ByteCount{
		"batch":            ByteCount(connectH1WriteBatchDrainByteCount + settings.FramerSettings.MaxMessageLen),
		"speed test chunk": speedTestProbeByteCount,
	} {
		if connectH1WriteStepByteCount < 2*byteCount {
			t.Errorf("a %s of %d bytes needs more than half of the %d a step wants free", name, byteCount, connectH1WriteStepByteCount)
		}
	}
}

// A connection that isn't over the system's own TCP socket always has room, and
// so has one without a limit.
func TestClientRoomWithoutASocketOrALimit(t *testing.T) {
	pipe, other := net.Pipe()
	defer pipe.Close()
	defer other.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for name, room := range map[string]connectH1Room{
		"a pipe":               newConnectH1Room(pipe, 32*1024),
		"a pipe below a front": newConnectH1Room(&frontTrackedConn{Conn: pipe}, 32*1024),
		"no connection":        newConnectH1Room(nil, 32*1024),
		"no limit":             newConnectH1Room(conn, 0),
		"an empty socket":      newConnectH1Room(&frontTrackedConn{Conn: conn}, 32*1024),
	} {
		if !room.Wait(context.Background(), time.Second) {
			t.Errorf("%s: no room", name)
		}
	}
}
