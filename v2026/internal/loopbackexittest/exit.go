// Package loopbackexittest keeps the exit of a test's provider on this host.
//
// A consumer device sends its exits public destinations its test never asked
// for: connect probes public resolvers and sites through every exit
// (MultiClientSettings.ProviderProbe) and warms its DoH there
// (UpgradeMux.WarmDns). A LocalUserNat dials whatever it is sent from this
// host's sockets, so a test provider built with the default settings reaches
// the internet.
package loopbackexittest

import (
	"net"
	"net/netip"
	"syscall"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"
)

// Restrict makes a nat built from settings refuse every tcp and udp
// destination outside loopback, before its socket connects, and every icmp
// echo, before one opens. The nat keeps its native dialer, and no packet takes
// another path than before.
func Restrict(settings *connect.LocalUserNatSettings) {
	if settings.MemoryBudget != nil {
		// the nat would put it in place of the echo ledger below
		panic("loopbackexittest: the nat has a ledger of its own")
	}
	settings.TcpBufferSettings.DialControl = loopbackControl(settings.TcpBufferSettings.DialControl)
	settings.UdpBufferSettings.DialControl = loopbackControl(settings.UdpBufferSettings.DialControl)
	// an echo socket has no dialer to refuse it; a ledger without room admits
	// no echo flow
	settings.IcmpBufferSettings.MemoryBudget = connect.NewTransferMemoryBudget(1)
}

// Refuse logs a destination the exit does not serve and returns the error of
// its dial, that of a host which refuses the connection.
func Refuse(network string, address string) error {
	glog.Infof("[exit]refused %s %s\n", network, address)
	return &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
}

// The control of a dialer that connects only to loopback; next is the control
// the dialer had, nil for none.
func loopbackControl(
	next func(network string, address string, c syscall.RawConn) error,
) func(network string, address string, c syscall.RawConn) error {
	return func(network string, address string, c syscall.RawConn) error {
		if addrPort, err := netip.ParseAddrPort(address); err != nil || !addrPort.Addr().Unmap().IsLoopback() {
			return Refuse(network, address)
		}
		if next == nil {
			return nil
		}
		return next(network, address, c)
	}
}
