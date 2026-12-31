//go:build windows

package server

import (
	"errors"
	"syscall"
)

// SoReusePort is a no-op on Windows. Windows SO_REUSEADDR does not provide
// Unix SO_REUSEPORT semantics and can permit unrelated processes to bind the
// same address, so substituting it would weaken listener ownership. A single
// server instance still binds normally; overlapping listener handoff remains
// a Unix-only deployment feature.
func SoReusePort(_ string, _ string, _ syscall.RawConn) error {
	return nil
}

// SetSocketReceiveBuffer sets the receive buffer of a socket that is not
// connected yet. Set later, the other end already sends for the size before.
func SetSocketReceiveBuffer(rawConn syscall.RawConn, byteCount int) error {
	var setErr error
	err := rawConn.Control(func(fd uintptr) {
		setErr = syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, byteCount)
	})
	return errors.Join(err, setErr)
}
