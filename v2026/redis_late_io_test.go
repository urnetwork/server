//go:build linux || darwin

package server

// A connect process that stalls (a garbage collection's mark assists) is late
// for the Redis commands it has in flight. Their replies arrive on time, but
// the process reads them after their deadlines, or comes to write a command
// after its deadline passed. go-redis closed the connection in both cases,
// though neither left anything wrong on it, and the next caller dialed and
// handshook a new one inside the same collection. On 2026-12-17 one edge-1
// connect process dialed 1.5-3.3k connections and timed out 0.2-1.1k pool
// waits within 15 s, in each collection with 7-12 CPU seconds of mark assists
// (AppRedisPoolTimeouts, with hundreds of revocation checks accepted
// unchecked in the same minutes).
//
// The pools now keep such a connection: a read that meets its deadline takes
// a reply already in the socket (redis_late_read.go), and a command whose
// deadline passed before its write is not sent (third_party/go-redis
// ErrDeadlineBeforeWrite). The caller still gets its deadline's error. A node
// that does not answer still costs the connection, as before.
//
// Each test runs a pool's production options (open()) over the production
// socket wrappers (redisSocketDialer) to a synthetic Redis node on a loopback
// listener of the test's own. The stall is a hook under the wrappers that
// holds one read or one checkout until the caller's context has ended, with
// explicit barriers for the reply's arrival, so the ordering is forced and
// no sleep decides it. No test reaches a deployment.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
)

// A synthetic Redis node on a loopback listener. GET answers value-<key>,
// at once unless the node is silent, when it never answers a GET.
type lateIoPeer struct {
	listener net.Listener
	accepted atomic.Int64
	gets     atomic.Int64
	silent   atomic.Bool
	// one signal for each GET reply written
	replied chan struct{}
	stop    chan struct{}

	stateLock sync.Mutex
	conns     []net.Conn
	workers   sync.WaitGroup
}

func newLateIoPeer(t *testing.T) *lateIoPeer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	peer := &lateIoPeer{listener: listener, replied: make(chan struct{}, 64), stop: make(chan struct{})}
	peer.workers.Add(1)
	go peer.accept()
	t.Cleanup(peer.close)
	return peer
}

func (self *lateIoPeer) accept() {
	defer self.workers.Done()
	for {
		conn, err := self.listener.Accept()
		if err != nil {
			return
		}
		self.stateLock.Lock()
		self.conns = append(self.conns, conn)
		self.workers.Add(1)
		self.stateLock.Unlock()
		self.accepted.Add(1)
		go self.serve(conn)
	}
}

func (self *lateIoPeer) serve(conn net.Conn) {
	defer self.workers.Done()
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		args, err := stallTurnPeerReadCommand(r)
		if err != nil {
			return
		}
		reply := "+OK\r\n"
		get := false
		switch strings.ToLower(args[0]) {
		case "hello":
			reply = "*0\r\n"
		case "get":
			self.gets.Add(1)
			if self.silent.Load() {
				<-self.stop
				return
			}
			value := "value-" + args[1]
			reply = fmt.Sprintf("$%d\r\n%s\r\n", len(value), value)
			get = true
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
		if get {
			self.replied <- struct{}{}
		}
	}
}

func (self *lateIoPeer) close() {
	close(self.stop)
	self.listener.Close()
	self.stateLock.Lock()
	for _, conn := range self.conns {
		conn.Close()
	}
	self.stateLock.Unlock()
	self.workers.Wait()
}

// The socket under the pool's wrappers. A stall armed on it models a process
// that was late, once:
//   - a read stall holds the next read until the reply is in the socket and
//     the caller's context has ended, then reads under the deadline go-redis
//     set, which has passed;
//   - a checkout stall holds the next checkout's socket check (go-redis clears
//     the deadlines first) until the caller's context has ended, so the
//     command comes to its write after its deadline.
type lateIoStallConn struct {
	*net.TCPConn
	peer         *lateIoPeer
	readDeadline time.Time
	readStall    atomic.Pointer[context.Context]
	checkStall   atomic.Pointer[context.Context]
}

func (self *lateIoStallConn) SetReadDeadline(deadline time.Time) error {
	self.readDeadline = deadline
	return self.TCPConn.SetReadDeadline(deadline)
}

func (self *lateIoStallConn) SetDeadline(deadline time.Time) error {
	if ctx := self.checkStall.Swap(nil); ctx != nil && deadline.IsZero() {
		<-(*ctx).Done()
	}
	self.readDeadline = deadline
	return self.TCPConn.SetDeadline(deadline)
}

func (self *lateIoStallConn) Read(b []byte) (int, error) {
	if ctx := self.readStall.Swap(nil); ctx != nil {
		// the node wrote the reply
		<-self.peer.replied
		// and it is in this socket
		if err := self.TCPConn.SetReadDeadline(time.Time{}); err != nil {
			return 0, err
		}
		if err := lateIoWaitReadable(self.TCPConn); err != nil {
			return 0, err
		}
		// the caller's deadline has passed
		<-(*ctx).Done()
		if !time.Now().After(self.readDeadline) {
			return 0, fmt.Errorf("the read deadline %s is not the caller's, which has passed", self.readDeadline)
		}
		if err := self.TCPConn.SetReadDeadline(self.readDeadline); err != nil {
			return 0, err
		}
	}
	return self.TCPConn.Read(b)
}

// Waits until conn holds a byte to read, without reading it.
func lateIoWaitReadable(conn *net.TCPConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var peekErr error
	err = raw.Read(func(fd uintptr) bool {
		var b [1]byte
		n, _, err := syscall.Recvfrom(int(fd), b[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
		if err == syscall.EAGAIN || err == syscall.EWOULDBLOCK {
			return false
		}
		if n <= 0 {
			peekErr = fmt.Errorf("peek: %d %v", n, err)
		}
		return true
	})
	if err != nil {
		return err
	}
	return peekErr
}

// Dials the peer for a pool, keeping each socket so a test can arm a stall.
type lateIoDialer struct {
	peer      *lateIoPeer
	stateLock sync.Mutex
	conns     []*lateIoStallConn
}

func (self *lateIoDialer) dial(ctx context.Context, network string, addr string) (net.Conn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", self.peer.listener.Addr().String())
	if err != nil {
		return nil, err
	}
	stallConn := &lateIoStallConn{TCPConn: conn.(*net.TCPConn), peer: self.peer}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.conns = append(self.conns, stallConn)
	return stallConn, nil
}

func (self *lateIoDialer) only(t *testing.T) *lateIoStallConn {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.conns) != 1 {
		t.Fatalf("%d sockets dialed, want 1", len(self.conns))
	}
	return self.conns[0]
}

// The deadline-bound pools whose sockets take their callers' deadlines.
func lateIoPools() []stallTurnPool {
	pools := []stallTurnPool{}
	for _, pool := range stallTurnPools() {
		if pool.name == "deadline" || pool.name == "auth" {
			pools = append(pools, pool)
		}
	}
	return pools
}

// Opens pool's production entry point over the production socket wrappers
// to peer, and warms one connection.
func installLateIoPool(t *testing.T, pool stallTurnPool, peer *lateIoPeer) (*redis.Client, *lateIoDialer) {
	t.Helper()
	dialer := &lateIoDialer{peer: peer}
	options := stallTurnOptions(t, pool.policy())
	options.Dialer = redisSocketDialer(dialer.dial)
	client := redis.NewClient(options)
	installStallTurnClient(t, pool, client)

	lateIoCall(t, pool, "warm", time.Second)
	if accepted := peer.accepted.Load(); accepted != 1 {
		t.Fatalf("%s: %d connections after the first call, want 1", pool.name, accepted)
	}
	return client, dialer
}

// One call that Redis answers; the reply is value-key.
func lateIoCall(t *testing.T, pool stallTurnPool, key string, budget time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	value, err := pool.call(ctx, key)
	if err != nil || value != "value-"+key {
		t.Fatalf("%s: %s: %q, %v", pool.name, key, value, err)
	}
}

// A reply that arrived on time, read after the caller's deadline, keeps its
// connection: the next call uses it, with no dial.
func TestRedisReplyReadAfterItsDeadlineKeepsItsConnection(t *testing.T) {
	for _, pool := range lateIoPools() {
		peer := newLateIoPeer(t)
		client, dialer := installLateIoPool(t, pool, peer)

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		dialer.only(t).readStall.Store(&ctx)
		_, err := pool.call(ctx, "late")
		cancel()
		// the caller's deadline still decides its result
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: the late call returned %v, want its deadline's error", pool.name, err)
		}

		lateIoCall(t, pool, "after", time.Second)
		if accepted := peer.accepted.Load(); accepted != 1 {
			t.Fatalf("%s: %d connections, want 1: the late reply's connection was closed and the next call dialed", pool.name, accepted)
		}
		if stats := client.PoolStats(); stats.Misses != 1 || stats.TotalConns != 1 {
			t.Fatalf("%s: pool misses %d, connections %d, want 1 and 1", pool.name, stats.Misses, stats.TotalConns)
		}
	}
}

// A command whose deadline passed before its write is not sent, and keeps
// its connection: the node never sees it, and the next call uses the
// connection, with no dial.
func TestRedisCommandPastItsDeadlineBeforeItsWriteKeepsItsConnection(t *testing.T) {
	for _, pool := range lateIoPools() {
		peer := newLateIoPeer(t)
		client, dialer := installLateIoPool(t, pool, peer)

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		dialer.only(t).checkStall.Store(&ctx)
		_, err := pool.call(ctx, "unsent")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: the late call returned %v, want its deadline's error", pool.name, err)
		}

		lateIoCall(t, pool, "after", time.Second)
		if accepted := peer.accepted.Load(); accepted != 1 {
			t.Fatalf("%s: %d connections, want 1: the unsent command's connection was closed and the next call dialed", pool.name, accepted)
		}
		// warm and after; the late command was never written
		if gets := peer.gets.Load(); gets != 2 {
			t.Fatalf("%s: the node read %d GETs, want 2", pool.name, gets)
		}
		if stats := client.PoolStats(); stats.Misses != 1 || stats.TotalConns != 1 {
			t.Fatalf("%s: pool misses %d, connections %d, want 1 and 1", pool.name, stats.Misses, stats.TotalConns)
		}
	}
}

// A node that does not answer still costs the connection at the caller's
// deadline, as before: the next call dials.
func TestRedisNodeThatDoesNotAnswerStillCostsItsConnection(t *testing.T) {
	for _, pool := range lateIoPools() {
		peer := newLateIoPeer(t)
		installLateIoPool(t, pool, peer)

		peer.silent.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		_, err := pool.call(ctx, "unanswered")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: the unanswered call returned %v, want its deadline's error", pool.name, err)
		}
		peer.silent.Store(false)

		lateIoCall(t, pool, "after", time.Second)
		if accepted := peer.accepted.Load(); accepted != 2 {
			t.Fatalf("%s: %d connections, want 2: the unanswered connection must close", pool.name, accepted)
		}
	}
}

// The late read itself, on a loopback socket: a read whose deadline has passed
// returns the bytes already received, and the deadline is put back, so a read
// with nothing more to read still fails as a timeout.
func TestRedisLateReadTakesBytesAlreadyReceived(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
		close(accepted)
	}()
	raw, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	server, ok := <-accepted
	if !ok {
		t.Fatal("no connection accepted")
	}
	defer server.Close()

	conn := newRedisLateReadConn(raw)
	if _, ok := conn.(syscall.Conn); !ok {
		t.Fatalf("the late-read socket %T hides syscall.Conn from go-redis's socket check", conn)
	}
	if _, err := io.WriteString(server, ":1\r\n"); err != nil {
		t.Fatal(err)
	}
	if err := lateIoWaitReadable(raw.(*net.TCPConn)); err != nil {
		t.Fatal(err)
	}
	passed := time.Unix(1, 0)
	if err := conn.SetReadDeadline(passed); err != nil {
		t.Fatal(err)
	}
	before := redisLateRepliesTakenCount()
	buf := make([]byte, 16)
	n, err := conn.Read(buf)
	if err != nil || string(buf[:n]) != ":1\r\n" {
		t.Fatalf("a read past its deadline returned %q, %v, want the reply already received", buf[:n], err)
	}
	if taken := redisLateRepliesTakenCount() - before; taken != 1 {
		t.Fatalf("%v late replies counted, want 1", taken)
	}
	// nothing more to read: the put back deadline fails the read
	if n, err := conn.Read(buf); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a read with nothing to read returned %d, %v, want a timeout", n, err)
	}
}

func redisLateRepliesTakenCount() float64 {
	return testutil.ToFloat64(redisLateRepliesTaken)
}

// Every pool's production socket takes late replies: open() dials through
// redisSocketDialer, so each pooled socket is the late-read wrapper under the
// timer census. The tests above build their pools on redisSocketDialer
// directly; this one reads the socket the production options dial, so an
// open() that dials through the census alone (as before 2026-12-17), where a
// reply read after its deadline closes its connection, fails here.
func TestRedisPoolSocketsTakeLateReplies(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		production := redisConnCheckProductionOptions(t)
		if production.Dialer == nil {
			t.Fatal("the production options have no dialer")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := production.Dialer(ctx, "tcp", production.Addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		census, ok := conn.(*redisTimerCensusSyscallConn)
		if !ok {
			t.Fatalf("the pool's socket is %T, not the census's", conn)
		}
		if _, ok := census.Conn.(*redisLateReadSyscallConn); !ok {
			t.Fatalf("under the census the pool's socket is %T, not one that takes late replies", census.Conn)
		}
	})
}
