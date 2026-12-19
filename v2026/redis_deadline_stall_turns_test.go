package server

// The deadline-bound pools (deadline, late-reply and authentication) after
// the network between a process and a Redis node stalls.
//
// Root cause of the 2026-12-13 regression, removed by reverting the
// 2026-12-12 change fix/redis-deadline-pools-ride-stall-1212. That change:
//   - kept a connection whose reply came after its read's deadline, and the
//     connection's pool turn, for up to five seconds while it read the reply
//     off;
//   - had callers wait for a turn until their own deadlines;
//   - kept an idle floor of two connections per node, redialed as soon as
//     one closed.
//
// A LAN stall delays the replies in flight well past its end, because TCP
// resends a lost segment on an exponential backoff, while a connection dialed
// after the stall answers at once. So every turn of a node's pool stayed
// pinned to an old connection for seconds, and each caller of that node
// failed at its deadline: a skipped revocation check or lease recheck on a
// fail-open path. When the window ended, the old connections closed together,
// and the floor and the waiting callers redialed at once in every process.
// On 12-13 those bursts overflowed a Redis host's listen queues, and pool
// timeouts rose from 1.6k to 160k an hour.
//
// These pools close a connection whose command met a timeout, which frees
// its turn for the next caller to redial on demand, and they keep no idle
// floor.
//
// Every socket is a net.Pipe inside a synctest bubble, reached only through
// the pool's dialer, and replies come at exact virtual times. No test reaches
// a deployment.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
)

// A synthetic Redis node. GET answers value-<key>. After stall, every
// command that arrives on a connection dialed before it is answered
// stallDelay later, as a reply that waits out TCP's resend backoff; a
// connection dialed after it answers at once. While hold is on, the node
// holds every reply until release.
type stallTurnPeer struct {
	stateLock  sync.Mutex
	stop       chan struct{}
	workers    sync.WaitGroup
	conns      []net.Conn
	closing    bool
	gate       chan struct{}
	generation int
	stallDelay time.Duration
	dials      atomic.Int64
	hellos     atomic.Int64
	gets       atomic.Int64
}

func newStallTurnPeer(t *testing.T) *stallTurnPeer {
	t.Helper()
	peer := &stallTurnPeer{stop: make(chan struct{})}
	t.Cleanup(peer.close)
	return peer
}

func (self *stallTurnPeer) close() {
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

func (self *stallTurnPeer) hold() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.gate = make(chan struct{})
}

func (self *stallTurnPeer) release() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.gate != nil {
		close(self.gate)
		self.gate = nil
	}
}

// From now on the connections dialed before answer each command that much
// later.
func (self *stallTurnPeer) stall(delay time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.generation += 1
	self.stallDelay = delay
}

// The delay of a reply to a command that arrived now on a connection dialed
// in generation.
func (self *stallTurnPeer) replyDelay(generation int) time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if generation < self.generation {
		return self.stallDelay
	}
	return 0
}

// Waits out the hold, if any, and d. False when the node closed.
func (self *stallTurnPeer) wait(d time.Duration) bool {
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

// Each connection reads commands as they come and answers them in order.
func (self *stallTurnPeer) dial(context.Context, string, string) (net.Conn, error) {
	self.stateLock.Lock()
	if self.closing {
		self.stateLock.Unlock()
		return nil, net.ErrClosed
	}
	self.dials.Add(1)
	generation := self.generation
	node, client := net.Pipe()
	self.conns = append(self.conns, node, client)
	self.workers.Add(2)
	self.stateLock.Unlock()
	type answer struct {
		reply string
		delay time.Duration
	}
	answers := make(chan answer, 64)
	go func() {
		defer self.workers.Done()
		defer close(answers)
		r := bufio.NewReader(node)
		for {
			args, err := stallTurnPeerReadCommand(r)
			if err != nil {
				return
			}
			a := answer{reply: "+OK\r\n", delay: self.replyDelay(generation)}
			switch strings.ToLower(args[0]) {
			case "hello":
				self.hellos.Add(1)
				a.reply = "*0\r\n"
			case "ping":
				a.reply = "+PONG\r\n"
			case "get":
				self.gets.Add(1)
				value := "value-" + args[1]
				a.reply = fmt.Sprintf("$%d\r\n%s\r\n", len(value), value)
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
			if !self.wait(a.delay) {
				return
			}
			if _, err := io.WriteString(node, a.reply); err != nil {
				return
			}
		}
	}()
	return client, nil
}

func stallTurnPeerReadCommand(r *bufio.Reader) ([]string, error) {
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

// One deadline-bound pool under test: its policy, how a caller reaches it,
// and the budget of its callers.
type stallTurnPool struct {
	name   string
	policy func() *safeRedisClient
	// the pool the production entry point opens
	target **safeRedisClient
	budget time.Duration
	call   func(ctx context.Context, key string) (string, error)
}

func stallTurnPools() []stallTurnPool {
	return []stallTurnPool{
		{
			name: "deadline",
			policy: func() *safeRedisClient {
				return &safeRedisClient{disableCommandRetry: true, contextTimeoutEnabled: true}
			},
			target: &safeDeadlineClient,
			// connect's control limit and lease rechecks run on a fraction of
			// a second
			budget: 250 * time.Millisecond,
			call: func(ctx context.Context, key string) (value string, err error) {
				err = RedisWithDeadline(ctx, func(r RedisClient) error {
					value, err = r.Get(ctx, key).Result()
					return err
				})
				return
			},
		},
		{
			name:   "late-reply",
			policy: lateReplyTestPool,
			target: &safeLateReplyClient,
			budget: 250 * time.Millisecond,
			call: func(ctx context.Context, key string) (value string, err error) {
				err = RedisWithDeadline(ctx, func(r RedisClient) error {
					value, err = r.Get(ctx, key).Result()
					return err
				}, OptRedisKeepLateReplies())
				return
			},
		},
		{
			name: "auth",
			policy: func() *safeRedisClient {
				return &safeRedisClient{disableCommandRetry: true, contextTimeoutEnabled: true, authentication: true}
			},
			target: &safeAuthClient,
			// RedisAuth's own budget
			budget: 2 * time.Second,
			call: func(ctx context.Context, key string) (value string, err error) {
				err = RedisAuth(ctx, func(ctx context.Context, r RedisClient) error {
					value, err = r.Get(ctx, key).Result()
					return err
				})
				return
			},
		},
	}
}

// The production options of a deadline-bound standalone pool (open()), with
// synthetic transport only: the node's dialer, RESP2 and no credential.
func stallTurnOptions(t *testing.T, pool *safeRedisClient) *redis.Options {
	t.Helper()
	popVault := Vault.PushSimpleResource("redis.yml", []byte("cluster: false\nauthority: 127.0.0.1:1\npassword: synthetic\ndb: 0\n"))
	defer popVault()
	popConfig := Config.PushSimpleResource("redis.yml", []byte("min_connections: 4\nmax_connections: 16\n"))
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

// Has the production entry point of pool open client.
func installStallTurnClient(t *testing.T, pool stallTurnPool, client RedisClient) {
	t.Helper()
	original := *pool.target
	installed := pool.policy()
	installed.client = client
	*pool.target = installed
	t.Cleanup(func() {
		*pool.target = original
		client.Close()
	})
}

type stallTurnResult struct {
	value string
	err   error
}

// Starts one call per key, each in its own goroutine, within the pool's
// budget.
func startStallTurnCalls(pool stallTurnPool, keys []string) []chan stallTurnResult {
	results := []chan stallTurnResult{}
	for _, key := range keys {
		result := make(chan stallTurnResult, 1)
		results = append(results, result)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), pool.budget)
			defer cancel()
			value, err := pool.call(ctx, key)
			result <- stallTurnResult{value: value, err: err}
		}()
	}
	return results
}

func stallTurnKeys(prefix string, n int) []string {
	keys := []string{}
	for i := range n {
		keys = append(keys, fmt.Sprintf("%s-%d", prefix, i))
	}
	return keys
}

// Root cause, 2026-12-13: after a stall, the replies of the commands in
// flight come seconds late while a new connection answers at once. Each
// caller in flight fails at its deadline or the pool's socket timeout, and
// its connection closes, freeing its pool turn: the callers that come next
// redial on demand and are served. Before the revert the late connections
// kept every turn of the pool for the five-second drain window, the callers
// that came next failed at their deadlines as pool timeouts, and the closes at
// the window's end were redialed by the idle floor with no caller asking.
func TestRedisDeadlinePoolsFreeTheirTurnsAfterAStall(t *testing.T) {
	for _, pool := range stallTurnPools() {
		t.Run(pool.name, func(t *testing.T) {
			options := stallTurnOptions(t, pool.policy())
			turns := options.PoolSize
			synctest.Test(t, func(t *testing.T) {
				peer := newStallTurnPeer(t)
				options.Dialer = peer.dial
				client := redis.NewClient(options)
				installStallTurnClient(t, pool, client)

				// a connection per turn, each served
				peer.hold()
				warm := startStallTurnCalls(pool, stallTurnKeys("warm", turns))
				synctest.Wait()
				peer.release()
				for i, result := range warm {
					if r := <-result; r.err != nil {
						t.Fatalf("warm call %d: %v", i, r.err)
					}
				}
				synctest.Wait()
				warmDials := peer.dials.Load()

				// the stall: a reply on any of those connections now comes
				// after the five-second drain window
				peer.stall(6 * time.Second)
				inFlight := startStallTurnCalls(pool, stallTurnKeys("in-flight", turns))
				for i, result := range inFlight {
					if r := <-result; r.err == nil {
						t.Fatalf("in-flight call %d was served across the stall: %q", i, r.value)
					}
				}

				// the next callers find the turns free and redial, each on its
				// own connection while the node holds its replies, and are
				// served
				peer.hold()
				next := startStallTurnCalls(pool, stallTurnKeys("next", turns))
				synctest.Wait()
				peer.release()
				for i, result := range next {
					r := <-result
					if r.err != nil {
						t.Fatalf("call %d after the stall failed (late connections kept the pool's turns): %v", i, r.err)
					}
					if want := fmt.Sprintf("value-next-%d", i); r.value != want {
						t.Fatalf("call %d after the stall read %q, want %q", i, r.value, want)
					}
				}
				if timeouts := client.PoolStats().Timeouts; timeouts != 0 {
					t.Fatalf("pool timeouts=%d after the stall", timeouts)
				}

				// past the drain window: nothing redials with no caller
				time.Sleep(10 * time.Second)
				synctest.Wait()
				if dials, hellos := peer.dials.Load(), peer.hellos.Load(); warmDials != int64(turns) || dials != warmDials+int64(turns) || hellos != dials {
					t.Fatalf("dials=%d (warm %d) hellos=%d, want the %d warm connections and the %d the next callers asked for", dials, warmDials, hellos, turns, turns)
				}
			})
		})
	}
}

// A deadline-bound pool dials only for a caller: it keeps no idle floor, so
// a closed connection is not redialed until a caller needs one. Before the
// revert each pool kept two idle connections per node and redialed each one
// that closed at once, in every process.
func TestRedisDeadlinePoolsDialOnlyOnDemand(t *testing.T) {
	for _, pool := range stallTurnPools() {
		t.Run(pool.name, func(t *testing.T) {
			options := stallTurnOptions(t, pool.policy())
			synctest.Test(t, func(t *testing.T) {
				peer := newStallTurnPeer(t)
				options.Dialer = peer.dial
				client := redis.NewClient(options)
				installStallTurnClient(t, pool, client)
				synctest.Wait()
				if dials := peer.dials.Load(); dials != 0 {
					t.Fatalf("pool dialed %d connections before its first command", dials)
				}
				result := <-startStallTurnCalls(pool, []string{"first"})[0]
				if result.err != nil || result.value != "value-first" {
					t.Fatalf("first command: %q, %v", result.value, result.err)
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				if dials, idle := peer.dials.Load(), client.PoolStats().IdleConns; dials != 1 || idle != 1 {
					t.Fatalf("one command left %d dials and %d idle connections, want its own one", dials, idle)
				}
			})
		})
	}
}
