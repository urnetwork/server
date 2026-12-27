package proxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	proxylib "github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A proxy's configuration as the api stores it, with location as its initial
// location and the unique exit flag.
func pinnedExitTestConfig(proxyId server.Id, location *sdk.ConnectLocation, uniqueExit bool) *model.ProxyDeviceConfig {
	return &model.ProxyDeviceConfig{
		ProxyDeviceConnection: model.ProxyDeviceConnection{
			ProxyId:    proxyId,
			ClientId:   server.NewId(),
			InstanceId: server.NewId(),
		},
		InitialDeviceState: &model.ProxyDeviceState{
			Location: location,
		},
		UniqueExit: uniqueExit,
	}
}

// A location that pins every exit to one provider, as a proxy created with a
// client id as its location has.
func pinnedExitTestLocation(providerClientId server.Id) *sdk.ConnectLocation {
	return &sdk.ConnectLocation{
		ConnectLocationId: &sdk.ConnectLocationId{
			ClientId: sdk.RequireIdFromBytes(providerClientId.Bytes()),
		},
	}
}

// The provider liveness lease as a test sets it: the providers it knows
// offline, and every read it answered. Safe for concurrent use.
type pinnedExitTestLease struct {
	stateLock sync.Mutex
	offline   map[server.Id]bool
	reads     []server.Id
}

func newPinnedExitTestLease(manager *ProxyDeviceManager, offline ...server.Id) *pinnedExitTestLease {
	lease := &pinnedExitTestLease{offline: map[server.Id]bool{}}
	for _, clientId := range offline {
		lease.offline[clientId] = true
	}
	manager.pinnedExitOfflineReader = lease.read
	return lease
}

func (self *pinnedExitTestLease) read(ctx context.Context, clientId server.Id) (bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.reads = append(self.reads, clientId)
	return self.offline[clientId], nil
}

func (self *pinnedExitTestLease) readIds() []server.Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]server.Id{}, self.reads...)
}

// The proxy's configuration as the caller check reads it, in place of the
// database. Every other proxy id has none.
func servePinnedExitTestConfigs(manager *ProxyDeviceManager, configs ...*model.ProxyDeviceConfig) {
	byProxyId := map[server.Id]*model.ProxyDeviceConfig{}
	for _, config := range configs {
		byProxyId[config.ProxyId] = config
	}
	manager.proxyDeviceConfigReader = func(ctx context.Context, proxyId server.Id) *model.ProxyDeviceConfig {
		return byProxyId[proxyId]
	}
}

// One CONNECT's answer as its client reads it: the status and the body, or
// status 0 when the handler closed the connection with no answer.
type pinnedExitTestAnswer struct {
	status int
	body   string
}

// Starts one CONNECT through the production handler, as a client does.
func startPinnedExitTestConnect(t *testing.T, core *proxylib.HttpProxy, proxyId server.Id) (<-chan pinnedExitTestAnswer, <-chan struct{}) {
	t.Helper()
	client, accepted := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	request := httptest.NewRequestWithContext(server.WithoutPostgres(context.Background()), http.MethodConnect, "https://target.example:443", nil)
	request.RemoteAddr = "192.0.2.1:1234"
	request.Header.Set("Proxy-Authorization", httpConnectTestBasic(proxyId))
	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		core.ServeHTTP(&httpBudgetTestHijacker{ResponseRecorder: httptest.NewRecorder(), connection: accepted}, request)
	}()
	answer := make(chan pinnedExitTestAnswer, 1)
	go func() {
		response, err := http.ReadResponse(bufio.NewReader(client), request)
		if err != nil {
			answer <- pinnedExitTestAnswer{}
			return
		}
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		_ = response.Body.Close()
		answer <- pinnedExitTestAnswer{status: response.StatusCode, body: string(body)}
	}()
	return answer, handlerDone
}

// A CONNECT through a proxy pinned to one provider that has left the network
// is answered 503 at once, with the reason, and builds no device. It used to
// build a device whose window could only ever draw the offline provider, wait
// the whole connect budget for a route that could not come, and answer 504:
// on 2026-12-17 a free network's five pinned proxies had passed nothing for
// three weeks, each CONNECT hanging 30 s with no answer the customer could
// read.
func TestHttpConnectThroughAProxyPinnedToAnOfflineProviderIsRefusedAtOnce(t *testing.T) {
	configureHttpBudgetTest(t)
	deltas := proxyAdmissionTestDeltas(t, []map[string]string{
		{"protocol": "http"},
		{"protocol": "http", "outcome": "refused", "reason": proxyDialReasonPinnedExitOffline},
	}, func() {
		synctest.Test(t, func(t *testing.T) {
			manager := newHttpConnectTestManager(t)
			proxyId, providerClientId := server.NewId(), server.NewId()
			servePinnedExitTestConfigs(manager, pinnedExitTestConfig(proxyId, pinnedExitTestLocation(providerClientId), false))
			lease := newPinnedExitTestLease(manager, providerClientId)
			// the window of a device pinned to an offline provider: it never
			// gets an exit
			devices := newLazyOpenTestDevices(t, manager, newLazyOpenTestWindow())
			core := newHttpConnectTestProxy(manager)

			start := time.Now()
			answer, handlerDone := startPinnedExitTestConnect(t, core, proxyId)
			synctest.Wait()
			var got pinnedExitTestAnswer
			select {
			case got = <-answer:
			default:
				t.Fatal("a CONNECT through a proxy pinned to an offline provider waited for a route that cannot come")
			}
			if got.status != http.StatusServiceUnavailable {
				t.Errorf("status %d, want 503", got.status)
			}
			if !strings.Contains(got.body, "pinned to is offline") || !strings.Contains(got.body, "Best available") {
				t.Errorf("body %q, want the reason and what to do", got.body)
			}
			if elapsed := time.Since(start); elapsed != 0 {
				t.Errorf("answered after %s, want at once", elapsed)
			}
			<-handlerDone
			if devices.starts() != 0 {
				t.Errorf("the refused CONNECT started %d device constructions, want none", devices.starts())
			}
			if reads := lease.readIds(); len(reads) == 0 || reads[0] != providerClientId {
				t.Errorf("lease reads %v, want the pinned provider", reads)
			}
		})
	})
	if deltas[0] != 1 || deltas[1] != 1 {
		t.Fatalf("one refused CONNECT counted %v outcomes, %v of them refused/%s; want exactly that one", deltas[0], deltas[1], proxyDialReasonPinnedExitOffline)
	}
}

// A SOCKS dial through a proxy pinned to an offline provider fails at once,
// network unreachable, and builds no device; the sign-in before it starts no
// device either.
func TestSocksConnectThroughAProxyPinnedToAnOfflineProviderFailsAtOnce(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		manager := newHttpConnectTestManager(t)
		proxyId, providerClientId := server.NewId(), server.NewId()
		servePinnedExitTestConfigs(manager, pinnedExitTestConfig(proxyId, pinnedExitTestLocation(providerClientId), false))
		newPinnedExitTestLease(manager, providerClientId)
		devices := newLazyOpenTestDevices(t, manager, newLazyOpenTestWindow())
		core := (&socks5Server{
			ctx:                manager.ctx,
			settings:           DefaultProxySettings(),
			proxyDeviceManager: manager,
		}).newSocksProxy()

		username := model.SignProxyId(proxyId)
		if !core.ValidUser(username, "", "192.0.2.1:1234") {
			t.Fatal("the sign-in was refused; the dial is what has no route")
		}
		synctest.Wait()
		if devices.starts() != 0 {
			t.Fatalf("the sign-in started %d device constructions, want none", devices.starts())
		}

		request := &proxylib.Request{
			AuthContext: &proxylib.AuthContext{Payload: map[string]string{"username": username}},
			DestAddr:    &proxylib.AddrSpec{FQDN: "target.example", Port: 443},
		}
		start := time.Now()
		result := make(chan lazyOpenTestDial, 1)
		go func() {
			conn, err := core.ConnectDialWithRequest(manager.ctx, request, "tcp", "target.example:443")
			result <- lazyOpenTestDial{conn: conn, err: err}
		}()
		synctest.Wait()
		var dial lazyOpenTestDial
		select {
		case dial = <-result:
		default:
			t.Fatal("a SOCKS dial through a proxy pinned to an offline provider waited for a route that cannot come")
		}
		if dial.conn != nil {
			_ = dial.conn.Close()
			t.Fatal("the dial returned a connection")
		}
		if !errors.Is(dial.err, syscall.ENETUNREACH) || proxyDialReason(dial.err) != proxyDialReasonPinnedExitOffline {
			t.Fatalf("dial = %v (reason %q), want network unreachable for the offline provider", dial.err, proxyDialReason(dial.err))
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("failed after %s, want at once", elapsed)
		}
		if devices.starts() != 0 {
			t.Errorf("the refused dial started %d device constructions, want none", devices.starts())
		}
	})
}

// The control api's warmup of a proxy pinned to an offline provider is
// answered 503 with the reason, once the proxy's configuration is cached, and
// builds no device.
func TestWarmupOfAProxyPinnedToAnOfflineProviderIsAnswered503(t *testing.T) {
	configureHttpBudgetTest(t)
	manager := newHttpConnectTestManager(t)
	proxyId, providerClientId := server.NewId(), server.NewId()
	servePinnedExitTestConfigs(manager, pinnedExitTestConfig(proxyId, pinnedExitTestLocation(providerClientId), false))
	newPinnedExitTestLease(manager, providerClientId)
	devices := newLazyOpenTestDevices(t, manager, newLazyOpenTestWindow())
	// as an earlier request's caller check left it
	if err := manager.checkCaller(proxyId, netip.MustParseAddr("192.0.2.1")); err != nil {
		t.Fatal(err)
	}
	api := &apiServer{
		ctx:                manager.ctx,
		proxyDeviceManager: manager,
		settings:           DefaultProxySettings(),
	}
	r := httptest.NewRequest(http.MethodPost, "/warmup", nil)
	r.RemoteAddr = "192.0.2.1:1234"
	r.Header.Set("Authorization", "Bearer "+model.SignProxyId(proxyId))
	w := httptest.NewRecorder()
	api.HandleWarmup(w, r)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "pinned to is offline") {
		t.Fatalf("warmup answered %d %q; want 503 with the reason", w.Code, w.Body.String())
	}
	if devices.starts() != 0 {
		t.Fatal("the refused warmup started a construction")
	}
}

// A proxy pinned to a provider the lease does not know offline waits for its
// route as before, and dials once the window has its exit.
func TestHttpConnectThroughAProxyPinnedToALiveProviderWaitsForItsRoute(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		manager := newHttpConnectTestManager(t)
		proxyId, providerClientId := server.NewId(), server.NewId()
		servePinnedExitTestConfigs(manager, pinnedExitTestConfig(proxyId, pinnedExitTestLocation(providerClientId), false))
		lease := newPinnedExitTestLease(manager)
		window := newLazyOpenTestWindow()
		devices := newLazyOpenTestDevices(t, manager, window)
		core := newHttpConnectTestProxy(manager)

		result := make(chan lazyOpenTestDial, 1)
		go func() { result <- lazyOpenTestHttpDial(manager.ctx, core, proxyId) }()
		synctest.Wait()
		if len(result) != 0 || devices.starts() != 1 {
			t.Fatalf("before the exit: %d answers, %d constructions; want the CONNECT waiting on one device", len(result), devices.starts())
		}
		if reads := lease.readIds(); len(reads) != 1 || reads[0] != providerClientId {
			t.Fatalf("lease reads %v, want the pinned provider once", reads)
		}
		window.addExit()
		synctest.Wait()
		dial := <-result
		if dial.err != nil {
			t.Fatalf("dial = %v, want a connection through the pinned provider", dial.err)
		}
		_ = dial.conn.Close()
		if len(devices.dials()) != 1 {
			t.Errorf("%d dials, want 1", len(devices.dials()))
		}
	})
}

// A device that holds an exit is never refused for its pin, whatever the
// lease says: the lease reads a provider's announcements, the window its
// traffic.
func TestProxyPinnedExitNeverRefusesADeviceThatHoldsAnExit(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		manager := newHttpConnectTestManager(t)
		proxyId, providerClientId := server.NewId(), server.NewId()
		servePinnedExitTestConfigs(manager, pinnedExitTestConfig(proxyId, pinnedExitTestLocation(providerClientId), false))
		lease := newPinnedExitTestLease(manager)
		window := newLazyOpenTestWindow()
		window.addExit()
		devices := newLazyOpenTestDevices(t, manager, window)
		core := newHttpConnectTestProxy(manager)
		first := lazyOpenTestHttpDial(manager.ctx, core, proxyId)
		if first.err != nil {
			t.Fatal(first.err)
		}
		_ = first.conn.Close()

		// the lease now knows the provider offline
		lease.stateLock.Lock()
		lease.offline[providerClientId] = true
		lease.stateLock.Unlock()
		readCount := len(lease.readIds())
		second := lazyOpenTestHttpDial(manager.ctx, core, proxyId)
		if second.err != nil {
			t.Fatalf("dial = %v, want the device that holds an exit", second.err)
		}
		_ = second.conn.Close()
		if devices.starts() != 1 || len(devices.dials()) != 2 {
			t.Errorf("%d constructions and %d dials, want 1 and 2", devices.starts(), len(devices.dials()))
		}
		if reads := lease.readIds(); len(reads) != readCount {
			t.Errorf("the lease was read for a device that holds an exit")
		}
	})
}

// Only a pin is read. A proxy with a place or Best available, and a unique-exit
// proxy, whose exit follows its assignment, never read the lease and are never
// refused for it.
func TestUnpinnedAndUniqueExitProxiesNeverReadThePinnedExit(t *testing.T) {
	configureHttpBudgetTest(t)
	providerClientId := server.NewId()
	configs := []*model.ProxyDeviceConfig{
		pinnedExitTestConfig(server.NewId(), &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}}, false),
		pinnedExitTestConfig(server.NewId(), &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{LocationId: sdk.NewId()}}, false),
		pinnedExitTestConfig(server.NewId(), nil, false),
		pinnedExitTestConfig(server.NewId(), pinnedExitTestLocation(providerClientId), true),
	}
	for _, config := range configs {
		if clientId := pinnedExitClientId(config); clientId != nil {
			t.Fatalf("location %+v (unique exit %t) read as pinned to %s", config.InitialDeviceState.Location, config.UniqueExit, clientId)
		}
	}
	if clientId := pinnedExitClientId(pinnedExitTestConfig(server.NewId(), pinnedExitTestLocation(providerClientId), false)); clientId == nil || *clientId != providerClientId {
		t.Fatalf("a client id location read as pinned to %v, want %s", clientId, providerClientId)
	}

	synctest.Test(t, func(t *testing.T) {
		manager := newHttpConnectTestManager(t)
		servePinnedExitTestConfigs(manager, configs...)
		lease := newPinnedExitTestLease(manager, providerClientId)
		window := newLazyOpenTestWindow()
		window.addExit()
		devices := newLazyOpenTestDevices(t, manager, window)
		core := newHttpConnectTestProxy(manager)
		for _, config := range configs {
			dial := lazyOpenTestHttpDial(manager.ctx, core, config.ProxyId)
			if dial.err != nil {
				t.Fatalf("location %+v (unique exit %t): dial = %v", config.InitialDeviceState.Location, config.UniqueExit, dial.err)
			}
			_ = dial.conn.Close()
		}
		if reads := lease.readIds(); len(reads) != 0 {
			t.Errorf("the lease was read %d times, want none", len(reads))
		}
		if devices.starts() != len(configs) {
			t.Errorf("%d constructions, want %d", devices.starts(), len(configs))
		}
	})
}
