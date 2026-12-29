//go:build !unix

package perfvardevice

import (
	"errors"
	"net"
)

// This system gives no process the socket of another, so the device's process does not
// run here.
func SendSocket(connection net.Conn, socket *net.TCPConn) error { return errors.ErrUnsupported }

func ReceiveSocket(connection net.Conn) (net.Conn, error) { return nil, errors.ErrUnsupported }
