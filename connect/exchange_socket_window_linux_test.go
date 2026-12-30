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

// The accepting end holds as much unsent as its setting says, and the system's
// amount without one.
func TestExchangeResidentHoldsUnsentWhatItsSettingSays(t *testing.T) {
	unsentLimitWith := func(byteCount ByteCount) (limit int) {
		withExchangeSocketPair(t, ExchangeOpTransport, func(settings *ExchangeSettings) {
			settings.AcceptUnsentSocketByteCount = byteCount
		}, func(_ *Resident, _, resident net.Conn) {
			raw, err := resident.(*net.TCPConn).SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			var optionErr error
			if err := raw.Control(func(fd uintptr) {
				limit, optionErr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT)
			}); err != nil || optionErr != nil {
				t.Fatal(err, optionErr)
			}
		})
		return limit
	}
	// Without a limit of its own a socket says 0, or -1 when it was accepted by a
	// multipath listener, as Go's are where the system has them.
	if got := unsentLimitWith(0); got != 0 && got != -1 {
		t.Errorf("the resident's socket holds %d bytes unsent, want the system's amount", got)
	}
	const byteCount = 24 * 1024
	if got := unsentLimitWith(byteCount); got != byteCount {
		t.Errorf("the resident's socket holds %d bytes unsent, want %d", got, byteCount)
	}
}

// The default settings hold as little for an edge that no longer reads. Only on
// Linux does a write wait at the limit on unsent bytes; elsewhere it fills the
// system's send buffer.
func TestDefaultExchangeConnectionToAStandingEdgeHoldsLittle(t *testing.T) {
	defaults := DefaultExchangeSettings()
	testExchangeConnectionToAStandingEdgeHoldsLittle(t, func(settings *ExchangeSettings) {
		settings.ToClientBufferSize = defaults.ToClientBufferSize
		settings.ToClientBufferByteCount = defaults.ToClientBufferByteCount
		settings.AcceptSendSocketByteCount = defaults.AcceptSendSocketByteCount
		settings.DialReceiveSocketByteCount = defaults.DialReceiveSocketByteCount
		settings.AcceptUnsentSocketByteCount = defaults.AcceptUnsentSocketByteCount
	})
}
