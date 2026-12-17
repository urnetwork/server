package server

import (
	"context"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// A pooled Redis socket that takes a reply this process was late to read.
//
// go-redis closes a connection whose read met its deadline, and the next
// caller dials and handshakes a new one. The deadline pools and the
// authentication pool put each caller's deadline on the socket (100 ms for a
// session hint's revision read, 250 ms for a revocation check). When a
// connect process stalls in a garbage collection's mark assists, the replies
// in flight arrive on time but are read after their deadlines, and every
// connection with a command in flight closed together. The callers after the
// stall then dialed again in the same collection: on 2026-12-17 one edge-1
// connect process dialed 1.5-3.3k connections and timed out 0.2-1.1k pool
// waits within 15 s, in each collection with 7-12 CPU seconds of mark assists
// (AppRedisPoolTimeouts; the same minutes had hundreds of revocation checks
// accepted unchecked).
//
// A read that meets its deadline with nothing read reads once more, for at
// most redisLateReadGrace: a reply already in the socket, or one that
// arrives within the grace, is returned, so the command completes and its
// connection stays in the pool. A node that has not answered still fails the
// read, one grace later, and its connection closes as before. The read
// deadline go-redis set is put back after the extra read, so the rest of a
// reply meets the same deadline. The caller's own deadline still decides its
// result: RedisAuth and RedisWithDeadline return the context's error for a
// command that completed after it.
type redisLateReadConn struct {
	net.Conn
	// the read deadline last set on the socket, in Unix nanoseconds; 0 for
	// none
	readDeadline atomic.Int64
}

// How long a read that met its deadline waits for the reply. A reply already
// in the socket returns at once; the grace covers a reply to a command
// written just before its deadline (a round trip on the LAN is about 0.1 ms).
const redisLateReadGrace = 2 * time.Millisecond

// Each is a read that met its deadline and then found its bytes within the
// grace: on a command's connection, one go-redis closed and redialed before.
var redisLateRepliesTaken = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_redis_late_replies_taken_total",
	Help: "Redis socket reads that met their deadline with nothing read and then read their bytes within the late-read grace (2 ms): a reply this process was late to read, whose connection stays in the pool instead of closing for a redial",
})

func init() {
	prometheus.MustRegister(redisLateRepliesTaken)
}

func (self *redisLateReadConn) storeReadDeadline(deadline time.Time) {
	if deadline.IsZero() {
		self.readDeadline.Store(0)
	} else {
		self.readDeadline.Store(deadline.UnixNano())
	}
}

func (self *redisLateReadConn) SetDeadline(deadline time.Time) error {
	self.storeReadDeadline(deadline)
	return self.Conn.SetDeadline(deadline)
}

func (self *redisLateReadConn) SetReadDeadline(deadline time.Time) error {
	self.storeReadDeadline(deadline)
	return self.Conn.SetReadDeadline(deadline)
}

func (self *redisLateReadConn) Read(b []byte) (int, error) {
	n, err := self.Conn.Read(b)
	if n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		return n, err
	}
	deadlineNanos := self.readDeadline.Load()
	if deadlineNanos == 0 {
		return n, err
	}
	if self.Conn.SetReadDeadline(time.Now().Add(redisLateReadGrace)) != nil {
		return n, err
	}
	lateN, lateErr := self.Conn.Read(b)
	// the rest of the reply meets the deadline go-redis set. A socket that
	// cannot take it back is closed, and its next read fails.
	_ = self.Conn.SetReadDeadline(time.Unix(0, deadlineNanos))
	if lateN == 0 {
		return n, err
	}
	redisLateRepliesTaken.Inc()
	return lateN, lateErr
}

// The socket under the late reads.
func (self *redisLateReadConn) NetConn() net.Conn {
	return self.Conn
}

// A late-read socket go-redis can still check (connCheck).
type redisLateReadSyscallConn struct {
	redisLateReadConn
	syscallConn syscall.Conn
}

func (self *redisLateReadSyscallConn) SyscallConn() (syscall.RawConn, error) {
	return self.syscallConn.SyscallConn()
}

// Takes late replies on conn, keeping every interface go-redis asserts on it.
func newRedisLateReadConn(conn net.Conn) net.Conn {
	if syscallConn, ok := conn.(syscall.Conn); ok {
		return &redisLateReadSyscallConn{
			redisLateReadConn: redisLateReadConn{Conn: conn},
			syscallConn:       syscallConn,
		}
	}
	return &redisLateReadConn{Conn: conn}
}

// A pool's dial whose sockets take late replies.
func redisLateReadDialer(dial redisDialFunc) redisDialFunc {
	return func(ctx context.Context, network string, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil || conn == nil {
			return conn, err
		}
		return newRedisLateReadConn(conn), nil
	}
}

// The sockets of every pool: each counts its deadlines in the timer census
// and takes the replies this process was late to read.
func redisSocketDialer(dial redisDialFunc) redisDialFunc {
	return redisTimerCensusDialer(redisLateReadDialer(dial))
}
