//go:build unix

package server

import (
	// "net"
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

func SoReusePort(network string, address string, rawConn syscall.RawConn) error {
	var setErr error
	err := rawConn.Control(func(fd uintptr) {
		setErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
	})
	return errors.Join(err, setErr)
}

// SetSocketReceiveBuffer sets the receive buffer of a socket that is not
// connected yet. Set later, the other end already sends for the size before.
func SetSocketReceiveBuffer(rawConn syscall.RawConn, byteCount int) error {
	var setErr error
	err := rawConn.Control(func(fd uintptr) {
		setErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, byteCount)
	})
	return errors.Join(err, setErr)
}
