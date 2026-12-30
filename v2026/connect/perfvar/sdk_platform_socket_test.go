package perfvar

import (
	"context"
	"io"
	"net"
	"testing"

	"github.com/urnetwork/server/v2026/connect/perfvardevice"
)

// The platform's H1 connections as TCP sockets of the system. The platform leaves little
// unsent in a connection, and it is the system's socket that tells how much is
// (ConnectHandlerSettings.H1UnsentByteCount). The emulated stack does not say, so over it
// alone all that comes for a client would wait in the connection, with a page's answers
// behind it.
type platformSocketListener struct {
	net.Listener
	t       testing.TB
	ctx     context.Context
	sockets *sdkDeviceSockets
}

func (self *platformSocketListener) Accept() (net.Conn, error) {
	for {
		client, err := self.Listener.Accept()
		if err != nil {
			return nil, err
		}
		// A client that has given up by now has no address any more.
		local, remote := client.LocalAddr(), client.RemoteAddr()
		if local == nil || remote == nil {
			client.Close()
			continue
		}
		socket, platformSocket, err := newSdkDeviceDialSockets(self.ctx)
		if err != nil {
			client.Close()
			if self.ctx.Err() == nil {
				self.t.Errorf("no sockets for a client of the platform: %v", err)
			}
			continue
		}
		sent := self.sockets.sent(local.String(), remote.String())
		if sent == nil {
			client.Close()
			socket.Close()
			platformSocket.Close()
			self.t.Errorf("the network did not see the platform take the connection of %s", remote)
			continue
		}
		go self.carry(client, socket, sent)
		return &platformSocketConn{Conn: platformSocket, local: local, remote: remote}, nil
	}
}

// Carries one connection, until either end closes it.
func (self *platformSocketListener) carry(client net.Conn, socket net.Conn, sent *sdkDeviceSocketSent) {
	ctx, cancel := context.WithCancel(self.ctx)
	defer cancel()
	context.AfterFunc(ctx, func() {
		socket.Close()
		client.Close()
	})
	go func() {
		defer cancel()
		carrySdkDeviceDial(ctx, client, socket, sent)
	}()
	_, _ = io.CopyBuffer(struct{ io.Writer }{socket}, struct{ io.Reader }{client}, make([]byte, perfvardevice.DialBufferByteCount))
}

// The platform's end, with the addresses that the client's connection has in the network.
type platformSocketConn struct {
	net.Conn
	local  net.Addr
	remote net.Addr
}

func (self *platformSocketConn) NetConn() net.Conn {
	return self.Conn
}

func (self *platformSocketConn) LocalAddr() net.Addr {
	return self.local
}

func (self *platformSocketConn) RemoteAddr() net.Addr {
	return self.remote
}
