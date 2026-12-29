package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	proxylib "github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The proxy admissions recorded so far whose labels include want, summed
// over every series of the family, whatever labels it carries.
func proxyAdmissionTestCount(t *testing.T, want map[string]string) float64 {
	t.Helper()
	family := gatherProxyMetricFamilies(t, prometheus.DefaultGatherer)["urnetwork_proxy_ingress_admissions_total"]
	if family == nil {
		return 0
	}
	total := 0.0
	for _, metric := range family.Metric {
		labels := map[string]string{}
		for _, label := range metric.Label {
			labels[label.GetName()] = label.GetValue()
		}
		matched := true
		for name, value := range want {
			matched = matched && labels[name] == value
		}
		if matched {
			total += metric.GetCounter().GetValue()
		}
	}
	return total
}

// Takes the counts of each query, before and after run, and returns their
// changes in order.
func proxyAdmissionTestDeltas(t *testing.T, queries []map[string]string, run func()) []float64 {
	t.Helper()
	before := []float64{}
	for _, query := range queries {
		before = append(before, proxyAdmissionTestCount(t, query))
	}
	run()
	deltas := []float64{}
	for i, query := range queries {
		deltas = append(deltas, proxyAdmissionTestCount(t, query)-before[i])
	}
	return deltas
}

// Starts one CONNECT through the production handler, returning the client's
// end and the handler's completion.
func startAdmissionTestConnect(t *testing.T, core *proxylib.HttpProxy, proxyId server.Id) (net.Conn, <-chan struct{}) {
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
	return client, handlerDone
}

// Builds devices whose window routes and whose every dial fails, counting the
// dials.
func failingDialTestDevices(manager *ProxyDeviceManager, window *lazyOpenTestWindow, dials *atomic.Int32) func(server.Id) (*ProxyDevice, error) {
	return func(server.Id) (*ProxyDevice, error) {
		ctx, cancel := context.WithCancel(manager.ctx)
		device := &ProxyDevice{
			ctx:            ctx,
			cancel:         cancel,
			deviceState:    window,
			settings:       DefaultProxyDeviceSettings(),
			receiveMonitor: connect.NewMonitor(),
			runForTest:     func() { <-ctx.Done() },
			dialForTest: func(ctx context.Context, network string, addr string) (net.Conn, error) {
				dials.Add(1)
				return nil, errors.New("synthetic dial failure")
			},
		}
		device.lastActivityNanos.Store(time.Now().UnixNano())
		return device, nil
	}
}

// A CONNECT whose dials fail until its budget ends counts one admission
// outcome, a timeout, however many attempts the budget held. Every attempt
// used to count as dial_failed: one CONNECT counted six.
func TestHttpConnectRecordsOneAdmissionOutcome(t *testing.T) {
	configureHttpBudgetTest(t)
	var dials atomic.Int32
	deltas := proxyAdmissionTestDeltas(t, []map[string]string{
		{"protocol": "http"},
		{"protocol": "http", "outcome": "timeout"},
		{"protocol": "http", "outcome": "dial_failed"},
	}, func() {
		synctest.Test(t, func(t *testing.T) {
			manager := newHttpConnectTestManager(t)
			proxyId := server.NewId()
			seedHttpConnectTestLock(manager, proxyId, true)
			window := newLazyOpenTestWindow()
			window.addExit()
			manager.proxyDeviceBuilder = failingDialTestDevices(manager, window, &dials)
			core := newHttpConnectTestProxy(manager)
			responseDone, handlerDone := startHttpBudgetTestConnect(t, core, proxyId)
			if code := <-responseDone; code != http.StatusGatewayTimeout {
				t.Errorf("status %d, want 504", code)
			}
			<-handlerDone
		})
	})
	if dials.Load() < 2 {
		t.Fatalf("%d dials, want the budget's retries", dials.Load())
	}
	if deltas[0] != 1 || deltas[1] != 1 || deltas[2] != 0 {
		t.Fatalf("one CONNECT of %d attempts counted %v outcomes (%v timeout, %v dial_failed), want one timeout", dials.Load(), deltas[0], deltas[1], deltas[2])
	}
}

// A client that leaves while its CONNECT waits for an exit counts one
// client_gone outcome. Its departure used to count as a failed dial.
func TestHttpConnectClientGoneIsNotADialFailure(t *testing.T) {
	configureHttpBudgetTest(t)
	deltas := proxyAdmissionTestDeltas(t, []map[string]string{
		{"protocol": "http"},
		{"protocol": "http", "outcome": "client_gone"},
		{"protocol": "http", "outcome": "dial_failed"},
	}, func() {
		synctest.Test(t, func(t *testing.T) {
			manager := newHttpConnectTestManager(t)
			proxyId := server.NewId()
			seedHttpConnectTestLock(manager, proxyId, true)
			// a window that has no exit yet
			newLazyOpenTestDevices(t, manager, newLazyOpenTestWindow())
			core := newHttpConnectTestProxy(manager)
			client, handlerDone := startAdmissionTestConnect(t, core, proxyId)
			synctest.Wait()
			client.Close()
			<-handlerDone
		})
	})
	if deltas[0] != 1 || deltas[1] != 1 || deltas[2] != 0 {
		t.Fatalf("a CONNECT whose client left counted %v outcomes (%v client_gone, %v dial_failed), want one client_gone", deltas[0], deltas[1], deltas[2])
	}
}

// Runs one SOCKS CONNECT through a warm device whose dial is dialTun and whose
// window holds an exit, on the real clock unless the caller is in a bubble. It
// must not be answered success.
func failSocksAdmissionTestConnect(t *testing.T, settings *ProxySettings, dialTun func(ctx context.Context) (net.Conn, error)) {
	t.Helper()
	manager := newHttpConnectTestManager(t)
	proxyId := server.NewId()
	seedHttpConnectTestLock(manager, proxyId, true)
	window := newLazyOpenTestWindow()
	window.addExit()
	devices := newLazyOpenTestDevices(t, manager, window)
	manager.proxyDeviceBuilder = func(proxyId server.Id) (*ProxyDevice, error) {
		device, err := devices.build(proxyId)
		if err != nil {
			return nil, err
		}
		device.dialForTest = func(ctx context.Context, network string, addr string) (net.Conn, error) {
			return dialTun(ctx)
		}
		return device, nil
	}
	core := (&socks5Server{ctx: manager.ctx, settings: settings, proxyDeviceManager: manager}).newSocksProxy()
	client, stop := serveSocksAdmissionTest(manager.ctx, core)
	if rep := socksAdmissionTestConnect(t, client, proxyId); rep == 0 {
		t.Error("a failed dial was answered success")
	}
	client.Close()
	stop()
}

// A real tunnel whose packets nobody answers, with its own dial limit.
func unansweredAdmissionTestTun(t *testing.T, dialTimeout time.Duration) *connect.Tun {
	t.Helper()
	settings := proxyDeviceTunSettings(DefaultProxyDeviceSettings())
	settings.DialTimeout = dialTimeout
	tun, err := connect.CreateTunWithResolver(context.Background(), settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tun.Close() })
	return tun
}

// One request's outcome and reason, by how it was refused, failed or dialed:
// a SOCKS sign-in refused for its proxy or its caller, a dial through a
// device whose window is known to hold no exit on each protocol, a CONNECT
// whose credential names no proxy, and an admitted CONNECT. A SOCKS dial that
// gets no answer is a timeout whether the proxy's budget or the tunnel's own
// limit ends it: the tunnel's end used to count as dial_failed. Its reason says
// whether the name lookup or the connect was waiting.
func TestProxyAdmissionOutcomesCarryTheirReason(t *testing.T) {
	configureHttpBudgetTest(t)
	cases := []struct {
		name     string
		protocol string
		outcome  string
		reason   string
		run      func(t *testing.T)
	}{
		{"socks sign-in, unknown proxy", "socks", "unauthorized", proxyDialReasonUnknownProxy, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := newHttpConnectTestManager(t)
				proxyId := server.NewId()
				seedHttpConnectTestLock(manager, proxyId, false)
				core := (&socks5Server{ctx: manager.ctx, settings: DefaultProxySettings(), proxyDeviceManager: manager}).newSocksProxy()
				if core.ValidUser(model.SignProxyId(proxyId), "x", "192.0.2.1:1234") {
					t.Fatal("an unknown proxy signed in")
				}
			})
		}},
		{"socks sign-in, outside the ip lock", "socks", "unauthorized", proxyDialReasonForbidden, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := newHttpConnectTestManager(t)
				proxyId := server.NewId()
				seedHttpConnectTestLock(manager, proxyId, true, netip.MustParsePrefix("198.51.100.0/24"))
				core := (&socks5Server{ctx: manager.ctx, settings: DefaultProxySettings(), proxyDeviceManager: manager}).newSocksProxy()
				if core.ValidUser(model.SignProxyId(proxyId), "x", "192.0.2.1:1234") {
					t.Fatal("a caller outside the ip lock signed in")
				}
			})
		}},
		{"socks sign-in, a credential that is not one", "socks", "unauthorized", proxyDialReasonCredential, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := newHttpConnectTestManager(t)
				core := (&socks5Server{ctx: manager.ctx, settings: DefaultProxySettings(), proxyDeviceManager: manager}).newSocksProxy()
				if core.ValidUser("not-a-signed-proxy-id", "x", "192.0.2.1:1234") {
					t.Fatal("an unsigned credential signed in")
				}
			})
		}},
		{"socks dial, unroutable device", "socks", "dial_failed", proxyDialReasonDeviceUnroutable, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := newHttpConnectTestManager(t)
				proxyId := server.NewId()
				newLazyOpenTestDevices(t, manager, newLazyOpenTestWindow())
				core := (&socks5Server{ctx: manager.ctx, settings: DefaultProxySettings(), proxyDeviceManager: manager}).newSocksProxy()
				holdUnroutableTestDevice(t, manager, proxyId, time.Hour)
				seedHttpConnectTestLock(manager, proxyId, true)
				client, stop := serveSocksAdmissionTest(manager.ctx, core)
				if rep := socksAdmissionTestConnect(t, client, proxyId); rep == 0 {
					t.Error("a dial through a device with no exit was answered success")
				}
				client.Close()
				stop()
			})
		}},
		{"socks dial, no answer to the lookup within the tunnel's limit", "socks", "timeout", proxyDialReasonLookup, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failSocksAdmissionTestConnect(t, DefaultProxySettings(), func(ctx context.Context) (net.Conn, error) {
					time.Sleep(20 * time.Second)
					return nil, os.ErrDeadlineExceeded
				})
			})
		}},
		{"socks dial, no answer to the connect within the tunnel's limit", "socks", "timeout", proxyDialReasonConnect, func(t *testing.T) {
			tun := unansweredAdmissionTestTun(t, 100*time.Millisecond)
			failSocksAdmissionTestConnect(t, DefaultProxySettings(), func(ctx context.Context) (net.Conn, error) {
				return tun.DialContext(ctx, "tcp", "192.0.2.1:443")
			})
		}},
		{"socks dial, no answer to the connect within the proxy's budget", "socks", "timeout", proxyDialReasonConnect, func(t *testing.T) {
			tun := unansweredAdmissionTestTun(t, 30*time.Second)
			settings := DefaultProxySettings()
			settings.ProxyConnectBudget = 100 * time.Millisecond
			failSocksAdmissionTestConnect(t, settings, func(ctx context.Context) (net.Conn, error) {
				return tun.DialContext(ctx, "tcp", "192.0.2.1:443")
			})
		}},
		{"socks dial, failed at once", "socks", "dial_failed", proxyDialReasonLookup, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failSocksAdmissionTestConnect(t, DefaultProxySettings(), func(ctx context.Context) (net.Conn, error) {
					return nil, errors.New("synthetic dial failure")
				})
			})
		}},
		{"http CONNECT, unroutable device", "http", "refused", proxyDialReasonDeviceUnroutable, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := newHttpConnectTestManager(t)
				proxyId := server.NewId()
				newLazyOpenTestDevices(t, manager, newLazyOpenTestWindow())
				core := newHttpConnectTestProxy(manager)
				holdUnroutableTestDevice(t, manager, proxyId, time.Hour)
				seedHttpConnectTestLock(manager, proxyId, true)
				responseDone, handlerDone := startHttpBudgetTestConnect(t, core, proxyId)
				if code := <-responseDone; code != http.StatusServiceUnavailable {
					t.Errorf("status %d, want 503", code)
				}
				<-handlerDone
			})
		}},
		{"http CONNECT, unknown proxy", "http", "unauthorized", proxyDialReasonUnknownProxy, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := newHttpConnectTestManager(t)
				proxyId := server.NewId()
				seedHttpConnectTestLock(manager, proxyId, false)
				core := newHttpConnectTestProxy(manager)
				responseDone, handlerDone := startHttpBudgetTestConnect(t, core, proxyId)
				if code := <-responseDone; code != http.StatusBadGateway {
					t.Errorf("status %d, want 502", code)
				}
				<-handlerDone
			})
		}},
		{"http CONNECT, admitted", "http", "admitted", proxyDialReasonNone, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := newHttpConnectTestManager(t)
				proxyId := server.NewId()
				seedHttpConnectTestLock(manager, proxyId, true)
				window := newLazyOpenTestWindow()
				window.addExit()
				newLazyOpenTestDevices(t, manager, window)
				core := newHttpConnectTestProxy(manager)
				client, handlerDone := startAdmissionTestConnect(t, core, proxyId)
				if code := readAdmissionTestStatus(t, client); code != http.StatusOK {
					t.Errorf("status %d, want 200", code)
				}
				client.Close()
				<-handlerDone
			})
		}},
	}
	for _, c := range cases {
		deltas := proxyAdmissionTestDeltas(t, []map[string]string{
			{"protocol": c.protocol},
			{"protocol": c.protocol, "outcome": c.outcome, "reason": c.reason},
		}, func() { c.run(t) })
		if deltas[0] != 1 || deltas[1] != 1 {
			t.Errorf("%s: %v outcomes, %v of them %s/%s; want exactly that one", c.name, deltas[0], deltas[1], c.outcome, c.reason)
		}
	}
}

// Every reason a dial callback names is one of the bounded label values.
func TestProxyDialReasonsAreBounded(t *testing.T) {
	bounded := map[string]bool{}
	for _, reason := range []string{
		proxyDialReasonNone, proxyDialReasonCredential, proxyDialReasonCallerAddress,
		proxyDialReasonUnknownProxy, proxyDialReasonForbidden, proxyDialReasonCallerCheck,
		proxyDialReasonNotInPlan, proxyDialReasonPlanCheck, proxyDialReasonDeviceOpen,
		proxyDialReasonUnusedReopen, proxyDialReasonPinnedExitOffline,
		proxyDialReasonDeviceUnroutable, proxyDialReasonNoRoute, proxyDialReasonExitUnconfirmed,
		proxyDialReasonDialReset, proxyDialReasonNoSuchHost, proxyDialReasonLookup, proxyDialReasonConnect,
		proxyDialReasonOther,
	} {
		bounded[reason] = true
	}
	for _, err := range []error{
		errProxyDeviceNotFound, errCallerNotAuthorized, errors.New("redis"),
		&net.DNSError{IsNotFound: true}, errUniqueExitGateClosed, errors.New("tun"),
		&proxyDeviceUnusedReopenRefusal{unusedCount: 2, retryAfter: 30 * time.Second},
		errProxyPinnedExitOffline,
	} {
		for _, reason := range []string{proxyCallerCheckReason(err), proxyDeviceOpenReason(err), proxyTunDialReason(err, false), proxyTunDialReason(err, true), proxyDialReason(err)} {
			if !bounded[reason] {
				t.Errorf("%v: reason %q is not a bounded value", err, reason)
			}
		}
	}
	if got := proxyDialReason(fmt.Errorf("wrapped: %w", newProxyDialError(proxyDialReasonNoRoute, context.Canceled))); got != proxyDialReasonNoRoute {
		t.Errorf("a wrapped dial error's reason = %q, want %q", got, proxyDialReasonNoRoute)
	}
	// a check that ran out of its time is no unanswered dial
	if got := proxyAdmissionOutcome(proxylib.DialEndFailed, proxyDialReasonCallerCheck, os.ErrDeadlineExceeded); got != "dial_failed" {
		t.Errorf("a caller check's timeout is the outcome %q, want dial_failed", got)
	}
	if !errors.Is(newProxyDialError(proxyDialReasonNoRoute, context.Canceled), context.Canceled) {
		t.Error("a dial error hides its cause")
	}
}

// Reads the answer to one CONNECT on its client end.
func readAdmissionTestStatus(t *testing.T, client net.Conn) int {
	t.Helper()
	response, err := http.ReadResponse(bufio.NewReader(client), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("the CONNECT was not answered: %v", err)
	}
	_ = response.Body.Close()
	return response.StatusCode
}

// A listener of in-process pipes whose accepted ends come from a documentation
// address, as a client's connection does, inside the caller's bubble.
type admissionTestListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

// A pipe end that reports the client's address.
type admissionTestConn struct {
	net.Conn
}

func (self admissionTestConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}
}

func (self *admissionTestListener) Accept() (net.Conn, error) {
	select {
	case conn := <-self.conns:
		return conn, nil
	case <-self.closed:
		return nil, net.ErrClosed
	}
}

func (self *admissionTestListener) Close() error {
	self.once.Do(func() { close(self.closed) })
	return nil
}

func (self *admissionTestListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 9), Port: 1080}
}

// Serves the production SOCKS proxy on one pipe inside the caller's bubble,
// returning the client's end and a stop that ends serving and waits for it.
func serveSocksAdmissionTest(ctx context.Context, core *proxylib.SocksProxy) (net.Conn, func()) {
	listener := &admissionTestListener{conns: make(chan net.Conn, 1), closed: make(chan struct{})}
	serveCtx, cancel := context.WithCancel(ctx)
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = core.Serve(serveCtx, listener)
	}()
	client, accepted := net.Pipe()
	listener.conns <- admissionTestConn{Conn: accepted}
	return client, func() {
		cancel()
		<-served
	}
}

// Signs in as the proxy and sends one CONNECT, reading its reply code.
func socksAdmissionTestConnect(t *testing.T, client net.Conn, proxyId server.Id) byte {
	t.Helper()
	write := func(b []byte) {
		t.Helper()
		if _, err := client.Write(b); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	read := func(n int) []byte {
		t.Helper()
		b := make([]byte, n)
		if _, err := io.ReadFull(client, b); err != nil {
			t.Fatalf("read %d: %v", n, err)
		}
		return b
	}
	write([]byte{5, 1, 2})
	if method := read(2); method[1] != 2 {
		t.Fatalf("method %v, want username and password", method)
	}
	user := model.SignProxyId(proxyId)
	write(append(append([]byte{1, byte(len(user))}, user...), 1, 'x'))
	if auth := read(2); auth[1] != 0 {
		t.Fatalf("sign-in refused: %v", auth)
	}
	host := "target.example"
	write(append(append([]byte{5, 1, 0, 3, byte(len(host))}, host...), 1, 187))
	reply := read(10)
	return reply[1]
}
