// A synthetic Redis node for tests of key-event subscribers
// (server.SubscribeKeyEventsWithClient and its users). Its sockets are
// in-memory pipes behind the real go-redis client, handshake and parser. It
// acknowledges each PSUBSCRIBE at once, pattern by pattern, answers PING, and
// Publish writes a pmessage to every live subscription socket, in order. A
// write waits for the client's reader, as a socket buffer would fill, up to
// the node's write timeout; a write that times out did not reach the socket,
// as a node would drop a subscriber past its output buffer. Waits use the
// runtime clock, so the node runs inside testing/synctest bubbles.
//
// Safe for concurrent use.
package rediskeyeventtest

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// One subscription socket. Writes are serialized so a PING reply and a
// published message never interleave.
type socket struct {
	conn         net.Conn
	writeTimeout time.Duration
	writeLock    sync.Mutex
	subscribed   bool
	closed       bool
}

func (self *socket) write(reply string) error {
	self.writeLock.Lock()
	defer self.writeLock.Unlock()
	if err := self.conn.SetWriteDeadline(time.Now().Add(self.writeTimeout)); err != nil {
		return err
	}
	_, err := io.WriteString(self.conn, reply)
	return err
}

// The node's sockets and the count of subscriptions it acknowledged.
type Node struct {
	writeTimeout  time.Duration
	stateLock     sync.Mutex
	closed        bool
	sockets       []*socket
	subscriptions int
	workers       sync.WaitGroup
}

// A node whose writes wait up to writeTimeout for the client's reader.
func NewNode(writeTimeout time.Duration) *Node {
	return &Node{writeTimeout: writeTimeout}
}

// A standalone client of the node, with finite socket timeouts.
func (self *Node) Client() *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:            "192.0.2.1:6379",
		Protocol:        2,
		DisableIdentity: true,
		MaxRetries:      -1,
		DialerRetries:   1,
		Dialer:          self.dial,
		ReadTimeout:     time.Second,
		WriteTimeout:    time.Second,
	})
}

func (self *Node) dial(context.Context, string, string) (net.Conn, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return nil, net.ErrClosed
	}
	peer, client := net.Pipe()
	s := &socket{conn: peer, writeTimeout: self.writeTimeout}
	self.sockets = append(self.sockets, s)
	self.workers.Add(1)
	go func() {
		defer self.workers.Done()
		defer func() {
			self.stateLock.Lock()
			s.closed = true
			self.stateLock.Unlock()
			peer.Close()
		}()
		reader := bufio.NewReader(peer)
		for {
			args, err := readCommand(reader)
			if err != nil {
				return
			}
			switch strings.ToLower(args[0]) {
			case "hello":
				err = s.write("*0\r\n")
			case "psubscribe":
				for i, pattern := range args[1:] {
					if err = s.write(fmt.Sprintf("*3\r\n$10\r\npsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(pattern), pattern, i+1)); err != nil {
						break
					}
				}
				if err == nil {
					self.stateLock.Lock()
					s.subscribed = true
					self.subscriptions += 1
					self.stateLock.Unlock()
				}
			case "ping":
				err = s.write("*2\r\n$4\r\npong\r\n$0\r\n\r\n")
			default:
				err = s.write("+OK\r\n")
			}
			if err != nil {
				return
			}
		}
	}()
	return client, nil
}

// The subscriptions the node acknowledged so far, over every socket.
func (self *Node) Subscriptions() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.subscriptions
}

// Writes one key event to every live subscription socket, and returns how
// many it reached. A socket its client closed is skipped.
func (self *Node) Publish(pattern string, channel string, payload string) int {
	sockets := []*socket{}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, s := range self.sockets {
			if s.subscribed && !s.closed {
				sockets = append(sockets, s)
			}
		}
	}()
	message := fmt.Sprintf("*4\r\n$8\r\npmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(pattern), pattern, len(channel), channel, len(payload), payload)
	reached := 0
	for _, s := range sockets {
		if s.write(message) == nil {
			reached += 1
		}
	}
	return reached
}

// Closes every socket and joins their readers.
func (self *Node) Close() {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.closed = true
		for _, s := range self.sockets {
			s.conn.Close()
		}
	}()
	self.workers.Wait()
}

// One RESP command array of bulk strings.
func readCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, "*") {
		return nil, io.ErrUnexpectedEOF
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil || n < 1 || 64 < n {
		return nil, io.ErrUnexpectedEOF
	}
	args := make([]string, n)
	for i := range args {
		head, err := r.ReadString('\n')
		if err != nil || !strings.HasPrefix(head, "$") {
			return nil, io.ErrUnexpectedEOF
		}
		length, err := strconv.Atoi(strings.TrimSpace(head[1:]))
		if err != nil || length < 0 || 16*1024 < length {
			return nil, io.ErrUnexpectedEOF
		}
		buf := make([]byte, length+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:length])
	}
	return args, nil
}
