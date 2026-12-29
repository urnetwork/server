package nginx

// A device gives an attempt up after a few seconds and starts another. When
// the front comes to a ClientHello late, as after a restart that brought every
// device back at once, the client that sent it may have closed already, and a
// key exchange and a signature for it only keep the clients that still wait
// waiting longer. The TCP config therefore looks at the socket once it has the
// ClientHello, before any of that work (newTlsConfigs), and ends a handshake
// whose client has closed.
//
// No client that could complete its handshake is ended. A client's last flight
// answers the server's first in every version, resumed or not, so a client
// that closed its sending side before the server's first flight can't send it.

import (
	"errors"
	"net"
	"syscall"
)

// The text of ErrTlsClientClosed, which connect's error log reads to label
// the failure (frontTlsHandshakeReason).
const TlsClientClosedMessage = "lbalt: the client closed before the front came to its ClientHello"

// Ends the handshake of a client that has closed.
var ErrTlsClientClosed = errors.New(TlsClientClosedMessage)

// Whether conn's peer has closed its sending side, or reset the connection,
// and everything it sent before that is read: a non-blocking MSG_PEEK finds
// the end of the stream or the reset. It takes nothing from the socket. A peer
// whose close has not arrived counts as there, and so does any connection with
// bytes left to read, without a socket, or whose socket answers anything else.
// conn may wrap its socket with NetConn, as crypto/tls does.
func tlsClientClosed(conn net.Conn) bool {
	for {
		if syscallConn, ok := conn.(syscall.Conn); ok {
			rawConn, err := syscallConn.SyscallConn()
			if err != nil {
				return false
			}
			closed := false
			var peekBuffer [1]byte
			// an error, as of a read deadline that has passed, is left to the
			// handshake's own reads
			rawConn.Read(func(fd uintptr) bool {
				n, _, peekErr := syscall.Recvfrom(int(fd), peekBuffer[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
				if peekErr == nil {
					closed = n == 0
				} else {
					// any other error says nothing about the client
					closed = peekErr == syscall.ECONNRESET
				}
				// never wait for readiness: one non-blocking look decides
				return true
			})
			return closed
		}
		wrapper, ok := conn.(interface{ NetConn() net.Conn })
		if !ok {
			return false
		}
		conn = wrapper.NetConn()
	}
}
