// Keeps cold admission reads inside the connection budget, including raised
// database cancellation and a canceled read that returns an empty result.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	proxylib "github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// An uncached caller lock belongs to the CONNECT's budget, not the manager.
func TestHttpConnectBudgetIncludesCallerAdmission(t *testing.T) {
	testHttpConnectAdmissionBudget(t, false)
}

// An uncached plan lookup has the same deadline and must not become a 403.
func TestHttpConnectBudgetIncludesPlanAdmission(t *testing.T) {
	testHttpConnectAdmissionBudget(t, true)
}

// The selected reader blocks at the actual callback boundary, without using
// Redis or PostgreSQL. Both model return conventions preserve cancellation.
func testHttpConnectAdmissionBudget(t *testing.T, plan bool) {
	t.Helper()
	configureHttpBudgetTest(t)
	for _, raise := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			manager := newHttpConnectTestManager(t)
			proxyId, siblingId := server.NewId(), server.NewId()
			entered, release := make(chan struct{}), make(chan struct{})
			releaseRead := sync.OnceFunc(func() { close(release) })
			defer releaseRead()
			wait := func(ctx context.Context) {
				close(entered)
				select {
				case <-ctx.Done():
				case <-release:
				}
				if raise {
					server.Raise(fmt.Errorf("synthetic admission read: %w", ctx.Err()))
				}
			}
			manager.proxyDeviceConfigReader = func(ctx context.Context, id server.Id) *model.ProxyDeviceConfig {
				if !plan && id == proxyId {
					wait(ctx)
					return nil
				}
				return &model.ProxyDeviceConfig{}
			}
			manager.proxyFeatureReader = func(ctx context.Context, id server.Id, _ string) bool {
				if plan && id == proxyId {
					wait(ctx)
					return false
				}
				return true
			}
			if plan {
				seedHttpConnectTestLock(manager, proxyId, true)
			}
			var builds atomic.Int32
			manager.proxyDeviceBuilder = func(server.Id) (*ProxyDevice, error) {
				builds.Add(1)
				return nil, fmt.Errorf("unexpected construction after canceled admission")
			}
			core := newHttpConnectTestProxy(manager)
			core.Settings().ProxyConnectBudget = time.Second
			responseDone, handlerDone := startHttpBudgetTestConnect(t, core, proxyId)
			<-entered
			callerAddr := netip.MustParseAddr("192.0.2.1")
			if err := manager.checkCallerWithContext(manager.ctx, siblingId, callerAddr); err != nil {
				t.Fatal(err)
			}
			if err := manager.checkFeature(manager.ctx, siblingId, model.FeatureHttpsProxy); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Second)
			synctest.Wait()
			select {
			case code := <-responseDone:
				if code != http.StatusGatewayTimeout {
					t.Errorf("raise=%t: canceled admission returned %d, want 504", raise, code)
				}
			default:
				t.Errorf("raise=%t: admission outlived the CONNECT budget", raise)
			}
			releaseRead()
			<-handlerDone
			if builds.Load() != 0 || manager.ctx.Err() != nil {
				t.Error("canceled admission started setup or canceled its shared owner")
			}
			if !plan && manager.lockCache.get(proxyId, time.Now()).found {
				t.Error("canceled caller lookup published a false missing-proxy cache entry")
			}
			stats := core.Stats()
			if stats.ConnectTimeouts != 1 || stats.DialRefusedForbidden != 0 || stats.DialRefusedUnknownProxy != 0 {
				t.Errorf("raise=%t: cancellation changed authorization: %+v", raise, stats)
			}
		})
	}
}

// The SOCKS callback has no request context, so its authorization reads use
// the listener's configured setup budget instead of waiting for server exit.
func TestSocksAdmissionReadUsesSetupBudget(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		manager := newHttpConnectTestManager(t)
		proxyId := server.NewId()
		entered := make(chan struct{})
		manager.proxyFeatureReader = func(ctx context.Context, _ server.Id, _ string) bool {
			close(entered)
			<-ctx.Done()
			server.Raise(ctx.Err())
			return false
		}
		settings := DefaultProxySettings()
		settings.ProxyConnectBudget = time.Second
		core := (&socks5Server{ctx: manager.ctx, settings: settings, proxyDeviceManager: manager}).newSocksProxy()
		result := make(chan bool, 1)
		go func() { result <- core.ValidUser(model.SignProxyId(proxyId), "synthetic", "192.0.2.1:1234") }()
		<-entered
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case valid := <-result:
			if valid {
				t.Error("canceled admission authenticated a SOCKS client")
			}
		default:
			t.Fatal("SOCKS authorization outlived its setup budget")
		}
		if manager.ctx.Err() != nil {
			t.Fatal("SOCKS admission canceled its manager")
		}
	})
}

// A SOCKS dial passes its bounded setup context through the same manager API.
func TestSocksConnectBudgetIncludesDeviceCreation(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		manager := newHttpConnectTestManager(t)
		proxyId := server.NewId()
		entered, release := make(chan struct{}), make(chan struct{})
		releaseBuild := sync.OnceFunc(func() { close(release) })
		defer releaseBuild()
		manager.proxyDeviceBuilder = func(server.Id) (*ProxyDevice, error) {
			close(entered)
			<-release
			return nil, errors.New("synthetic construction failure")
		}
		settings := DefaultProxySettings()
		settings.ProxyConnectBudget = time.Second
		core := (&socks5Server{ctx: manager.ctx, settings: settings, proxyDeviceManager: manager}).newSocksProxy()
		request := &proxylib.Request{
			AuthContext: &proxylib.AuthContext{Payload: map[string]string{"username": model.SignProxyId(proxyId)}},
			DestAddr:    &proxylib.AddrSpec{FQDN: "target.example", Port: 443},
		}
		result := make(chan error, 1)
		go func() {
			_, err := core.ConnectDialWithRequest(manager.ctx, request, "tcp", "target.example:443")
			result <- err
		}()
		<-entered
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case err := <-result:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("SOCKS setup returned %v, want deadline exceeded", err)
			}
		default:
			t.Error("SOCKS construction outlived its setup budget")
		}
		if manager.ctx.Err() != nil {
			t.Error("SOCKS setup canceled its manager")
		}
		releaseBuild()
	})
}

// A request that ran out of time while a check waited raises its deadline out
// of the check's reads: the caller check, the plan check and the pinned
// provider check each count it and return it, without the unexpected-error
// report that filled the log with a stack for each waiting request. A read that
// fails otherwise after the deadline is no deadline.
func TestProxyChecksCountARequestsEndedDeadline(t *testing.T) {
	configureHttpBudgetTest(t)
	recovered := func() float64 {
		return proxyMetricValue(t, gatherProxyMetricFamilies(t, prometheus.DefaultGatherer), "urnetwork_request_deadlines_recovered_total", nil)
	}
	manager := newHttpConnectTestManager(t)
	pinnedId := server.NewId()
	exitClientId := server.NewId()
	manager.lockCache.put(pinnedId, proxyLockEntry{found: true, pinnedExitClientId: &exitClientId, expiry: time.Now().Add(time.Hour)}, time.Now())
	ended, cancel := context.WithDeadline(manager.ctx, time.Unix(0, 0))
	defer cancel()
	callerAddr := netip.MustParseAddr("192.0.2.1")
	for _, c := range []struct {
		name    string
		failure error
		counted float64
	}{
		{"the deadline", fmt.Errorf("synthetic read: %w", context.DeadlineExceeded), 1},
		{"another failure", errors.New("synthetic read failure"), 0},
	} {
		// a check reads the context before it starts; the deadline ends in the read
		reading := &endingDeadlineTestContext{Context: ended}
		raise := func() {
			reading.ended.Store(true)
			server.Raise(c.failure)
		}
		manager.proxyDeviceConfigReader = func(context.Context, server.Id) *model.ProxyDeviceConfig { raise(); return nil }
		manager.proxyFeatureReader = func(context.Context, server.Id, string) bool { raise(); return false }
		manager.pinnedExitOfflineReader = func(context.Context, server.Id) (bool, error) { raise(); return false, nil }
		for name, check := range map[string]func() error{
			"caller":          func() error { return manager.checkCallerWithContext(reading, server.NewId(), callerAddr) },
			"plan":            func() error { return manager.checkFeature(reading, server.NewId(), model.FeatureSocksProxy) },
			"pinned provider": func() error { return manager.checkPinnedExit(reading, pinnedId) },
		} {
			reading.ended.Store(false)
			before := recovered()
			if err := check(); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: the %s check returned %v, want the request's deadline", c.name, name, err)
			}
			if got := recovered() - before; got != c.counted {
				t.Errorf("%s: the %s check counted %v ended deadlines, want %v", c.name, name, got, c.counted)
			}
		}
	}
}

// A context whose deadline ends when the test says so.
type endingDeadlineTestContext struct {
	context.Context
	ended atomic.Bool
}

func (self *endingDeadlineTestContext) Err() error {
	if self.ended.Load() {
		return context.DeadlineExceeded
	}
	return nil
}
