// Pins the actual configuration reader and Redis pool selection beneath HTTP
// admission. The wire peer holds a real GET reply; it never inspects context.
package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// How long a wait in these tests may last before it fails instead of
// hanging. Their time is a synctest bubble's, so a stuck wait fails within
// moments, not at the test binary's timeout.
const httpBudgetRedisWaitTimeout = time.Minute

// Uses native go-redis sockets through net.Pipe, as the server's Redis deadline
// fixtures do. Only dial transport is replaced; command deadlines are real.
// GET answers values by the proxy id its key names, or nil. The first GET for
// heldProxyId waits for release, then sends lateReply, or closes its
// connection when there is none. Each connection keeps, in order, the GETs it
// read and what became of the late reply.
type httpBudgetRedisPeer struct {
	heldProxyId server.Id
	lateReply   string
	values      map[server.Id]string

	entered     chan struct{}
	release     chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
	workers     sync.WaitGroup

	stateLock sync.Mutex
	closed    bool
	// the node's end of each connection, and what each did
	nodes  []net.Conn
	events [][]string
}

func newHttpBudgetRedisPeer(heldProxyId server.Id, lateReply string, values map[server.Id]string) *httpBudgetRedisPeer {
	return &httpBudgetRedisPeer{
		heldProxyId: heldProxyId,
		lateReply:   lateReply,
		values:      values,
		entered:     make(chan struct{}),
		release:     make(chan struct{}),
	}
}

// Supplies the synthetic peer before either production pool opens a socket.
func (self *httpBudgetRedisPeer) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) {
		self.stateLock.Lock()
		if self.closed {
			self.stateLock.Unlock()
			return nil, net.ErrClosed
		}
		client, node := net.Pipe()
		index := len(self.nodes)
		self.nodes = append(self.nodes, node)
		self.events = append(self.events, nil)
		self.workers.Add(1)
		self.stateLock.Unlock()
		go func() {
			defer self.workers.Done()
			defer node.Close()
			reader := bufio.NewReader(node)
			for {
				args, err := httpBudgetRedisCommand(reader)
				if err != nil {
					return
				}
				reply := "+OK\r\n"
				switch strings.ToLower(args[0]) {
				case "hello":
					reply = "%0\r\n"
				case "ping":
					reply = "+PONG\r\n"
				case "get":
					key := ""
					if 1 < len(args) {
						key = args[1]
					}
					self.record(index, "get "+key)
					held := false
					if strings.Contains(key, self.heldProxyId.String()) {
						self.enterOnce.Do(func() {
							held = true
							close(self.entered)
						})
					}
					if held {
						<-self.release
						if self.lateReply == "" {
							return
						}
						// a pipe write returns once the client has read it all
						if _, err := io.WriteString(node, httpBudgetRedisBulk(self.lateReply)); err != nil {
							self.record(index, "closed before the late reply")
							return
						}
						self.record(index, "late reply read "+key)
						continue
					}
					reply = "$-1\r\n"
					for proxyId, value := range self.values {
						if strings.Contains(key, proxyId.String()) {
							reply = httpBudgetRedisBulk(value)
						}
					}
				}
				if _, err := io.WriteString(node, reply); err != nil {
					return
				}
			}
		}()
		return client, nil
	}
}

// Leaves command execution and its socket policy entirely in go-redis.
func (self *httpBudgetRedisPeer) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return next
}

// Leaves handshake and command pipelines unchanged too.
func (self *httpBudgetRedisPeer) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (self *httpBudgetRedisPeer) record(index int, event string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.events[index] = append(self.events[index], event)
}

// The events of the connection whose GET was held.
func (self *httpBudgetRedisPeer) heldConnectionEvents() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, events := range self.events {
		if 0 < len(events) && strings.Contains(events[0], self.heldProxyId.String()) {
			return slices.Clone(events)
		}
	}
	return nil
}

// Lets the held GET answer, or close its connection.
func (self *httpBudgetRedisPeer) releaseHeld() {
	self.releaseOnce.Do(func() { close(self.release) })
}

// Releases the held reply, closes the node's end of every connection, and
// joins the node. The pools keep idle connections open, among them the
// deadline pool's idle floor, which it dials at its first command since
// 2026-12-12; a join that waited for the pools to close them hung until the
// test binary's timeout, since the bubble's tickers kept its clock moving. A
// join that still does not finish fails the test instead.
func (self *httpBudgetRedisPeer) close(t *testing.T) {
	t.Helper()
	self.releaseHeld()
	self.stateLock.Lock()
	self.closed = true
	for _, node := range self.nodes {
		node.Close()
	}
	self.stateLock.Unlock()
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		self.workers.Wait()
	}()
	httpBudgetRedisWait(t, joined, "the Redis peer's connections to end")
}

// Reads one RESP command array.
func httpBudgetRedisCommand(reader *bufio.Reader) ([]string, error) {
	line, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("not a command: %q %v", line, err)
	}
	count, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil || count < 1 || count > 32 {
		return nil, fmt.Errorf("bad command length: %q", line)
	}
	args := make([]string, count)
	for index := range args {
		header, err := reader.ReadString('\n')
		if err != nil || !strings.HasPrefix(header, "$") {
			return nil, fmt.Errorf("bad argument: %q %v", header, err)
		}
		length, err := strconv.Atoi(strings.TrimSpace(header[1:]))
		if err != nil || length < 0 || length > 16384 {
			return nil, fmt.Errorf("bad argument length: %q", header)
		}
		value := make([]byte, length+2)
		if _, err := io.ReadFull(reader, value); err != nil {
			return nil, err
		}
		args[index] = string(value[:length])
	}
	return args, nil
}

func httpBudgetRedisBulk(value string) string {
	return fmt.Sprintf("$%d\r\n%s\r\n", len(value), value)
}

// Waits for done, or fails the test after httpBudgetRedisWaitTimeout.
func httpBudgetRedisWait(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(httpBudgetRedisWaitTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// Installs the peer on both production pools, the ordinary and the deadline
// one, which the admission reader uses.
func installHttpBudgetRedisPeer(t *testing.T, peer *httpBudgetRedisPeer) {
	t.Helper()
	server.Redis(t.Context(), func(client server.RedisClient) { client.AddHook(peer) })
	installCtx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := server.RedisWithDeadline(installCtx, func(client server.RedisClient) error {
		client.AddHook(peer)
		return nil
	}, server.OptRedisNoPreflight()); err != nil {
		t.Fatal(err)
	}
}

func configureHttpBudgetRedisTest(t *testing.T) {
	t.Helper()
	configureHttpBudgetTest(t)
	t.Cleanup(server.Vault.PushSimpleResource("redis.yml", []byte("cluster: false\nauthority: 192.0.2.1:6379\npassword: synthetic\ndb: 0\n")))
	t.Cleanup(server.Config.PushSimpleResource("redis.yml", []byte("min_connections: 0\nmax_connections: 8\n")))
}

// Passing a deadline to ordinary Redis was insufficient: its sockets ignored
// that deadline. The real reader must choose the dedicated deadline pool.
func TestHttpConnectBudgetIncludesRedisSocketRead(t *testing.T) {
	configureHttpBudgetRedisTest(t)
	synctest.Test(t, func(t *testing.T) {
		server.RedisReset()
		defer server.RedisReset()
		proxyId := server.NewId()
		peer := newHttpBudgetRedisPeer(proxyId, "", nil)
		defer peer.close(t)
		installHttpBudgetRedisPeer(t, peer)
		manager := newHttpConnectTestManager(t)
		core := newHttpConnectTestProxy(manager)
		core.Settings().ProxyConnectBudget = time.Second
		responseDone, handlerDone := startHttpBudgetTestConnect(t, core, proxyId)
		httpBudgetRedisWait(t, peer.entered, "the admission read to reach Redis")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case code := <-responseDone:
			if code != http.StatusGatewayTimeout {
				t.Errorf("held Redis response returned %d, want 504", code)
			}
		default:
			t.Error("production Redis reader outlived the CONNECT budget")
		}
		peer.close(t)
		httpBudgetRedisWait(t, handlerDone, "the CONNECT handler to return")
	})
}

// A Redis reply that comes after the CONNECT budget never reaches another
// admission. The admission reader's deadline pool keeps the connection whose
// reply timed out checked out, holding its pool turn, while it reads the late
// reply off (server RedisDeadlinePoolSettings.LateReplyDrainTimeout,
// third_party/go-redis URNETWORK.md), and pools it only then; a reply that
// does not come within the window closes the connection. Here the late reply
// is another proxy's configuration. It must be read off before the connection
// serves anyone, and the next admission, served on that same connection, the
// last one pooled, reads its own proxy's configuration. A connection pooled
// while it still owed the reply would hand the next admission the other
// proxy's, since a recently pooled connection skips the socket check that
// could see the unread bytes (SkipConnCheckWithin).
func TestHttpConnectLateRedisReplyIsNeverAnotherAdmissionsConfig(t *testing.T) {
	configureHttpBudgetRedisTest(t)
	synctest.Test(t, func(t *testing.T) {
		server.RedisReset()
		defer server.RedisReset()
		lateProxyId, nextProxyId := server.NewId(), server.NewId()
		peer := newHttpBudgetRedisPeer(
			lateProxyId,
			httpBudgetTestProxyDeviceConfig(t, lateProxyId),
			map[server.Id]string{nextProxyId: httpBudgetTestProxyDeviceConfig(t, nextProxyId)},
		)
		defer peer.close(t)
		installHttpBudgetRedisPeer(t, peer)
		manager := newHttpConnectTestManager(t)
		core := newHttpConnectTestProxy(manager)
		core.Settings().ProxyConnectBudget = time.Second
		responseDone, handlerDone := startHttpBudgetTestConnect(t, core, lateProxyId)
		httpBudgetRedisWait(t, peer.entered, "the admission read to reach Redis")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case code := <-responseDone:
			if code != http.StatusGatewayTimeout {
				t.Fatalf("held Redis response returned %d, want 504", code)
			}
		default:
			t.Fatal("production Redis reader outlived the CONNECT budget")
		}

		// the late reply comes within the drain window
		peer.releaseHeld()
		synctest.Wait()
		httpBudgetRedisWait(t, handlerDone, "the CONNECT handler to return")
		if events := peer.heldConnectionEvents(); len(events) != 2 || !strings.HasPrefix(events[1], "late reply read ") {
			// with no event after the GET, the reply waits unread in a
			// connection the pool can hand out
			t.Fatalf("the connection whose reply timed out did %v; want its GET, then the late reply read off", events)
		}

		ctx, cancel := context.WithTimeout(server.WithoutPostgres(t.Context()), 5*time.Second)
		defer cancel()
		config := model.GetProxyDeviceConfigForAdmission(ctx, nextProxyId)
		if config == nil || config.ProxyId != nextProxyId {
			got := "none"
			if config != nil {
				got = config.ProxyId.String()
			}
			t.Fatalf("the next admission read the configuration of proxy %s, want its own, %s (the late reply's is %s)", got, nextProxyId, lateProxyId)
		}
		events := peer.heldConnectionEvents()
		if len(events) != 3 || !strings.Contains(events[2], nextProxyId.String()) {
			t.Fatalf("the connection whose reply timed out did %v; want its GET, the late reply read off, then the next admission's GET", events)
		}
	})
}

// A proxy device configuration as the configuration reader stores it.
func httpBudgetTestProxyDeviceConfig(t *testing.T, proxyId server.Id) string {
	t.Helper()
	configJson, err := json.Marshal(&model.ProxyDeviceConfig{
		ProxyDeviceConnection: model.ProxyDeviceConnection{
			ProxyId:    proxyId,
			ClientId:   server.NewId(),
			InstanceId: server.NewId(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(configJson)
}
