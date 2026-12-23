package proxy

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	proxylib "github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Opens the proxy's device and keeps it open for d, one open a minute, as the
// stream of CONNECTs that kept a hosted device live for hours did while its
// window held no exit.
func holdUnroutableTestDevice(t *testing.T, manager *ProxyDeviceManager, proxyId server.Id, d time.Duration) {
	t.Helper()
	for elapsed := time.Duration(0); elapsed < d; elapsed += time.Minute {
		if _, err := manager.OpenProxyDevice(proxyId); err != nil {
			t.Fatalf("open the device at %s: %v", elapsed, err)
		}
		time.Sleep(time.Minute)
	}
}

// A CONNECT through a device whose window has held no exit for an hour is
// answered at once. It used to wait the whole connect budget for an exit that
// did not come, and then answer 504: one device on edge-4 held about 1.6k
// CONNECTs at a time that way, 48.5 a second, for hours.
func TestHttpConnectThroughAnUnroutableDeviceIsRefusedAtOnce(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		manager := newHttpConnectTestManager(t)
		proxyId := server.NewId()
		seedHttpConnectTestLock(manager, proxyId, true)
		devices := newLazyOpenTestDevices(t, manager, newLazyOpenTestWindow())
		core := newHttpConnectTestProxy(manager)
		holdUnroutableTestDevice(t, manager, proxyId, time.Hour)
		// the caller's ip lock, as ValidCaller keeps it fresh
		seedHttpConnectTestLock(manager, proxyId, true)

		start := time.Now()
		responseDone, handlerDone := startHttpBudgetTestConnect(t, core, proxyId)
		synctest.Wait()
		select {
		case code := <-responseDone:
			if code != http.StatusServiceUnavailable {
				t.Errorf("status %d, want 503", code)
			}
		default:
			t.Fatal("a CONNECT through a device whose window has held no exit for an hour waited for one")
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("answered after %s, want at once", elapsed)
		}
		<-handlerDone
		if dials := devices.dials(); len(dials) != 0 {
			t.Errorf("the refused CONNECT dialed %d times", len(dials))
		}
		stats := core.Stats()
		if stats.DialRefusedUnavailable != 1 || stats.ConnectTimeouts != 0 || stats.ConnectDialErrors != 1 {
			t.Errorf("stats %+v: want one dial attempt refused as unavailable and no timeout", stats)
		}
		if devices.starts() != 1 {
			t.Errorf("%d device constructions, want the one device", devices.starts())
		}
	})
}

// A SOCKS dial through a device whose window has held no exit for an hour
// fails at once, as a CONNECT does, rather than at the end of its budget.
func TestSocksConnectThroughAnUnroutableDeviceIsRefusedAtOnce(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		manager := newHttpConnectTestManager(t)
		proxyId := server.NewId()
		seedHttpConnectTestLock(manager, proxyId, true)
		devices := newLazyOpenTestDevices(t, manager, newLazyOpenTestWindow())
		core := (&socks5Server{
			ctx:                manager.ctx,
			settings:           DefaultProxySettings(),
			proxyDeviceManager: manager,
		}).newSocksProxy()
		holdUnroutableTestDevice(t, manager, proxyId, time.Hour)

		request := &proxylib.Request{
			AuthContext: &proxylib.AuthContext{Payload: map[string]string{"username": model.SignProxyId(proxyId)}},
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
			t.Fatal("a SOCKS dial through a device whose window has held no exit for an hour waited for one")
		}
		if dial.conn != nil {
			_ = dial.conn.Close()
			t.Fatal("the dial through a device with no exit returned a connection")
		}
		if dial.err == nil || errors.Is(dial.err, context.DeadlineExceeded) {
			t.Fatalf("dial = %v, want the device's refusal", dial.err)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("failed after %s, want at once", elapsed)
		}
		if dials := devices.dials(); len(dials) != 0 {
			t.Errorf("the refused dial dialed %d times", len(dials))
		}
	})
}

// Sets the window's status and tells every listener, as the window's monitor
// does on a change.
func (self *lazyOpenTestWindow) setStatus(update func(status *sdk.WindowStatus)) {
	status, listeners := func() (sdk.WindowStatus, []sdk.WindowStatusChangeListener) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		update(&self.status)
		listeners := make([]sdk.WindowStatusChangeListener, 0, len(self.listeners))
		for _, listener := range self.listeners {
			listeners = append(listeners, listener)
		}
		return self.status, listeners
	}()
	for _, listener := range listeners {
		listener.WindowStatusChanged(&status)
	}
}

// The window loses every exit, as when its last provider leaves.
func (self *lazyOpenTestWindow) loseExits() {
	self.setStatus(func(status *sdk.WindowStatus) {
		status.ProviderStateAdded = 0
	})
}

// A device's dials wait while its window refills after a loss shorter than
// the hold, and are refused at once after it: once the window has held no
// exit for the hold, or as soon as it latches failed. Its next exit ends the
// refusals, and a closed device leaves no listener on its window.
func TestProxyDeviceRefusesDialsOnlyOnceItsWindowIsKnownUnroutable(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		manager := newHttpConnectTestManager(t)
		proxyId := server.NewId()
		seedHttpConnectTestLock(manager, proxyId, true)
		window := newLazyOpenTestWindow()
		window.addExit()
		devices := newLazyOpenTestDevices(t, manager, window)
		core := newHttpConnectTestProxy(manager)
		hold := DefaultProxySettings().ProxyDeviceUnroutableHold
		refusals := func(reason string) float64 {
			return testutil.ToFloat64(proxyConnectUnroutableRefusals.WithLabelValues("http", reason))
		}
		dial := func() lazyOpenTestDial {
			return lazyOpenTestHttpDial(manager.ctx, core, proxyId)
		}
		requireDialed := func(name string, result lazyOpenTestDial) {
			t.Helper()
			if result.err != nil {
				t.Fatalf("%s: %v", name, result.err)
			}
			_ = result.conn.Close()
		}
		requireRefused := func(name string, result lazyOpenTestDial) {
			t.Helper()
			var refusal *proxylib.ConnectRefusal
			if !errors.As(result.err, &refusal) || refusal.Class != proxylib.ConnectRefusalUnavailable || !errors.Is(result.err, errProxyDeviceUnroutable) {
				t.Fatalf("%s: err = %v, want the device's unavailable refusal", name, result.err)
			}
		}

		requireDialed("a window with an exit", dial())

		// a minute into a loss the window may still refill: the dial waits,
		// and the next exit carries it
		window.loseExits()
		holdUnroutableTestDevice(t, manager, proxyId, time.Minute)
		result := make(chan lazyOpenTestDial, 1)
		go func() { result <- dial() }()
		synctest.Wait()
		if len(result) != 0 {
			t.Fatal("a dial a minute into the window's loss did not wait for an exit")
		}
		window.addExit()
		requireDialed("a dial that waited for the window to refill", <-result)

		// no exit for the hold: refused at once
		window.loseExits()
		holdUnroutableTestDevice(t, manager, proxyId, hold)
		noExit := refusals(proxyUnroutableNoExit)
		start := time.Now()
		requireRefused("a dial after the hold", dial())
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("refused after %s, want at once", elapsed)
		}
		if got := refusals(proxyUnroutableNoExit) - noExit; got != 1 {
			t.Errorf("%v no_exit refusals counted, want 1", got)
		}

		// the next exit ends the refusals
		window.addExit()
		requireDialed("a dial after the window's next exit", dial())

		// a window that latches failed is refused at once, before the hold
		window.setStatus(func(status *sdk.WindowStatus) {
			status.ProviderStateAdded = 0
			status.Failed = true
		})
		windowFailed := refusals(proxyUnroutableWindowFailed)
		requireRefused("a dial through a failed window", dial())
		if got := refusals(proxyUnroutableWindowFailed) - windowFailed; got != 1 {
			t.Errorf("%v window_failed refusals counted, want 1", got)
		}
		// a provider that joins later clears the latch
		window.setStatus(func(status *sdk.WindowStatus) {
			status.ProviderStateAdded = 1
			status.Failed = false
		})
		requireDialed("a dial after a provider cleared the failed latch", dial())

		built := devices.built()
		if len(built) != 1 {
			t.Fatalf("%d devices built, want the one", len(built))
		}
		built[0].Cancel()
		synctest.Wait()
		if count := setupTestListenerCount(window); count != 0 {
			t.Errorf("the closed device left %d listeners on its window", count)
		}
	})
}

// With the hold off no dial is refused for its window: a dial through a
// window that has held no exit for an hour, and latched failed, waits for an
// exit within its budget, as every dial did before.
func TestProxyDeviceUnroutableHoldOffKeepsTheWait(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		manager := newHttpConnectTestManager(t)
		proxyId := server.NewId()
		seedHttpConnectTestLock(manager, proxyId, true)
		window := newLazyOpenTestWindow()
		newLazyOpenTestDevices(t, manager, window)
		settings := DefaultProxySettings()
		settings.ProxyDeviceUnroutableHold = 0
		core := (&httpServer{
			ctx:                manager.ctx,
			proxyDeviceManager: manager,
			settings:           settings,
		}).newHttpProxy()
		holdUnroutableTestDevice(t, manager, proxyId, time.Hour)
		seedHttpConnectTestLock(manager, proxyId, true)
		window.setStatus(func(status *sdk.WindowStatus) {
			status.Failed = true
		})

		result := make(chan lazyOpenTestDial, 1)
		go func() { result <- lazyOpenTestHttpDial(manager.ctx, core, proxyId) }()
		synctest.Wait()
		if len(result) != 0 {
			t.Fatal("a dial was refused for its window with the hold off")
		}
		window.addExit()
		dial := <-result
		if dial.err != nil {
			t.Fatalf("the dial failed once the window had an exit: %v", dial.err)
		}
		_ = dial.conn.Close()
	})
}

// The watch judges a window only once it has begun, from its own status
// callbacks and from the status a dial reads, which covers a change whose
// callback has not arrived; and it ends with its device.
func TestProxyDeviceRouteWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := 2 * time.Minute
		window := newLazyOpenTestWindow()
		watch := &proxyDeviceRouteWatch{}
		if reason := watch.unroutableReason(window, hold, time.Now().Add(time.Hour)); reason != "" {
			t.Fatalf("a watch that never began judged %q", reason)
		}

		// a window that never held an exit, from the watch's start
		watch.watch(window)
		time.Sleep(hold - time.Second)
		if reason := watch.unroutableReason(window, hold, time.Now()); reason != "" {
			t.Fatalf("judged %q before the hold", reason)
		}
		time.Sleep(time.Second)
		if reason := watch.unroutableReason(window, hold, time.Now()); reason != proxyUnroutableNoExit {
			t.Fatalf("judged %q at the hold, want %q", reason, proxyUnroutableNoExit)
		}

		// an exit, then a loss: the hold runs from the loss
		window.addExit()
		if reason := watch.unroutableReason(window, hold, time.Now()); reason != "" {
			t.Fatalf("judged %q with an exit", reason)
		}
		time.Sleep(time.Hour)
		window.loseExits()
		time.Sleep(hold - time.Second)
		if reason := watch.unroutableReason(window, hold, time.Now()); reason != "" {
			t.Fatalf("judged %q before the hold since the loss", reason)
		}
		time.Sleep(time.Second)
		if reason := watch.unroutableReason(window, hold, time.Now()); reason != proxyUnroutableNoExit {
			t.Fatalf("judged %q at the hold since the loss, want %q", reason, proxyUnroutableNoExit)
		}

		// an exit whose callback has not arrived is read by the dial
		window.stateLock.Lock()
		window.status.ProviderStateAdded = 1
		window.stateLock.Unlock()
		if reason := watch.unroutableReason(window, hold, time.Now()); reason != "" {
			t.Fatalf("judged %q though the window it read holds an exit", reason)
		}
		// and a loss whose callback has not arrived starts the hold there
		window.stateLock.Lock()
		window.status.ProviderStateAdded = 0
		window.stateLock.Unlock()
		if reason := watch.unroutableReason(window, hold, time.Now()); reason != "" {
			t.Fatalf("judged %q at a loss it had not heard of", reason)
		}

		// a failed latch is judged at once
		window.setStatus(func(status *sdk.WindowStatus) {
			status.Failed = true
		})
		if reason := watch.unroutableReason(window, hold, time.Now()); reason != proxyUnroutableWindowFailed {
			t.Fatalf("judged %q for a failed window, want %q", reason, proxyUnroutableWindowFailed)
		}

		watch.close()
		if reason := watch.unroutableReason(window, hold, time.Now()); reason != "" {
			t.Fatalf("a closed watch judged %q", reason)
		}
		if count := setupTestListenerCount(window); count != 0 {
			t.Fatalf("the closed watch left %d listeners", count)
		}
		// a watch closed before it began never subscribes
		closedFirst := &proxyDeviceRouteWatch{}
		closedFirst.close()
		closedFirst.watch(window)
		if count := setupTestListenerCount(window); count != 0 {
			t.Fatalf("a watch begun after its close left %d listeners", count)
		}
	})
}
