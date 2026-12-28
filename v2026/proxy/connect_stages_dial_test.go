// The stages of a warm CONNECT's setup (connect_stages.go), through the
// production HTTP and SOCKS dial callbacks. The tests read the metrics by name,
// as Prometheus does.
package proxy

import (
	"context"
	"math"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	proxylib "github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	connectStagesTestHistogram   = "urnetwork_proxy_connect_stage_seconds"
	connectStagesTestSlowSeconds = "urnetwork_proxy_connect_slow_stage_seconds_total"
	connectStagesTestSlowSetups  = "urnetwork_proxy_connect_slow_setups_total"
)

// One protocol's stage metrics: each stage's samples and slow seconds, and the
// slow setups.
type connectStagesTestReading struct {
	stageSamples     map[string]setupTestSamples
	stageSlowSeconds map[string]float64
	slowSetupCount   float64
}

func readConnectStagesTest(t *testing.T, protocol string) connectStagesTestReading {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	reading := connectStagesTestReading{stageSamples: map[string]setupTestSamples{}, stageSlowSeconds: map[string]float64{}}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["protocol"] != protocol {
				continue
			}
			switch family.GetName() {
			case connectStagesTestHistogram:
				reading.stageSamples[labels["stage"]] = setupTestSamples{
					count: metric.GetHistogram().GetSampleCount(),
					sum:   metric.GetHistogram().GetSampleSum(),
				}
			case connectStagesTestSlowSeconds:
				reading.stageSlowSeconds[labels["stage"]] = metric.GetCounter().GetValue()
			case connectStagesTestSlowSetups:
				reading.slowSetupCount = metric.GetCounter().GetValue()
			}
		}
	}
	return reading
}

// Requires one setup since before, divided into stageSeconds, each stage in
// seconds, and counted as slow or not.
func requireConnectStagesTest(t *testing.T, before connectStagesTestReading, after connectStagesTestReading, stageSeconds map[string]float64, slow bool) {
	t.Helper()
	slowSetupCount := 0.0
	if slow {
		slowSetupCount = 1
	}
	if got := after.slowSetupCount - before.slowSetupCount; got != slowSetupCount {
		t.Errorf("%v slow setups counted, want %v", got, slowSetupCount)
	}
	if len(after.stageSamples) != len(stageSeconds) {
		t.Errorf("the setup has %d stages, want %d", len(after.stageSamples), len(stageSeconds))
	}
	for stage, seconds := range stageSeconds {
		requireSetupTestSamples(t, "the stage "+stage, before.stageSamples[stage], after.stageSamples[stage], 1, seconds)
		if got := after.stageSlowSeconds[stage] - before.stageSlowSeconds[stage]; math.Abs(got-seconds*slowSetupCount) > 1e-6 {
			t.Errorf("%v slow seconds in the stage %s, want %v", got, stage, seconds*slowSetupCount)
		}
	}
}

// A manager with one warm device: built an hour ago, its window holding an
// exit, unless the test takes it away.
func newConnectStagesTestManager(t *testing.T, proxyId server.Id, window *lazyOpenTestWindow) (*ProxyDeviceManager, *lazyOpenTestDevices) {
	t.Helper()
	manager := newHttpConnectTestManager(t)
	seedHttpConnectTestLock(manager, proxyId, true)
	return manager, newLazyOpenTestDevices(t, manager, window)
}

// The window loses all its exits, until the next addExit.
func (self *lazyOpenTestWindow) takeExits() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.status.ProviderStateAdded = 0
}

// A warm CONNECT whose window holds no exit for 0.5 s, whose dial takes 1.5 s,
// whose client answers after 0.25 s and whose destination answers 0.75 s after
// that takes 3 s: each stage gets its own part, the parts add up to the setup
// time, and the setup counts as slow.
// A second one of 0.5 s is divided too and doesn't count as slow. The first,
// cold CONNECT is not divided.
func TestProxyHttpConnectSetupIsDividedIntoStages(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		proxyId := setupTestProxyIdAt(time.Now())
		window := newLazyOpenTestWindow()
		window.addExit()
		manager, devices := newConnectStagesTestManager(t, proxyId, window)
		dialTime := time.Duration(0)
		manager.proxyDeviceBuilder = func(proxyId server.Id) (*ProxyDevice, error) {
			device, err := devices.build(proxyId)
			if err != nil {
				return nil, err
			}
			dial := device.dialForTest
			device.dialForTest = func(ctx context.Context, network string, addr string) (net.Conn, error) {
				time.Sleep(dialTime)
				return dial(ctx, network, addr)
			}
			return device, nil
		}
		core := newHttpConnectTestProxy(manager)

		// connects, sends the client's bytes after clientTime, and has the
		// destination answer them after answerTime
		runConnect := func(clientTime time.Duration, answerTime time.Duration) {
			t.Helper()
			handlerDone := make(chan struct{})
			client, reader := startSetupTestConnect(t, core, proxyId, handlerDone)
			destination := setupTestLastDialPipe(t, devices)
			time.Sleep(clientTime)
			go func() { _, _ = client.Write([]byte{9}) }()
			if n, err := destination.Read(make([]byte, 1)); err != nil || n != 1 {
				t.Fatalf("the destination read %d, %v", n, err)
			}
			time.Sleep(answerTime)
			setupTestFirstByte(t, destination, reader)
			// later bytes divide nothing more
			setupTestFirstByte(t, destination, reader)
			_ = client.Close()
			<-handlerDone
		}

		cold := readConnectStagesTest(t, "http")
		runConnect(0, 0)
		for stage, samples := range readConnectStagesTest(t, "http").stageSamples {
			if samples != cold.stageSamples[stage] {
				t.Errorf("a cold CONNECT was observed in the stage %s", stage)
			}
		}

		time.Sleep(time.Second)
		dialTime = 1500 * time.Millisecond
		window.takeExits()
		go func() {
			time.Sleep(500 * time.Millisecond)
			window.addExit()
		}()
		before := readConnectStagesTest(t, "http")
		runConnect(250*time.Millisecond, 750*time.Millisecond)
		requireConnectStagesTest(t, before, readConnectStagesTest(t, "http"), map[string]float64{
			"open": 0, "exit_wait": 0.5, "lookup": 0, "connect": 1.5, "client": 0.25, "first_byte": 0.75,
		}, true)

		dialTime = 0
		before = readConnectStagesTest(t, "http")
		runConnect(0, 500*time.Millisecond)
		requireConnectStagesTest(t, before, readConnectStagesTest(t, "http"), map[string]float64{
			"open": 0, "exit_wait": 0, "lookup": 0, "connect": 0, "client": 0, "first_byte": 0.5,
		}, false)
	})
}

// A warm http CONNECT whose first dial fails after 0.25 s is dialed again a
// second after that attempt began: the wait between them belongs to the open
// stage, the failed attempt marks nothing, and the stages still add up to the
// setup time.
func TestProxyHttpConnectSetupStagesCountARetriedDial(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		proxyId := setupTestProxyIdAt(time.Now())
		window := newLazyOpenTestWindow()
		window.addExit()
		manager, devices := newConnectStagesTestManager(t, proxyId, window)
		dialCount := 0
		manager.proxyDeviceBuilder = func(proxyId server.Id) (*ProxyDevice, error) {
			device, err := devices.build(proxyId)
			if err != nil {
				return nil, err
			}
			dial := device.dialForTest
			device.dialForTest = func(ctx context.Context, network string, addr string) (net.Conn, error) {
				dialCount += 1
				if dialCount == 1 {
					time.Sleep(250 * time.Millisecond)
					return nil, os.ErrDeadlineExceeded
				}
				time.Sleep(400 * time.Millisecond)
				return dial(ctx, network, addr)
			}
			return device, nil
		}
		if _, err := manager.OpenProxyDevice(proxyId); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)

		before := readConnectStagesTest(t, "http")
		handlerDone := make(chan struct{})
		client, reader := startSetupTestConnect(t, newHttpConnectTestProxy(manager), proxyId, handlerDone)
		// the destination speaks first, and the client's bytes come after it
		time.Sleep(600 * time.Millisecond)
		destination := setupTestLastDialPipe(t, devices)
		setupTestFirstByte(t, destination, reader)
		time.Sleep(time.Second)
		go func() { _, _ = client.Write([]byte{9}) }()
		if n, err := destination.Read(make([]byte, 1)); err != nil || n != 1 {
			t.Fatalf("the destination read %d, %v", n, err)
		}
		setupTestFirstByte(t, destination, reader)
		if dialCount != 2 {
			t.Errorf("%d dials, want 2", dialCount)
		}
		requireConnectStagesTest(t, before, readConnectStagesTest(t, "http"), map[string]float64{
			"open": 1, "exit_wait": 0, "lookup": 0, "connect": 0.4, "client": 0.6, "first_byte": 0,
		}, true)
		_ = client.Close()
		<-handlerDone
	})
}

// A SOCKS client of a warm device whose window holds no exit for 3 s, and
// whose destination speaks first, a second after the dial: the wait for the
// exit is its own stage, and the destination's greeting ends the client stage,
// with no round trip after it.
func TestProxySocksConnectSetupIsDividedIntoStages(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		proxyId := setupTestProxyIdAt(time.Now())
		window := newLazyOpenTestWindow()
		manager, devices := newConnectStagesTestManager(t, proxyId, window)
		if _, err := manager.OpenProxyDevice(proxyId); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		core := (&socks5Server{ctx: manager.ctx, settings: DefaultProxySettings(), proxyDeviceManager: manager}).newSocksProxy()
		request := &proxylib.Request{
			AuthContext: &proxylib.AuthContext{Payload: map[string]string{"username": model.SignProxyId(proxyId)}},
			DestAddr:    &proxylib.AddrSpec{IP: net.ParseIP("192.0.2.1"), Port: 25565},
		}

		before := readConnectStagesTest(t, "socks")
		go func() {
			time.Sleep(3 * time.Second)
			window.addExit()
		}()
		conn, err := core.ConnectDialWithRequest(context.Background(), request, "tcp", "192.0.2.1:25565")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		time.Sleep(time.Second)
		go func() { _, _ = setupTestLastDialPipe(t, devices).Write([]byte{7}) }()
		if n, err := conn.Read(make([]byte, 1)); err != nil || n != 1 {
			t.Fatalf("read %d, %v", n, err)
		}
		requireConnectStagesTest(t, before, readConnectStagesTest(t, "socks"), map[string]float64{
			"open": 0, "exit_wait": 3, "lookup": 0, "connect": 0, "client": 1, "first_byte": 0,
		}, true)
	})
}

// The lookup ends where the real tunnel starts its first tcp attempt. The dial
// waits lookupTime before it reaches the tunnel, as a name lookup would, and
// then connects to a listener on the tunnel's own stack.
func TestProxyConnectLookupEndsAtTheTunnelsFirstAttempt(t *testing.T) {
	const lookupTime = 200 * time.Millisecond
	configureHttpBudgetTest(t)
	tun := httpConnectTestTun(t)
	listener, err := tun.ListenTCP(&net.TCPAddr{IP: tun.LocalAddresses()[0].AsSlice(), Port: 443})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = conn.Write([]byte{7})
				_, _ = conn.Read(make([]byte, 1))
			}()
		}
	}()

	proxyId := server.NewId()
	window := newLazyOpenTestWindow()
	window.addExit()
	manager, devices := newConnectStagesTestManager(t, proxyId, window)
	manager.proxyDeviceBuilder = func(proxyId server.Id) (*ProxyDevice, error) {
		device, err := devices.build(proxyId)
		if err != nil {
			return nil, err
		}
		device.dialForTest = func(ctx context.Context, network string, addr string) (net.Conn, error) {
			time.Sleep(lookupTime)
			return tun.DialContext(ctx, network, listener.Addr().String())
		}
		return device, nil
	}
	if _, err := manager.OpenProxyDevice(proxyId); err != nil {
		t.Fatal(err)
	}
	core := newHttpConnectTestProxy(manager)

	before := readConnectStagesTest(t, "http")
	handlerDone := make(chan struct{})
	client, reader := startSetupTestConnect(t, core, proxyId, handlerDone)
	if b, err := reader.ReadByte(); err != nil || b != 7 {
		t.Fatalf("the client read %v, %v", b, err)
	}
	_ = client.Close()
	<-handlerDone
	after := readConnectStagesTest(t, "http")
	if got := after.stageSamples["lookup"].sum - before.stageSamples["lookup"].sum; got < lookupTime.Seconds() {
		t.Errorf("the lookup took %v s, want at least %v", got, lookupTime.Seconds())
	}
	if got := after.stageSamples["connect"].count - before.stageSamples["connect"].count; got != 1 {
		t.Errorf("%d connects observed, want 1", got)
	}
}
