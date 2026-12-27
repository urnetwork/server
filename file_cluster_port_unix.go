//go:build linux || darwin

package server

import (
	"fmt"
	"io"
	"net/netip"
	"syscall"
)

// A TCP port of the machine that this process has bound and does not listen on.
type heldLoopbackPort struct {
	socket int
}

// Lets the port go.
func (self *heldLoopbackPort) Close() error {
	return syscall.Close(self.socket)
}

// Binds address, a loopback ip and port, without listening: a dial of it is refused, and the system gives the port to
// nobody else. syscall.EADDRINUSE says that somebody listens or connects from there.
func holdLoopbackPort(address string) (io.Closer, error) {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return nil, err
	}
	if !addrPort.Addr().Is4() || !addrPort.Addr().IsLoopback() {
		return nil, fmt.Errorf("%s is no loopback IPv4 address", address)
	}
	// no child process may inherit the socket and hold the port past Close
	syscall.ForkLock.RLock()
	socket, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(socket)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, err
	}
	// ended connections of the lost host may keep the port for a minute yet (TIME_WAIT), which bars no new owner
	err = syscall.SetsockoptInt(socket, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	if err == nil {
		err = syscall.Bind(socket, &syscall.SockaddrInet4{Port: int(addrPort.Port()), Addr: addrPort.Addr().As4()})
	}
	if err != nil {
		syscall.Close(socket)
		return nil, err
	}
	return &heldLoopbackPort{socket: socket}, nil
}
