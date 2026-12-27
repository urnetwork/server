package connect

import (
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

// The resident never has a larger window than the edge's receive buffer, so the
// size was there before the connect. Set later, the resident would keep sending
// for the system's size, and the connection would crawl.
func TestExchangeResidentHasTheWindowOfTheEdgesReceiveBuffer(t *testing.T) {
	const byteCount = 16 * 1024
	windowOf := func(receiveByteCount ByteCount) (window uint32) {
		withExchangeSocketPair(t, ExchangeOpTransport, func(settings *ExchangeSettings) {
			settings.DialReceiveSocketByteCount = receiveByteCount
		}, func(_ *Resident, _, resident net.Conn) {
			raw, err := resident.(*net.TCPConn).SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			var info *unix.TCPInfo
			var infoErr error
			if err := raw.Control(func(fd uintptr) {
				info, infoErr = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
			}); err != nil || infoErr != nil {
				t.Fatal(err, infoErr)
			}
			window = info.Snd_wnd
		})
		return window
	}
	if window := windowOf(0); window <= 2*byteCount {
		t.Skipf("the system's own window is %d bytes, too small to tell", window)
	}
	if window := windowOf(byteCount); window == 0 || 2*byteCount < window {
		t.Errorf("the resident has a window of %d bytes to an edge whose buffer holds %d", window, 2*byteCount)
	}
}
