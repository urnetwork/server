package proxy

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	proxylib "github.com/urnetwork/proxy"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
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
