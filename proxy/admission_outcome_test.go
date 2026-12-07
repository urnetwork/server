package proxy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect"
	proxylib "github.com/urnetwork/proxy"
	"github.com/urnetwork/server"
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
