package server

// The deadline-bound pools through a stall. A connect process can stall for
// seconds, as when a garbage collection's mark assists hold it, and every
// command it had in flight then meets its read deadline at once. Before
// 2026-12-12 go-redis closed each of those connections, so the callers after
// the stall redialed every one (~30 per node), more than the pools' turns,
// while the callers waiting for a turn failed at a fixed one-second pool
// timeout by the hundreds. Now a connection whose replies all came after
// their read's deadline reads them off before it serves anyone else, a caller
// waits for a pool turn until its own deadline, and each pool keeps an idle
// floor.
//
// A node that holds its replies and a process that stalls before it reads
// them look the same to the client: the read deadline passes before the reply
// is read. The tests hold the node's replies. Every socket is a net.Pipe
// inside a synctest bubble, so replies arrive at exact virtual times, and each
// test counts dials and the values each caller reads, not scheduling luck. No
// test reaches a deployment.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
)

// A synthetic Redis node reached only through its dialer. GET answers
// value-<key>. A key in lateKeys answers that much later; one in partKeys
// sends the first byte of its reply at once and the rest that much later.
// While the node holds its replies (hold), each waits for release.
type lateReplyPeer struct {
	stateLock sync.Mutex
	stop      chan struct{}
	workers   sync.WaitGroup
	conns     []net.Conn
	closing   bool
	gate      chan struct{}
	lateKeys  map[string]time.Duration
	partKeys  map[string]time.Duration
	dials     atomic.Int64
	hellos    atomic.Int64
	gets      atomic.Int64
}

func newLateReplyPeer(t *testing.T) *lateReplyPeer {
	t.Helper()
	peer := &lateReplyPeer{
		stop:     make(chan struct{}),
		lateKeys: map[string]time.Duration{},
		partKeys: map[string]time.Duration{},
	}
	t.Cleanup(peer.close)
	return peer
}

func (self *lateReplyPeer) close() {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closing {
			return
		}
		self.closing = true
		close(self.stop)
		for _, conn := range self.conns {
			conn.Close()
		}
	}()
	self.workers.Wait()
}

// Holds every reply the node has not sent until release.
func (self *lateReplyPeer) hold() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.gate = make(chan struct{})
}

func (self *lateReplyPeer) release() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.gate != nil {
		close(self.gate)
		self.gate = nil
	}
}

// Waits out the hold, if any, and d. False when the node closed.
func (self *lateReplyPeer) wait(d time.Duration) bool {
	self.stateLock.Lock()
	gate := self.gate
	self.stateLock.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-self.stop:
			return false
		}
	}
	if 0 < d {
		select {
		case <-time.After(d):
		case <-self.stop:
			return false
		}
	}
	return true
}

// Each connection reads commands as they come, as a socket buffers them, and
// answers them in order.
func (self *lateReplyPeer) dial(context.Context, string, string) (net.Conn, error) {
	self.stateLock.Lock()
	if self.closing {
		self.stateLock.Unlock()
		return nil, net.ErrClosed
	}
	self.dials.Add(1)
	node, client := net.Pipe()
	self.conns = append(self.conns, node, client)
	self.workers.Add(2)
	self.stateLock.Unlock()
	type answer struct {
		reply string
		late  time.Duration
		part  time.Duration
	}
	answers := make(chan answer, 64)
	go func() {
		defer self.workers.Done()
		defer close(answers)
		r := bufio.NewReader(node)
		for {
			args, err := lateReplyPeerReadCommand(r)
			if err != nil {
				return
			}
			a := answer{reply: "+OK\r\n"}
			switch strings.ToLower(args[0]) {
			case "hello":
				self.hellos.Add(1)
				a.reply = "*0\r\n"
			case "ping":
				a.reply = "+PONG\r\n"
			case "get":
				self.gets.Add(1)
				key := args[1]
				value := "value-" + key
				a.reply = fmt.Sprintf("$%d\r\n%s\r\n", len(value), value)
				a.late, a.part = self.lateKeys[key], self.partKeys[key]
			}
			select {
			case answers <- a:
			case <-self.stop:
				return
			}
		}
	}()
	go func() {
		defer self.workers.Done()
		defer node.Close()
		for a := range answers {
			if !self.wait(a.late) {
				return
			}
			reply := a.reply
			if 0 < a.part {
				if _, err := io.WriteString(node, reply[:1]); err != nil || !self.wait(a.part) {
					return
				}
				reply = reply[1:]
			}
			if _, err := io.WriteString(node, reply); err != nil {
				return
			}
		}
	}()
	return client, nil
}

func lateReplyPeerReadCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("not a command: %q %v", line, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil || n < 1 || 32 < n {
		return nil, fmt.Errorf("bad command length: %q", line)
	}
	args := make([]string, n)
	for i := range args {
		head, err := r.ReadString('\n')
		if err != nil || !strings.HasPrefix(head, "$") {
			return nil, fmt.Errorf("bad argument: %q %v", head, err)
		}
		length, err := strconv.Atoi(strings.TrimSpace(head[1:]))
		if err != nil || length < 0 || 16384 < length {
			return nil, fmt.Errorf("bad argument length: %q", head)
		}
		buf := make([]byte, length+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:length])
	}
	return args, nil
}

// The production options of a deadline-bound standalone pool, idle floor
// included, over the synthetic node.
func lateReplyTestOptions(t *testing.T, pool *safeRedisClient, maxConnections int) *redis.Options {
	t.Helper()
	popVault := Vault.PushSimpleResource("redis.yml", []byte("cluster: false\nauthority: 127.0.0.1:1\npassword: synthetic\ndb: 0\n"))
	defer popVault()
	popConfig := Config.PushSimpleResource("redis.yml", []byte(fmt.Sprintf("min_connections: 0\nmax_connections: %d\n", maxConnections)))
	defer popConfig()
	constructed, ok := pool.open().(*redis.Client)
	if !ok {
		t.Fatal("constructor did not make a standalone pool")
	}
	options := *constructed.Options()
	pool.close()
	// open() normalized the -1 retry sentinel to zero; a client rebuilt from
	// zero would restore go-redis' default retries
	options.MaxRetries = -1
	options.Protocol, options.DisableIdentity, options.Password = 2, true, ""
	options.Addr = deadlineTestRedisAddress
	return &options
}

// A pool with the deadline pool's policy.
func deadlineTestPool() *safeRedisClient {
	return &safeRedisClient{disableCommandRetry: true, contextTimeoutEnabled: true}
}

// A pool with the authentication pool's policy.
func authTestPool() *safeRedisClient {
	return &safeRedisClient{disableCommandRetry: true, contextTimeoutEnabled: true, authentication: true}
}

// One caller's outcome.
type lateReplyResult struct {
	values  []string
	err     error
	elapsed time.Duration
}

// A RedisWithDeadline call that GETs keys, pipelined when there are several,
// within budget.
func lateReplyDeadlineGet(ctx context.Context, budget time.Duration, keys []string, options ...any) lateReplyResult {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	start := time.Now()
	var values []string
	err := RedisWithDeadline(ctx, func(r RedisClient) error {
		var err error
		values, err = lateReplyGetKeys(ctx, r, keys)
		return err
	}, options...)
	return lateReplyResult{values: values, err: err, elapsed: time.Since(start)}
}

// A RedisAuth call that GETs key within the parent's budget and its own.
func lateReplyAuthGet(ctx context.Context, budget time.Duration, key string) lateReplyResult {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	start := time.Now()
	var values []string
	err := RedisAuth(ctx, func(ctx context.Context, r RedisClient) error {
		var err error
		values, err = lateReplyGetKeys(ctx, r, []string{key})
		return err
	})
	return lateReplyResult{values: values, err: err, elapsed: time.Since(start)}
}

func lateReplyGetKeys(ctx context.Context, r RedisClient, keys []string) ([]string, error) {
	if len(keys) == 1 {
		value, err := r.Get(ctx, keys[0]).Result()
		return []string{value}, err
	}
	cmds, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, key := range keys {
			pipe.Get(ctx, key)
		}
		return nil
	})
	values := []string{}
	for _, cmd := range cmds {
		values = append(values, cmd.(*redis.StringCmd).Val())
	}
	return values, err
}

// Whether a RedisAuth call ended at its deadline: the context's error, or the
// socket deadline's when that fired first at the same instant.
func lateReplyAuthDeadline(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded)
}

// Starts one call per key in its own goroutine.
func startLateReplyCalls(keys []string, call func(key string) lateReplyResult) []chan lateReplyResult {
	results := []chan lateReplyResult{}
	for _, key := range keys {
		result := make(chan lateReplyResult, 1)
		results = append(results, result)
		go func() {
			result <- call(key)
		}()
	}
	return results
}

func lateReplyKeys(prefix string, n int) []string {
	keys := []string{}
	for i := range n {
		keys = append(keys, fmt.Sprintf("%s-%d", prefix, i))
	}
	return keys
}

// Fills the pool with a connection per turn: as many calls as turns, each
// holding its connection until all are in flight.
func warmLateReplyPool(t *testing.T, peer *lateReplyPeer, turns int, call func(key string) lateReplyResult) {
	t.Helper()
	peer.hold()
	results := startLateReplyCalls(lateReplyKeys("warm", turns), call)
	synctest.Wait()
	peer.release()
	for i, result := range results {
		if r := <-result; r.err != nil {
			t.Fatalf("warm call %d: %v", i, r.err)
		}
	}
}

// Root cause, 2026-12-12: the deadline pool through a stall of its node's
// replies that outlasts the pool's one-second socket and turn timeouts but
// not its callers' three-second budgets. The callers in flight meet the
// socket timeout; their connections read the late replies off and serve the
// callers that waited for a turn, which wait until their own deadlines: no
// caller meets a pool timeout and no connection is redialed. Before, the
// late replies closed all eight connections, and each waiting caller either
// failed at the one-second pool timeout or redialed.
func TestRedisWithDeadlinePoolRidesOutStall(t *testing.T) {
	options := lateReplyTestOptions(t, deadlineTestPool(), 16)
	// go-redis dials the floor's connections ahead but handshakes each on its
	// first use; with the floor, which connections the warm calls handshake
	// would depend on scheduling (TestRedisDeadlinePoolsKeepAnIdleFloor)
	options.MinIdleConns = 0
	synctest.Test(t, func(t *testing.T) {
		peer := newLateReplyPeer(t)
		options.Dialer = peer.dial
		client := redis.NewClient(options)
		installDeadlineTestClient(t, client)
		const budget = 3 * time.Second
		const stall = 1500 * time.Millisecond
		turns := options.PoolSize
		call := func(key string) lateReplyResult {
			return lateReplyDeadlineGet(t.Context(), budget, []string{key})
		}
		warmLateReplyPool(t, peer, turns, call)
		if stats := client.PoolStats(); int(stats.TotalConns) != turns || int(stats.IdleConns) != turns {
			t.Fatalf("warm pool: conns=%d idle=%d, want %d of each", stats.TotalConns, stats.IdleConns, turns)
		}
		dials, timeouts := peer.dials.Load(), client.PoolStats().Timeouts

		peer.hold()
		inFlight := startLateReplyCalls(lateReplyKeys("in-flight", turns), call)
		synctest.Wait()
		waitingKeys := lateReplyKeys("waiting", 4)
		waiting := startLateReplyCalls(waitingKeys, call)
		synctest.Wait()
		time.Sleep(stall)
		peer.release()

		for i, result := range inFlight {
			r := <-result
			if errors.Is(r.err, redis.ErrPoolTimeout) {
				t.Fatalf("in-flight caller %d met a pool timeout", i)
			}
			// the pool's one-second socket timeout ends the read
			if r.err == nil || r.elapsed != options.ReadTimeout {
				t.Fatalf("in-flight caller %d: err=%v elapsed=%s, want the socket timeout at %s", i, r.err, r.elapsed, options.ReadTimeout)
			}
		}
		for i, result := range waiting {
			r := <-result
			if errors.Is(r.err, redis.ErrPoolTimeout) {
				t.Fatalf("waiting caller %d met a pool timeout after %s", i, r.elapsed)
			}
			if r.err != nil || len(r.values) != 1 || r.values[0] != "value-"+waitingKeys[i] || r.elapsed != stall {
				t.Fatalf("waiting caller %d: values=%v err=%v elapsed=%s, want its own value when the stall ends", i, r.values, r.err, r.elapsed)
			}
		}
		if newDials := peer.dials.Load() - dials; newDials != 0 {
			t.Fatalf("the stall cost %d redials", newDials)
		}
		if stats := client.PoolStats(); stats.Timeouts != timeouts || int(stats.TotalConns) != turns {
			t.Fatalf("pool after the stall: timeouts +%d conns=%d, want +0 and %d", stats.Timeouts-timeouts, stats.TotalConns, turns)
		}
	})
}

// The authentication pool through a stall longer than RedisAuth's two-second
// budget. The callers in flight fail at their deadlines; the callers that
// come after are served by the same connections once those have read the
// late replies off. Before, the late replies closed every connection and the
// next callers redialed each one.
func TestRedisAuthPoolRidesOutStall(t *testing.T) {
	options := lateReplyTestOptions(t, authTestPool(), 16)
	// see TestRedisWithDeadlinePoolRidesOutStall
	options.MinIdleConns = 0
	synctest.Test(t, func(t *testing.T) {
		peer := newLateReplyPeer(t)
		options.Dialer = peer.dial
		client := redis.NewClient(options)
		installAuthTestClient(t, client)
		const budget = 2 * time.Second
		const stall = 2500 * time.Millisecond
		turns := options.PoolSize
		call := func(key string) lateReplyResult {
			return lateReplyAuthGet(t.Context(), budget, key)
		}
		warmLateReplyPool(t, peer, turns, call)
		if stats := client.PoolStats(); int(stats.TotalConns) != turns || int(stats.IdleConns) != turns {
			t.Fatalf("warm pool: conns=%d idle=%d, want %d of each", stats.TotalConns, stats.IdleConns, turns)
		}
		dials, timeouts := peer.dials.Load(), client.PoolStats().Timeouts

		peer.hold()
		first := startLateReplyCalls(lateReplyKeys("first", turns), call)
		synctest.Wait()
		time.Sleep(budget + 100*time.Millisecond)
		afterKeys := lateReplyKeys("after", turns)
		after := startLateReplyCalls(afterKeys, call)
		synctest.Wait()
		time.Sleep(stall - budget - 100*time.Millisecond)
		peer.release()

		for i, result := range first {
			if r := <-result; !lateReplyAuthDeadline(r.err) || r.elapsed != budget {
				t.Fatalf("caller %d in the stall: err=%v elapsed=%s, want its deadline", i, r.err, r.elapsed)
			}
		}
		for i, result := range after {
			r := <-result
			if r.err != nil || len(r.values) != 1 || r.values[0] != "value-"+afterKeys[i] || r.elapsed != stall-budget-100*time.Millisecond {
				t.Fatalf("caller %d after the stall: values=%v err=%v elapsed=%s, want its own value when the stall ends", i, r.values, r.err, r.elapsed)
			}
		}
		if newDials := peer.dials.Load() - dials; newDials != 0 {
			t.Fatalf("the stall cost %d redials", newDials)
		}
		if stats := client.PoolStats(); stats.Timeouts != timeouts || int(stats.TotalConns) != turns {
			t.Fatalf("pool after the stall: timeouts +%d conns=%d, want +0 and %d", stats.Timeouts-timeouts, stats.TotalConns, turns)
		}
	})
}

// A pool of one connection, so that the next caller can only be served by
// the connection the late reply was owed on.
func oneConnectionOptions(options *redis.Options) *redis.Options {
	options.PoolSize, options.MaxIdleConns, options.MinIdleConns, options.MaxActiveConns = 1, 1, 0, 0
	return options
}

// A reply that comes after its caller's deadline is read off its connection
// and never delivered to the caller the connection serves next, who reads
// its own value. The next caller waits for the connection until the late
// reply has come; it is not redialed.
func TestRedisWithDeadlineLateReplyIsNeverAnotherCallersReply(t *testing.T) {
	options := oneConnectionOptions(lateReplyTestOptions(t, deadlineTestPool(), 16))
	synctest.Test(t, func(t *testing.T) {
		const late = 300 * time.Millisecond
		peer := newLateReplyPeer(t)
		peer.lateKeys["first"] = late
		options.Dialer = peer.dial
		installDeadlineTestClient(t, redis.NewClient(options))

		first := lateReplyDeadlineGet(t.Context(), 100*time.Millisecond, []string{"first"})
		if !errors.Is(first.err, context.DeadlineExceeded) || first.elapsed != 100*time.Millisecond {
			t.Fatalf("late caller: err=%v elapsed=%s, want its deadline", first.err, first.elapsed)
		}
		next := lateReplyDeadlineGet(t.Context(), time.Second, []string{"next"})
		if next.err != nil || len(next.values) != 1 || next.values[0] != "value-next" {
			t.Fatalf("next caller read %v (%v), want its own value", next.values, next.err)
		}
		if next.elapsed != late-first.elapsed {
			t.Fatalf("next caller served after %s, want when the late reply came, %s", next.elapsed, late-first.elapsed)
		}
		if dials, gets := peer.dials.Load(), peer.gets.Load(); dials != 1 || gets != 2 {
			t.Fatalf("dials=%d gets=%d, want the one connection and both GETs", dials, gets)
		}
	})
}

// The same for a pipeline, on go-redis's pipeline pool: every reply it is
// owed is read off, and the next pipeline reads its own values in order on
// the same connection. The pipeline pool takes no turn it cannot have at
// once, so the next pipeline comes after the late replies.
func TestRedisWithDeadlineLatePipelineRepliesAreNeverAnotherCallersReplies(t *testing.T) {
	options := oneConnectionOptions(lateReplyTestOptions(t, deadlineTestPool(), 16))
	options.PipelinePoolSize = 1
	synctest.Test(t, func(t *testing.T) {
		const late = 300 * time.Millisecond
		peer := newLateReplyPeer(t)
		peer.lateKeys["first-0"] = late
		options.Dialer = peer.dial
		installDeadlineTestClient(t, redis.NewClient(options))

		first := lateReplyDeadlineGet(t.Context(), 100*time.Millisecond, []string{"first-0", "first-1", "first-2"})
		if !errors.Is(first.err, context.DeadlineExceeded) {
			t.Fatalf("late pipeline: %v, want its deadline", first.err)
		}
		// the late replies come, and the drain puts the connection back
		time.Sleep(late - first.elapsed)
		synctest.Wait()
		nextKeys := []string{"next-0", "next-1"}
		next := lateReplyDeadlineGet(t.Context(), time.Second, nextKeys)
		if next.err != nil || len(next.values) != 2 || next.values[0] != "value-next-0" || next.values[1] != "value-next-1" {
			t.Fatalf("next pipeline read %v (%v), want its own values", next.values, next.err)
		}
		if dials, gets := peer.dials.Load(), peer.gets.Load(); dials != 1 || gets != 5 {
			t.Fatalf("dials=%d gets=%d, want the one connection and all five GETs", dials, gets)
		}
	})
}

// The production cluster client drains a node connection's late reply the
// same way.
func TestRedisWithDeadlineClusterLateReplyIsNeverAnotherCallersReply(t *testing.T) {
	clusterOptions := deadlineTestClusterPolicyOptions(t, deadlineTestPool())
	clusterOptions.PoolSize, clusterOptions.MaxIdleConns, clusterOptions.MinIdleConns, clusterOptions.MaxActiveConns = 1, 1, 0, 0
	synctest.Test(t, func(t *testing.T) {
		const late = 300 * time.Millisecond
		peer := newLateReplyPeer(t)
		peer.lateKeys["first"] = late
		clusterOptions.Dialer = peer.dial
		installDeadlineTestClient(t, redis.NewClusterClient(clusterOptions))

		first := lateReplyDeadlineGet(t.Context(), 100*time.Millisecond, []string{"first"})
		if !errors.Is(first.err, context.DeadlineExceeded) {
			t.Fatalf("late caller: %v, want its deadline", first.err)
		}
		next := lateReplyDeadlineGet(t.Context(), time.Second, []string{"next"})
		if next.err != nil || len(next.values) != 1 || next.values[0] != "value-next" {
			t.Fatalf("next caller read %v (%v), want its own value", next.values, next.err)
		}
		if dials, gets := peer.dials.Load(), peer.gets.Load(); dials != 1 || gets != 2 {
			t.Fatalf("dials=%d gets=%d, want the one node connection and both GETs", dials, gets)
		}
	})
}

// The production cluster client drains a node's late pipeline replies the
// same way, as the lease rechecks' pipelines need.
func TestRedisWithDeadlineClusterLatePipelineRepliesAreNeverAnotherCallersReplies(t *testing.T) {
	clusterOptions := deadlineTestClusterPolicyOptions(t, deadlineTestPool())
	clusterOptions.PoolSize, clusterOptions.MaxIdleConns, clusterOptions.MinIdleConns, clusterOptions.MaxActiveConns = 1, 1, 0, 0
	clusterOptions.PipelinePoolSize = 1
	synctest.Test(t, func(t *testing.T) {
		const late = 300 * time.Millisecond
		peer := newLateReplyPeer(t)
		peer.lateKeys["first-0"] = late
		clusterOptions.Dialer = peer.dial
		installDeadlineTestClient(t, redis.NewClusterClient(clusterOptions))

		first := lateReplyDeadlineGet(t.Context(), 100*time.Millisecond, []string{"first-0", "first-1", "first-2"})
		if !errors.Is(first.err, context.DeadlineExceeded) {
			t.Fatalf("late pipeline: %v, want its deadline", first.err)
		}
		// the late replies come, and the drain puts the connection back
		time.Sleep(late - first.elapsed)
		synctest.Wait()
		next := lateReplyDeadlineGet(t.Context(), time.Second, []string{"next-0", "next-1"})
		if next.err != nil || len(next.values) != 2 || next.values[0] != "value-next-0" || next.values[1] != "value-next-1" {
			t.Fatalf("next pipeline read %v (%v), want its own values", next.values, next.err)
		}
		if dials, gets := peer.dials.Load(), peer.gets.Load(); dials != 1 || gets != 5 {
			t.Fatalf("dials=%d gets=%d, want the one node connection and all five GETs", dials, gets)
		}
	})
}

// A reply that had begun to arrive when its read's deadline passed cannot be
// read off whole, so its connection closes and the next caller dials.
func TestRedisWithDeadlinePartlyArrivedReplyClosesItsConnection(t *testing.T) {
	options := oneConnectionOptions(lateReplyTestOptions(t, deadlineTestPool(), 16))
	synctest.Test(t, func(t *testing.T) {
		peer := newLateReplyPeer(t)
		peer.partKeys["first"] = 300 * time.Millisecond
		options.Dialer = peer.dial
		installDeadlineTestClient(t, redis.NewClient(options))

		first := lateReplyDeadlineGet(t.Context(), 100*time.Millisecond, []string{"first"})
		if !errors.Is(first.err, context.DeadlineExceeded) {
			t.Fatalf("late caller: %v, want its deadline", first.err)
		}
		next := lateReplyDeadlineGet(t.Context(), time.Second, []string{"next"})
		if next.err != nil || len(next.values) != 1 || next.values[0] != "value-next" || next.elapsed != 0 {
			t.Fatalf("next caller read %v (%v) after %s, want its own value at once", next.values, next.err, next.elapsed)
		}
		if dials := peer.dials.Load(); dials != 2 {
			t.Fatalf("dials=%d, want a new connection for the next caller", dials)
		}
	})
}

// A reply that never comes holds its connection, and the pool turn, for the
// drain window, after which the connection closes and the next caller dials.
func TestRedisWithDeadlineReplyThatNeverComesClosesAfterTheDrainWindow(t *testing.T) {
	options := oneConnectionOptions(lateReplyTestOptions(t, deadlineTestPool(), 16))
	synctest.Test(t, func(t *testing.T) {
		peer := newLateReplyPeer(t)
		peer.lateKeys["first"] = time.Hour
		options.Dialer = peer.dial
		installDeadlineTestClient(t, redis.NewClient(options))

		first := lateReplyDeadlineGet(t.Context(), 100*time.Millisecond, []string{"first"})
		if !errors.Is(first.err, context.DeadlineExceeded) {
			t.Fatalf("late caller: %v, want its deadline", first.err)
		}
		next := lateReplyDeadlineGet(t.Context(), 10*time.Second, []string{"next"})
		window := DefaultRedisDeadlinePoolSettings().LateReplyDrainTimeout
		if next.err != nil || len(next.values) != 1 || next.values[0] != "value-next" || next.elapsed != window {
			t.Fatalf("next caller read %v (%v) after %s, want its own value after the %s drain window", next.values, next.err, next.elapsed, window)
		}
		if dials := peer.dials.Load(); dials != 2 {
			t.Fatalf("dials=%d, want a new connection after the window", dials)
		}
	})
}

// The late-reply pool waits for a reply up to its one-second socket timeout;
// a reply later than that is read off too, and its connection kept.
func TestRedisWithDeadlineLateReplyPoolDrainsPastItsSocketTimeout(t *testing.T) {
	options := oneConnectionOptions(lateReplyTestOptions(t, lateReplyTestPool(), 16))
	synctest.Test(t, func(t *testing.T) {
		const late = 1500 * time.Millisecond
		peer := newLateReplyPeer(t)
		peer.lateKeys["first"] = late
		options.Dialer = peer.dial
		installLateReplyTestClient(t, redis.NewClient(options))

		first := lateReplyDeadlineGet(t.Context(), 100*time.Millisecond, []string{"first"}, OptRedisKeepLateReplies())
		if !errors.Is(first.err, context.DeadlineExceeded) || first.elapsed != options.ReadTimeout {
			t.Fatalf("late caller: err=%v elapsed=%s, want its deadline at the socket timeout", first.err, first.elapsed)
		}
		next := lateReplyDeadlineGet(t.Context(), time.Second, []string{"next"}, OptRedisKeepLateReplies())
		if next.err != nil || len(next.values) != 1 || next.values[0] != "value-next" || next.elapsed != late-first.elapsed {
			t.Fatalf("next caller read %v (%v) after %s, want its own value when the late reply came", next.values, next.err, next.elapsed)
		}
		if dials := peer.dials.Load(); dials != 1 {
			t.Fatalf("dials=%d, want the one connection", dials)
		}
	})
}

// The authentication pool reads a reply that comes after RedisAuth's
// deadline off its connection, and the next authentication reads its own
// value on it.
func TestRedisAuthLateReplyIsNeverAnotherCallersReply(t *testing.T) {
	options := oneConnectionOptions(lateReplyTestOptions(t, authTestPool(), 16))
	synctest.Test(t, func(t *testing.T) {
		const late = 300 * time.Millisecond
		peer := newLateReplyPeer(t)
		peer.lateKeys["first"] = late
		options.Dialer = peer.dial
		installAuthTestClient(t, redis.NewClient(options))

		first := lateReplyAuthGet(t.Context(), 100*time.Millisecond, "first")
		if !lateReplyAuthDeadline(first.err) || first.elapsed != 100*time.Millisecond {
			t.Fatalf("late authentication: err=%v elapsed=%s, want its deadline", first.err, first.elapsed)
		}
		next := lateReplyAuthGet(t.Context(), time.Second, "next")
		if next.err != nil || len(next.values) != 1 || next.values[0] != "value-next" || next.elapsed != late-first.elapsed {
			t.Fatalf("next authentication read %v (%v) after %s, want its own value when the late reply came", next.values, next.err, next.elapsed)
		}
		if dials, gets := peer.dials.Load(), peer.gets.Load(); dials != 1 || gets != 2 {
			t.Fatalf("dials=%d gets=%d, want the one connection and both GETs", dials, gets)
		}
	})
}

// A caller waits for a pool turn until its own deadline, past the pool's
// one-second turn timeout, and the wait its deadline ends counts as a pool
// timeout.
func TestRedisWithDeadlineWaitsForPoolTurnUntilItsDeadline(t *testing.T) {
	options := oneConnectionOptions(lateReplyTestOptions(t, deadlineTestPool(), 16))
	synctest.Test(t, func(t *testing.T) {
		peer := newLateReplyPeer(t)
		options.Dialer = peer.dial
		client := redis.NewClient(options)
		installDeadlineTestClient(t, client)
		held := client.Conn()
		defer held.Close()
		if err := held.Ping(t.Context()).Err(); err != nil {
			t.Fatal(err)
		}

		budget := options.PoolTimeout + 500*time.Millisecond
		waited := lateReplyDeadlineGet(t.Context(), budget, []string{"waiting"})
		if !errors.Is(waited.err, context.DeadlineExceeded) || waited.elapsed != budget {
			t.Fatalf("waiting caller: err=%v elapsed=%s, want its deadline at %s", waited.err, waited.elapsed, budget)
		}
		if timeouts := client.PoolStats().Timeouts; timeouts != 1 {
			t.Fatalf("pool timeouts=%d, want the one wait", timeouts)
		}
		if dials, gets := peer.dials.Load(), peer.gets.Load(); dials != 1 || gets != 0 {
			t.Fatalf("dials=%d gets=%d, want the held connection only", dials, gets)
		}
	})
}

// Each deadline-bound pool keeps two idle connections dialed per node once
// it has served a command, and dials none before: a pool whose commands a
// test's hook answers never dials.
func TestRedisDeadlinePoolsKeepAnIdleFloor(t *testing.T) {
	for _, pool := range []*safeRedisClient{deadlineTestPool(), lateReplyTestPool(), authTestPool()} {
		options := lateReplyTestOptions(t, pool, 16)
		synctest.Test(t, func(t *testing.T) {
			peer := newLateReplyPeer(t)
			options.Dialer = peer.dial
			client := redis.NewClient(options)
			defer client.Close()
			synctest.Wait()
			if dials := peer.dials.Load(); dials != 0 {
				t.Fatalf("pool (auth=%t late=%t) dialed %d connections before its first command", pool.authentication, pool.keepLateReplies, dials)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if value, err := client.Get(ctx, "floor").Result(); err != nil || value != "value-floor" {
				t.Fatalf("first command: %q, %v", value, err)
			}
			synctest.Wait()
			// the floor, and the first command's own connection
			if stats := client.PoolStats(); stats.IdleConns != 3 || peer.dials.Load() != 3 {
				t.Fatalf("pool (auth=%t late=%t) keeps %d idle connections from %d dials, want the floor of 2 and the first command's", pool.authentication, pool.keepLateReplies, stats.IdleConns, peer.dials.Load())
			}
		})
	}
}
