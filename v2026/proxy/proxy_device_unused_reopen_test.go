// A proxy whose devices keep closing without carrying a byte is not rebuilt
// on every open. These tests drive the production wiring (the HTTP and SOCKS
// dial callbacks, the warmup handler, the manager's idle close and the
// relay's traffic record) on the synctest clock, with the lazy-open test
// devices (proxy_device_lazy_open_test.go) and the production manager
// settings.
package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	proxylib "github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The production manager settings, with no platform: the test devices need
// none, and make no contracts, so no contract origin owner is shared. Read
// outside the clock bubble, since the defaults read the process config.
func unusedReopenTestManagerSettings() *ProxyDeviceManagerSettings {
	settings := DefaultProxyDeviceManagerSettings()
	settings.NetworkSpace = &sdk.NetworkSpace{}
	settings.ContractOriginNotificationSettings = model.ContractOriginNotificationSettings{}
	return settings
}

// A manager with the given settings whose admission reads no database: the
// tests seed each proxy's ip lock (seedHttpConnectTestLock).
func newUnusedReopenTestManager(t testing.TB, settings *ProxyDeviceManagerSettings) *ProxyDeviceManager {
	t.Helper()
	manager := NewProxyDeviceManager(server.WithoutPostgres(context.Background()), settings)
	t.Cleanup(func() {
		if err := manager.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return manager
}

// A CONNECT that is admitted and dialed, then closed with no byte either way.
func unusedReopenTestTouch(t *testing.T, manager *ProxyDeviceManager, core *proxylib.HttpProxy, proxyId server.Id) error {
	t.Helper()
	dial := lazyOpenTestHttpDial(manager.ctx, core, proxyId)
	if dial.conn != nil {
		_ = dial.conn.Close()
	}
	synctest.Wait()
	return dial.err
}

// Whether err is a refusal the proxy answers at once with 502, which the
// http proxy does not retry.
func unusedReopenTestRefused(err error) bool {
	var refusal *proxylib.ConnectRefusal
	return errors.As(err, &refusal) && refusal.StatusCode() == http.StatusBadGateway
}

// A client that opened a proxy again and again and never relayed a byte
// through it made the proxy build a device for each open that came after the
// last device closed unused: the device's configuration and identity reads, a
// hosted session, and its window's client registrations and contracts, each
// device closed two minutes later having carried nothing. The touches here
// come eight minutes apart. Once two devices in a row have closed without
// carrying traffic, the next open that would build a device is refused at
// once, and builds nothing.
func TestProxyColdOpenAfterDevicesClosedUnusedIsRefusedWithoutAConstruction(t *testing.T) {
	configureHttpBudgetTest(t)
	settings := unusedReopenTestManagerSettings()
	synctest.Test(t, func(t *testing.T) {
		manager := newUnusedReopenTestManager(t, settings)
		proxyId := server.NewId()
		seedHttpConnectTestLock(manager, proxyId, true)
		window := newLazyOpenTestWindow()
		window.addExit()
		devices := newLazyOpenTestDevices(t, manager, window)
		core := newHttpConnectTestProxy(manager)
		unusedHold := proxyDeviceTestUnusedHold()
		checkTimeout := manager.settings.CheckProxyDeviceIdleTimeout

		for touch := range 2 {
			if err := unusedReopenTestTouch(t, manager, core, proxyId); err != nil {
				t.Fatalf("touch %d failed: %v", touch, err)
			}
			time.Sleep(unusedHold + checkTimeout)
			synctest.Wait()
			if manager.DeviceCount() != 0 || len(devices.closed()) != touch+1 || devices.starts() != touch+1 {
				t.Fatalf("touch %d: %d devices, %d closed, %d constructions; want each touch's device closed unused", touch, manager.DeviceCount(), len(devices.closed()), devices.starts())
			}
			time.Sleep(8*time.Minute - unusedHold - checkTimeout)
		}

		err := unusedReopenTestTouch(t, manager, core, proxyId)
		if !unusedReopenTestRefused(err) {
			t.Fatalf("the open after two devices closed unused = %v (%d constructions in all), want a refusal answered at once with 502", err, devices.starts())
		}
		if devices.starts() != 2 || manager.DeviceCount() != 0 {
			t.Fatalf("the refused open: %d constructions in all, %d devices; want no construction", devices.starts(), manager.DeviceCount())
		}
	})
}

// One proxy, its test devices and the production HTTP proxy, in a bubble.
type unusedReopenTestFixture struct {
	manager *ProxyDeviceManager
	proxyId server.Id
	devices *lazyOpenTestDevices
	core    *proxylib.HttpProxy
}

// The proxy's ip lock admits 192.0.2.1, the address of every test dial; with
// lockSubnets it admits only those.
func newUnusedReopenTestFixture(t *testing.T, settings *ProxyDeviceManagerSettings, lockSubnets ...netip.Prefix) *unusedReopenTestFixture {
	t.Helper()
	manager := newUnusedReopenTestManager(t, settings)
	proxyId := server.NewId()
	seedHttpConnectTestLock(manager, proxyId, true, lockSubnets...)
	window := newLazyOpenTestWindow()
	window.addExit()
	return &unusedReopenTestFixture{
		manager: manager,
		proxyId: proxyId,
		devices: newLazyOpenTestDevices(t, manager, window),
		core:    newHttpConnectTestProxy(manager),
	}
}

func (self *unusedReopenTestFixture) touch(t *testing.T) error {
	t.Helper()
	return unusedReopenTestTouch(t, self.manager, self.core, self.proxyId)
}

// Waits out the unused hold of the device just opened.
func (self *unusedReopenTestFixture) waitUnusedClose(t *testing.T) {
	t.Helper()
	time.Sleep(proxyDeviceTestUnusedHold() + self.manager.settings.CheckProxyDeviceIdleTimeout)
	synctest.Wait()
	if self.manager.DeviceCount() != 0 {
		t.Fatal("the device that carried nothing was not closed after the unused hold")
	}
}

// Opens the proxy Limit times, each device closing unused: from the last
// close on, the proxy is held.
func (self *unusedReopenTestFixture) hold(t *testing.T) {
	t.Helper()
	for range self.manager.settings.UnusedReopen.Limit {
		starts := self.devices.starts()
		if err := self.touch(t); err != nil || self.devices.starts() != starts+1 {
			t.Fatalf("an open before the proxy was held: err=%v, %d constructions; want one built", err, self.devices.starts()-starts)
		}
		self.waitUnusedClose(t)
	}
}

// Fails unless err is the held proxy's refusal, answered 502 at once, asking
// for a retry in retryAfter.
func requireUnusedReopenRefusal(t *testing.T, err error, retryAfter time.Duration) {
	t.Helper()
	var refusal *proxyDeviceUnusedReopenRefusal
	if !unusedReopenTestRefused(err) || !errors.As(err, &refusal) {
		t.Fatalf("open = %v, want the held proxy's refusal answered 502", err)
	}
	if refusal.retryAfter != retryAfter {
		t.Fatalf("the refusal asks for a retry in %s, want %s", refusal.retryAfter, retryAfter)
	}
}

// A refusal asks the client to retry in RetryAfter. A retry sooner is refused
// for the time left, without moving the refusal; a retry from RetryAfter to
// the end of the retry window builds the device; an open after the window is
// a new refusal, with a retry of its own.
func TestUnusedReopenRetryIsAdmittedWithinItsWindow(t *testing.T) {
	configureHttpBudgetTest(t)
	settings := unusedReopenTestManagerSettings()
	synctest.Test(t, func(t *testing.T) {
		f := newUnusedReopenTestFixture(t, settings)
		reopen := f.manager.settings.UnusedReopen
		f.hold(t)

		requireUnusedReopenRefusal(t, f.touch(t), reopen.RetryAfter)
		early := reopen.RetryAfter / 3
		time.Sleep(early)
		requireUnusedReopenRefusal(t, f.touch(t), reopen.RetryAfter-early)
		if f.devices.starts() != 2 {
			t.Fatalf("refused opens started %d constructions, want none", f.devices.starts()-2)
		}

		time.Sleep(reopen.RetryAfter - early)
		if err := f.touch(t); err != nil || f.devices.starts() != 3 {
			t.Fatalf("the retry RetryAfter after the refusal: err=%v, %d constructions in all; want it built", err, f.devices.starts())
		}
		// that device carried nothing too: the proxy stays held
		f.waitUnusedClose(t)
		requireUnusedReopenRefusal(t, f.touch(t), reopen.RetryAfter)

		time.Sleep(reopen.RetryAfter + reopen.RetryWindow + time.Second)
		requireUnusedReopenRefusal(t, f.touch(t), reopen.RetryAfter)
		time.Sleep(reopen.RetryAfter + reopen.RetryWindow)
		if err := f.touch(t); err != nil || f.devices.starts() != 4 {
			t.Fatalf("the retry at the end of the retry window: err=%v, %d constructions in all; want it built", err, f.devices.starts())
		}
	})
}

// The first byte a device of the proxy relays forgets the proxy's record: once
// that device has closed, the next open builds at once, and one device that
// closes unused after it does not hold the proxy.
func TestUnusedReopenRecordIsForgottenWhenADeviceCarriesTraffic(t *testing.T) {
	configureHttpBudgetTest(t)
	settings := unusedReopenTestManagerSettings()
	synctest.Test(t, func(t *testing.T) {
		f := newUnusedReopenTestFixture(t, settings)
		reopen := f.manager.settings.UnusedReopen
		f.hold(t)
		requireUnusedReopenRefusal(t, f.touch(t), reopen.RetryAfter)
		time.Sleep(reopen.RetryAfter)

		used := lazyOpenTestHttpDial(f.manager.ctx, f.core, f.proxyId)
		if used.err != nil {
			t.Fatalf("the retry failed: %v", used.err)
		}
		if f.manager.unusedReopens.len() != 1 {
			t.Fatal("the proxy's record was forgotten before its device carried traffic")
		}
		f.devices.carry(t, used.conn)
		_ = used.conn.Close()
		if n := f.manager.unusedReopens.len(); n != 0 {
			t.Fatalf("%d records after the device relayed a byte, want the proxy's forgotten", n)
		}

		// the test devices hold as Pro devices: 45 minutes after their traffic
		time.Sleep(45*time.Minute + f.manager.settings.CheckProxyDeviceIdleTimeout)
		synctest.Wait()
		seedHttpConnectTestLock(f.manager, f.proxyId, true)
		if f.manager.DeviceCount() != 0 || len(f.devices.closed()) != 3 {
			t.Fatal("the device that carried traffic did not close after its hold")
		}
		if err := f.touch(t); err != nil || f.devices.starts() != 4 {
			t.Fatalf("the open after a device carried traffic: err=%v, %d constructions in all; want it built at once", err, f.devices.starts())
		}
		f.waitUnusedClose(t)
		if err := f.touch(t); err != nil || f.devices.starts() != 5 {
			t.Fatalf("the open after one unused device: err=%v, %d constructions in all; want it built at once", err, f.devices.starts())
		}
	})
}

// Opens of a live device are never refused, and hold it, as for any proxy: a
// client of a held proxy whose retry built a device keeps that device while
// it keeps opening it.
func TestUnusedReopenNeverRefusesALiveDevice(t *testing.T) {
	configureHttpBudgetTest(t)
	settings := unusedReopenTestManagerSettings()
	synctest.Test(t, func(t *testing.T) {
		f := newUnusedReopenTestFixture(t, settings)
		reopen := f.manager.settings.UnusedReopen
		f.hold(t)
		requireUnusedReopenRefusal(t, f.touch(t), reopen.RetryAfter)
		time.Sleep(reopen.RetryAfter)
		if err := f.touch(t); err != nil {
			t.Fatalf("the retry failed: %v", err)
		}
		for i := range 20 {
			time.Sleep(time.Minute)
			if err := f.touch(t); err != nil {
				t.Fatalf("open %d of the live device: %v", i, err)
			}
		}
		if f.devices.starts() != 3 || f.manager.DeviceCount() != 1 || len(f.devices.closed()) != 2 {
			t.Fatalf("%d constructions, %d devices, %d closed; want the retry's device held by the opens", f.devices.starts(), f.manager.DeviceCount(), len(f.devices.closed()))
		}
	})
}

// A client that opens a proxy every eight minutes for four hours, and never
// relays a byte or retries, gets a device for six of its 30 opens, where it
// got one for each: the two that hold the proxy, then one each probe
// interval, 15, 30 and then 60 minutes after the last unused close.
func TestUnusedReopenScheduledOpensBuildOncePerProbeInterval(t *testing.T) {
	configureHttpBudgetTest(t)
	settings := unusedReopenTestManagerSettings()
	synctest.Test(t, func(t *testing.T) {
		f := newUnusedReopenTestFixture(t, settings)
		start := time.Now()
		builtAt := []time.Duration{}
		for i := range 30 {
			time.Sleep(time.Until(start.Add(time.Duration(i) * 8 * time.Minute)))
			seedHttpConnectTestLock(f.manager, f.proxyId, true)
			starts := f.devices.starts()
			err := f.touch(t)
			if starts < f.devices.starts() {
				if err != nil {
					t.Fatalf("open at %s built a device and failed: %v", time.Since(start), err)
				}
				builtAt = append(builtAt, time.Since(start))
			} else if !unusedReopenTestRefused(err) {
				t.Fatalf("open at %s: built nothing and was not refused: %v", time.Since(start), err)
			}
		}
		want := []time.Duration{0, 8 * time.Minute, 32 * time.Minute, 64 * time.Minute, 128 * time.Minute, 192 * time.Minute}
		if len(builtAt) != len(want) {
			t.Fatalf("devices built at %v, want at %v", builtAt, want)
		}
		for i := range want {
			if builtAt[i] != want[i] {
				t.Fatalf("devices built at %v, want at %v", builtAt, want)
			}
		}
	})
}

// A single close expires even before the first refusal. An internal open
// that skips client admission must not carry an old count forward either.
func TestUnusedReopenExpiresBeforeAdmissionAndBeforeRecording(t *testing.T) {
	settings := DefaultUnusedReopenSettings()
	now := time.Unix(1_800_000_000, 0)
	for _, admitFirst := range []bool{true, false} {
		reopens := newUnusedReopens(settings)
		proxyId := server.NewId()
		reopens.closedUnused(proxyId, now)
		expiry := now.Add(settings.Memory)
		if admitFirst {
			if err := reopens.admit(proxyId, proxyDevicePathWarmup, expiry); err != nil || reopens.len() != 0 {
				t.Fatalf("expired single close at admission, err %v, records %d", err, reopens.len())
			}
		}
		recent := expiry.Add(time.Minute)
		reopens.closedUnused(proxyId, recent)
		if err := reopens.admit(proxyId, proxyDevicePathWarmup, recent); err != nil {
			t.Fatalf("one recent close after admission %t was refused, %v", admitFirst, err)
		}
		reopens.closedUnused(proxyId, recent.Add(time.Minute))
		var refusal *proxyDeviceUnusedReopenRefusal
		if err := reopens.admit(proxyId, proxyDevicePathWarmup, recent.Add(time.Minute)); !errors.As(err, &refusal) || refusal.retryAfter != settings.RetryAfter {
			t.Fatalf("two recent closes after admission %t, want a refusal, got %v", admitFirst, err)
		}
	}
}

// A fresh, full history may reject new records. It must accept them again
// once the old records expire, even if no old proxy opens again.
func TestUnusedReopenFullHistoryRecoversWithoutGrowth(t *testing.T) {
	settings := DefaultUnusedReopenSettings()
	now := time.Unix(1_800_000_000, 0)
	for _, capacity := range []int{4, settings.MaxEntries} {
		settings.MaxEntries = capacity
		reopens := newUnusedReopens(settings)
		for range capacity {
			reopens.closedUnused(server.NewId(), now)
		}
		proxyId := server.NewId()
		for range settings.Limit {
			reopens.closedUnused(proxyId, now.Add(time.Minute))
		}
		if err := reopens.admit(proxyId, proxyDevicePathHttp, now.Add(time.Minute)); err != nil || reopens.len() != capacity {
			t.Fatalf("fresh history at capacity %d, err %v, records %d", capacity, err, reopens.len())
		}
		later := now.Add(settings.Memory + time.Minute)
		for range settings.Limit {
			reopens.closedUnused(proxyId, later)
		}
		var refusal *proxyDeviceUnusedReopenRefusal
		if err := reopens.admit(proxyId, proxyDevicePathHttp, later); !errors.As(err, &refusal) {
			t.Fatalf("a full history at capacity %d stopped tracking new proxies, got %v", capacity, err)
		}
	}
}

// The hold is bounded: whatever the number of unused devices in a row, the
// refusal asks for a retry in RetryAfter, and an open is admitted at most
// MaxProbeAfter after the last unused close. A proxy with no unused close for
// Memory is forgotten, and the record holds at most MaxEntries proxies.
func TestUnusedReopenHoldIsBounded(t *testing.T) {
	settings := DefaultUnusedReopenSettings()
	if settings.RetryAfter != 30*time.Second || settings.MaxProbeAfter != time.Hour || settings.Memory <= settings.MaxProbeAfter {
		t.Fatalf("defaults: retry in %s, probe within %s, memory %s", settings.RetryAfter, settings.MaxProbeAfter, settings.Memory)
	}
	reopens := newUnusedReopens(settings)
	proxyId := server.NewId()
	now := time.Unix(1_800_000_000, 0)

	for range settings.Limit - 1 {
		reopens.closedUnused(proxyId, now)
	}
	if err := reopens.admit(proxyId, proxyDevicePathHttp, now); err != nil {
		t.Fatalf("held below the limit: %v", err)
	}
	for i, probeAfter := range []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, time.Hour, time.Hour, time.Hour} {
		reopens.closedUnused(proxyId, now)
		lastClose := now
		for _, at := range []time.Duration{time.Second, probeAfter / 2, probeAfter - time.Nanosecond} {
			err := reopens.admit(proxyId, proxyDevicePathHttp, lastClose.Add(at))
			var refusal *proxyDeviceUnusedReopenRefusal
			if !errors.As(err, &refusal) || refusal.retryAfter != settings.RetryAfter {
				t.Fatalf("unused close %d, open %s after it = %v, want a refusal asking for a retry in %s", settings.Limit+i, at, err, settings.RetryAfter)
			}
		}
		now = lastClose.Add(probeAfter)
		if err := reopens.admit(proxyId, proxyDevicePathHttp, now); err != nil {
			t.Fatalf("unused close %d: the open %s after it was refused: %v", settings.Limit+i, probeAfter, err)
		}
	}

	reopens.closedUnused(proxyId, now)
	if err := reopens.admit(proxyId, proxyDevicePathHttp, now.Add(settings.Memory)); err != nil || reopens.len() != 0 {
		t.Fatalf("after %s with no unused close: %v, %d records; want the proxy forgotten", settings.Memory, err, reopens.len())
	}

	// a sweep forgets the proxies with no unused close for Memory
	for range 1024 {
		reopens.closedUnused(server.NewId(), now)
	}
	reopens.closedUnused(server.NewId(), now.Add(settings.Memory))
	if n := reopens.len(); n != 1 {
		t.Fatalf("%d records after the sweep, want only the proxy recorded since", n)
	}

	small := settings
	small.MaxEntries = 4
	bounded := newUnusedReopens(small)
	for range 10 {
		bounded.closedUnused(server.NewId(), now)
	}
	if n := bounded.len(); n != small.MaxEntries {
		t.Fatalf("%d records, want at most %d", n, small.MaxEntries)
	}

	if newUnusedReopens(UnusedReopenSettings{}) != nil {
		t.Fatal("the zero settings hold proxies")
	}
}

// Only the caller of a proxy, with its signed credentials and inside its ip
// lock, makes or spends its record. Callers without them are refused at
// admission, before any open: they cannot hold a proxy, nor spend or move the
// retry of a client the hold refused.
func TestUnusedReopenIsNotAffectedByCallersWithoutTheProxysCredentials(t *testing.T) {
	configureHttpBudgetTest(t)
	settings := unusedReopenTestManagerSettings()
	synctest.Test(t, func(t *testing.T) {
		f := newUnusedReopenTestFixture(t, settings, netip.MustParsePrefix("192.0.2.0/24"))
		reopen := f.manager.settings.UnusedReopen
		signed := model.SignProxyId(f.proxyId)
		// Change a character inside the signature, which carries five whole
		// bits. The last character carries three, so three of the values that
		// change it still decode to the same signature, and the decode ignores
		// case.
		i := len(signed) - 10
		forged := signed[:i] + "a" + signed[i+1:]
		if strings.EqualFold(forged, signed) {
			forged = signed[:i] + "b" + signed[i+1:]
		}
		basic := func(credential string) string {
			return "Basic " + base64.StdEncoding.EncodeToString([]byte(credential+":x"))
		}
		callers := []struct {
			name          string
			remoteAddr    string
			authorization string
			statusCode    int
		}{
			{"outside the ip lock", "198.51.100.7:1234", basic(signed), http.StatusForbidden},
			{"no credential", "192.0.2.1:1234", "", http.StatusProxyAuthRequired},
			{"a forged credential", "192.0.2.1:1234", basic(forged), http.StatusProxyAuthRequired},
			{"the unsigned proxy id", "192.0.2.1:1234", basic(f.proxyId.String()), http.StatusProxyAuthRequired},
		}
		others := func() {
			t.Helper()
			for _, caller := range callers {
				r := httptest.NewRequest(http.MethodConnect, "https://192.0.2.10:443", nil)
				r.RemoteAddr = caller.remoteAddr
				if caller.authorization != "" {
					r.Header.Set("Proxy-Authorization", caller.authorization)
				}
				conn, err := f.core.ConnectDialContextWithRequest(f.manager.ctx, r, "tcp", "192.0.2.10:443")
				if conn != nil {
					_ = conn.Close()
				}
				var refusal *proxylib.ConnectRefusal
				if !errors.As(err, &refusal) || refusal.StatusCode() != caller.statusCode {
					t.Fatalf("%s: %v, want a refusal answered %d", caller.name, err, caller.statusCode)
				}
			}
			synctest.Wait()
		}

		for range 2 * reopen.Limit {
			others()
			time.Sleep(proxyDeviceTestUnusedHold() + f.manager.settings.CheckProxyDeviceIdleTimeout)
			synctest.Wait()
		}
		if f.devices.starts() != 0 || f.manager.unusedReopens.len() != 0 {
			t.Fatalf("callers without the proxy's credentials made %d constructions and %d records, want none", f.devices.starts(), f.manager.unusedReopens.len())
		}

		// the proxy's client opens it as before: each of its opens builds
		f.hold(t)
		requireUnusedReopenRefusal(t, f.touch(t), reopen.RetryAfter)
		time.Sleep(reopen.RetryAfter / 2)
		others()
		time.Sleep(reopen.RetryAfter / 2)
		others()
		if err := f.touch(t); err != nil || f.devices.starts() != reopen.Limit+1 {
			t.Fatalf("the client's retry after other callers' attempts: err=%v, %d constructions in all; want it built", err, f.devices.starts())
		}
	})
}

// Only a client's opens that may relay nothing are held: an HTTP request, a
// SOCKS sign-in or CONNECT, and the control api's warmup. A WireGuard
// session's first packet, a device-rpc session and the process's own opens
// are traffic or the process's, and build as before.
func TestUnusedReopenRefusesOnlyClientOpens(t *testing.T) {
	configureHttpBudgetTest(t)
	settings := unusedReopenTestManagerSettings()
	synctest.Test(t, func(t *testing.T) {
		manager := newUnusedReopenTestManager(t, settings)
		window := newLazyOpenTestWindow()
		window.addExit()
		devices := newLazyOpenTestDevices(t, manager, window)
		cases := []struct {
			path    string
			refused bool
		}{
			{proxyDevicePathHttp, true},
			{proxyDevicePathSocks, true},
			{proxyDevicePathSocksSignIn, true},
			{proxyDevicePathWarmup, true},
			{proxyDevicePathWg, false},
			{proxyDevicePathRpc, false},
			{proxyDevicePathActivity, false},
			{proxyDevicePathFlowTrace, false},
			{proxyDevicePathUnknown, false},
		}
		for _, c := range cases {
			proxyId := server.NewId()
			for range manager.settings.UnusedReopen.Limit {
				manager.unusedReopens.closedUnused(proxyId, time.Now())
			}
			starts := devices.starts()
			_, err := manager.openProxyDeviceFor(proxyDeviceCaller{path: c.path}, proxyId)
			var refusal *proxyDeviceUnusedReopenRefusal
			refused := errors.As(err, &refusal)
			if refused != c.refused || (err != nil && !refused) {
				t.Fatalf("%s open of a held proxy: %v, want refused %t", c.path, err, c.refused)
			}
			wantBuilt := 1
			if c.refused {
				wantBuilt = 0
			}
			if built := devices.starts() - starts; built != wantBuilt {
				t.Fatalf("%s open of a held proxy built %d devices, want %d", c.path, built, wantBuilt)
			}
		}
	})
}

// The held proxy's HTTP refusal is answered 502 at once, with the retry time
// in its body: the http proxy retries any other dial error until its 30 s
// connect budget ends, and a retry that soon would only be refused again. It
// costs the admission alone: no construction, no database access.
func TestHttpConnectOfAHeldProxyIsAnswered502AtOnce(t *testing.T) {
	configureHttpBudgetTest(t)
	settings := unusedReopenTestManagerSettings()
	synctest.Test(t, func(t *testing.T) {
		f := newUnusedReopenTestFixture(t, settings)
		f.hold(t)

		requestCtx := server.WithoutPostgres(context.Background())
		client, accepted := net.Pipe()
		defer client.Close()
		request := httptest.NewRequestWithContext(requestCtx, http.MethodConnect, "https://target.example:443", nil)
		request.RemoteAddr = "192.0.2.1:1234"
		request.Header.Set("Proxy-Authorization", httpConnectTestBasic(f.proxyId))
		start := time.Now()
		handled := make(chan struct{})
		go func() {
			defer close(handled)
			f.core.ServeHTTP(&httpBudgetTestHijacker{ResponseRecorder: httptest.NewRecorder(), connection: accepted}, request)
		}()
		response, err := http.ReadResponse(bufio.NewReader(client), request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		<-handled
		if response.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "Retry in 30s") {
			t.Fatalf("answered %d %q, want 502 asking for a retry in 30s", response.StatusCode, body)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("answered after %s, want at once", waited)
		}
		if f.devices.starts() != f.manager.settings.UnusedReopen.Limit {
			t.Fatal("the refused CONNECT started a construction")
		}
		if attempts := server.PacketPostgresAttempts(requestCtx) + server.PacketPostgresAttempts(f.manager.ctx); attempts != 0 {
			t.Fatalf("the refused CONNECT made %d database attempts, want none", attempts)
		}
	})
}

// The held proxy's SOCKS refusal reaches the client as reply 4, host
// unreachable, the reply of a device with no route: the client signs in, as
// before, and its CONNECT is refused without a construction.
func TestSocksConnectOfAHeldProxyIsAnsweredHostUnreachable(t *testing.T) {
	configureHttpBudgetTest(t)
	settings := unusedReopenTestManagerSettings()
	synctest.Test(t, func(t *testing.T) {
		manager := newUnusedReopenTestManager(t, settings)
		proxyId := server.NewId()
		seedHttpConnectTestLock(manager, proxyId, true)
		window := newLazyOpenTestWindow()
		window.addExit()
		devices := newLazyOpenTestDevices(t, manager, window)
		for range manager.settings.UnusedReopen.Limit {
			manager.unusedReopens.closedUnused(proxyId, time.Now())
		}
		core := (&socks5Server{ctx: manager.ctx, settings: DefaultProxySettings(), proxyDeviceManager: manager}).newSocksProxy()
		client, stop := serveSocksAdmissionTest(manager.ctx, core)
		if rep := socksAdmissionTestConnect(t, client, proxyId); rep != 4 {
			t.Fatalf("CONNECT reply %d, want 4 (host unreachable)", rep)
		}
		client.Close()
		stop()
		synctest.Wait()
		if devices.starts() != 0 {
			t.Fatalf("the refused sign-in and CONNECT started %d constructions", devices.starts())
		}
	})
}

// Each request a held proxy refuses counts once, as its one admission outcome
// with the reason unused_reopen: an HTTP CONNECT as refused, however soon its
// client asks again, and a SOCKS CONNECT as dial_failed, while the refused
// start of the device at its sign-in counts nothing.
func TestUnusedReopenRefusalsCountOneAdmissionOutcomeEach(t *testing.T) {
	configureHttpBudgetTest(t)
	settings := unusedReopenTestManagerSettings()
	const refusals = 3
	deltas := proxyAdmissionTestDeltas(t, []map[string]string{
		{"protocol": "http"},
		{"protocol": "http", "outcome": "refused", "reason": proxyDialReasonUnusedReopen},
		{"protocol": "socks"},
		{"protocol": "socks", "outcome": "dial_failed", "reason": proxyDialReasonUnusedReopen},
	}, func() {
		synctest.Test(t, func(t *testing.T) {
			manager := newUnusedReopenTestManager(t, settings)
			proxyId := server.NewId()
			seedHttpConnectTestLock(manager, proxyId, true)
			window := newLazyOpenTestWindow()
			window.addExit()
			devices := newLazyOpenTestDevices(t, manager, window)
			for range manager.settings.UnusedReopen.Limit {
				manager.unusedReopens.closedUnused(proxyId, time.Now())
			}
			httpCore := newHttpConnectTestProxy(manager)
			for range refusals {
				responseDone, handlerDone := startHttpBudgetTestConnect(t, httpCore, proxyId)
				if code := <-responseDone; code != http.StatusBadGateway {
					t.Errorf("status %d, want 502", code)
				}
				<-handlerDone
				time.Sleep(time.Second)
			}
			socksCore := (&socks5Server{ctx: manager.ctx, settings: DefaultProxySettings(), proxyDeviceManager: manager}).newSocksProxy()
			client, stop := serveSocksAdmissionTest(manager.ctx, socksCore)
			if rep := socksAdmissionTestConnect(t, client, proxyId); rep != 4 {
				t.Errorf("CONNECT reply %d, want 4 (host unreachable)", rep)
			}
			client.Close()
			stop()
			synctest.Wait()
			if devices.starts() != 0 {
				t.Errorf("the refused requests started %d constructions", devices.starts())
			}
		})
	})
	if deltas[0] != refusals || deltas[1] != refusals || deltas[2] != 1 || deltas[3] != 1 {
		t.Fatalf("%d refused CONNECTs and one refused SOCKS CONNECT counted %v http outcomes (%v refused/unused_reopen) and %v socks (%v dial_failed/unused_reopen); want each request counted once", refusals, deltas[0], deltas[1], deltas[2], deltas[3])
	}
}

// The control api's warmup of a held proxy is answered 503 with Retry-After.
func TestWarmupOfAHeldProxyIsAnswered503WithRetryAfter(t *testing.T) {
	configureHttpBudgetTest(t)
	manager := newUnusedReopenTestManager(t, unusedReopenTestManagerSettings())
	proxyId := server.NewId()
	window := newLazyOpenTestWindow()
	window.addExit()
	devices := newLazyOpenTestDevices(t, manager, window)
	for range manager.settings.UnusedReopen.Limit {
		manager.unusedReopens.closedUnused(proxyId, time.Now())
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
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "30" {
		t.Fatalf("warmup answered %d, Retry-After %q; want 503 and 30", w.Code, w.Header().Get("Retry-After"))
	}
	if devices.starts() != 0 {
		t.Fatal("the refused warmup started a construction")
	}
}

// The cost of a held proxy's refusal on the HTTP path: the production dial
// callback's admission (the signed credential, the cached ip lock, the plan)
// and the record's lookup. No device, registration or database access.
func BenchmarkHttpConnectOfAHeldProxy(b *testing.B) {
	b.Cleanup(server.Vault.PushSimpleResource("proxy.yml", []byte("secrets:\n  - synthetic-connect-budget-secret\n")))
	b.Cleanup(server.Config.PushSimpleResource("pro.yml", []byte("enforce_features: false\nfree:\n  data: 1GiB\n  data_period: 1h\npro:\n  data: 1GiB\n  data_period: 1h\nreferral:\n  bonus_per_referral: 1GiB\n  period: 1h\ndata_code:\n  duration: 1h\n")))
	disableHttpConnectTestPlanEnforcement(b)
	manager := newUnusedReopenTestManager(b, unusedReopenTestManagerSettings())
	manager.proxyDeviceBuilder = func(server.Id) (*ProxyDevice, error) {
		b.Fatal("a held proxy's open built a device")
		return nil, nil
	}
	proxyId := server.NewId()
	seedHttpConnectTestLock(manager, proxyId, true)
	for range manager.settings.UnusedReopen.Limit {
		manager.unusedReopens.closedUnused(proxyId, time.Now())
	}
	core := newHttpConnectTestProxy(manager)
	r := httptest.NewRequest(http.MethodConnect, "https://192.0.2.10:443", nil)
	r.RemoteAddr = "192.0.2.1:1234"
	r.Header.Set("Proxy-Authorization", httpConnectTestBasic(proxyId))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := core.ConnectDialContextWithRequest(manager.ctx, r, "tcp", "192.0.2.10:443"); !unusedReopenTestRefused(err) {
			b.Fatalf("open = %v, want the refusal", err)
		}
	}
	if attempts := server.PacketPostgresAttempts(manager.ctx); attempts != 0 {
		b.Fatalf("%d database attempts, want none", attempts)
	}
}
