package proxy

import (
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// A family of its own on a clock the test sets, and the test's reader of it.
func newDialPayersTest(t *testing.T) (*proxyDialPayers, *prometheus.Registry, *time.Time) {
	t.Helper()
	now := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	registry := prometheus.NewPedanticRegistry()
	return newProxyDialPayers(registry, func() time.Time { return now }), registry, &now
}

// The published requests of one protocol, as (admitted, timeout, dial_failed)
// of the largest payer and of the others.
func dialPayersTestRequests(t *testing.T, registry *prometheus.Registry, protocol string) (largest [3]float64, others [3]float64) {
	t.Helper()
	families := gatherProxyMetricFamilies(t, registry)
	for i, outcome := range dialPayerOutcomes {
		largest[i] = proxyMetricValue(t, families, "urnetwork_proxy_payer_requests_total", map[string]string{"protocol": protocol, "payers": "largest", "outcome": outcome})
		others[i] = proxyMetricValue(t, families, "urnetwork_proxy_payer_requests_total", map[string]string{"protocol": protocol, "payers": "others", "outcome": outcome})
	}
	return
}

func dialPayersTestFailing(t *testing.T, registry *prometheus.Registry, protocol string) float64 {
	t.Helper()
	return proxyMetricValue(t, gatherProxyMetricFamilies(t, registry), "urnetwork_proxy_failing_payers", map[string]string{"protocol": protocol})
}

func recordDialPayerTest(dialPayers *proxyDialPayers, payer *server.Id, outcome string, count int) {
	for range count {
		dialPayers.record("http", payer, outcome)
	}
}

// One payer whose destinations do not answer has 60 of a window's 64 failed
// dials. The success rate of all requests falls to 61%, and that of the
// others, with the payer's own admitted requests left out too, stays at 95%.
func TestDialPayersLeaveOneFailingPayerOutWhole(t *testing.T) {
	dialPayers, registry, now := newDialPayersTest(t)
	failing, busy, small, healthy := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	recordDialPayerTest(dialPayers, &failing, "timeout", 58)
	recordDialPayerTest(dialPayers, &failing, "dial_failed", 2)
	recordDialPayerTest(dialPayers, &failing, "admitted", 24)
	recordDialPayerTest(dialPayers, &busy, "admitted", 70)
	recordDialPayerTest(dialPayers, &busy, "timeout", 3)
	recordDialPayerTest(dialPayers, &small, "timeout", 1)
	recordDialPayerTest(dialPayers, &healthy, "admitted", 6)
	// no part of a success rate
	recordDialPayerTest(dialPayers, &healthy, "client_gone", 100)
	recordDialPayerTest(dialPayers, &healthy, "refused", 100)

	*now = now.Add(proxyDialPayersWindow)
	largest, others := dialPayersTestRequests(t, registry, "http")
	if want := [3]float64{24, 58, 2}; largest != want {
		t.Errorf("the largest payer's requests = %v, want %v", largest, want)
	}
	if want := [3]float64{76, 4, 0}; others != want {
		t.Errorf("the others' requests = %v, want %v", others, want)
	}
	if got := dialPayersTestFailing(t, registry, "http"); got != 3 {
		t.Errorf("%v failing payers, want 3", got)
	}
	if largest, others := dialPayersTestRequests(t, registry, "socks"); largest != [3]float64{} || others != [3]float64{} {
		t.Errorf("the HTTP requests also counted as SOCKS: %v and %v", largest, others)
	}
}

// A fault that reaches every payer lowers the others' success rate as it
// lowers the rate of all requests: leaving one payer out hides none of it.
func TestDialPayersShowAFaultOfEveryPayer(t *testing.T) {
	dialPayers, registry, now := newDialPayersTest(t)
	for range 20 {
		payer := server.NewId()
		recordDialPayerTest(dialPayers, &payer, "admitted", 5)
		recordDialPayerTest(dialPayers, &payer, "timeout", 5)
	}
	*now = now.Add(proxyDialPayersWindow)
	_, others := dialPayersTestRequests(t, registry, "http")
	if want := [3]float64{95, 95, 0}; others != want {
		t.Errorf("the others' requests = %v, want %v", others, want)
	}
	if got := dialPayersTestFailing(t, registry, "http"); got != 20 {
		t.Errorf("%v failing payers, want 20", got)
	}
}

// Of payers with as many failed dials, the one with more admitted requests is
// the largest, whichever the map gives first. A window without a failed dial
// has no largest payer.
func TestDialPayersLargestIsDeterministic(t *testing.T) {
	for range 20 {
		dialPayers, registry, now := newDialPayersTest(t)
		for admitted := range 8 {
			payer := server.NewId()
			recordDialPayerTest(dialPayers, &payer, "timeout", 2)
			recordDialPayerTest(dialPayers, &payer, "admitted", admitted)
		}
		*now = now.Add(proxyDialPayersWindow)
		if largest, _ := dialPayersTestRequests(t, registry, "http"); largest != [3]float64{7, 2, 0} {
			t.Fatalf("the largest payer's requests = %v, want [7 2 0]", largest)
		}
	}

	dialPayers, registry, now := newDialPayersTest(t)
	payer := server.NewId()
	recordDialPayerTest(dialPayers, &payer, "admitted", 9)
	*now = now.Add(proxyDialPayersWindow)
	largest, others := dialPayersTestRequests(t, registry, "http")
	if largest != [3]float64{} || others != [3]float64{9, 0, 0} {
		t.Errorf("a window without a failed dial published %v and %v, want its 9 requests as the others'", largest, others)
	}
}

// A window is published once, when it has ended, and its payers are forgotten:
// each window has its own largest payer. The gauge reads the last completed
// window, so a payer that stopped failing leaves it.
func TestDialPayersPublishEachWindowOnce(t *testing.T) {
	dialPayers, registry, now := newDialPayersTest(t)
	first, second := server.NewId(), server.NewId()
	recordDialPayerTest(dialPayers, &first, "timeout", 5)
	recordDialPayerTest(dialPayers, &second, "timeout", 1)
	*now = now.Add(proxyDialPayersWindow - time.Second)
	if largest, others := dialPayersTestRequests(t, registry, "http"); largest != [3]float64{} || others != [3]float64{} {
		t.Fatalf("an open window published %v and %v", largest, others)
	}
	if family := gatherProxyMetricFamilies(t, registry)["urnetwork_proxy_failing_payers"]; family != nil {
		t.Fatalf("no window has completed, and the failing payers read %v", family.Metric)
	}

	// the next window's first request closes this one
	*now = now.Add(time.Second)
	recordDialPayerTest(dialPayers, &second, "timeout", 3)
	recordDialPayerTest(dialPayers, &first, "timeout", 1)
	for range 2 {
		largest, others := dialPayersTestRequests(t, registry, "http")
		if largest != [3]float64{0, 5, 0} || others != [3]float64{0, 1, 0} {
			t.Fatalf("the first window published %v and %v, want 5 and 1 timeouts", largest, others)
		}
	}
	*now = now.Add(proxyDialPayersWindow)
	largest, others := dialPayersTestRequests(t, registry, "http")
	if largest != [3]float64{0, 8, 0} || others != [3]float64{0, 2, 0} {
		t.Fatalf("two windows published %v and %v, want 5+3 and 1+1 timeouts", largest, others)
	}
	if got := dialPayersTestFailing(t, registry, "http"); got != 2 {
		t.Fatalf("%v failing payers, want 2", got)
	}

	// the window that has just completed had no request
	recordDialPayerTest(dialPayers, &first, "timeout", 1)
	*now = now.Add(2 * proxyDialPayersWindow)
	if got := dialPayersTestFailing(t, registry, "http"); got != 0 {
		t.Fatalf("%v failing payers after an empty window, want 0", got)
	}
	if largest, _ := dialPayersTestRequests(t, registry, "http"); largest != [3]float64{0, 9, 0} {
		t.Fatalf("the window before the empty one was lost: %v", largest)
	}
}

// The payers a window holds are bounded. A payer past the bound and a request
// with no known payer count among the others, so no request is lost.
func TestDialPayersAreBounded(t *testing.T) {
	dialPayers, registry, now := newDialPayersTest(t)
	dialPayers.maxEntries = 2
	first := server.NewId()
	recordDialPayerTest(dialPayers, &first, "timeout", 2)
	for range 100 {
		payer := server.NewId()
		recordDialPayerTest(dialPayers, &payer, "timeout", 1)
	}
	recordDialPayerTest(dialPayers, &first, "timeout", 1)
	recordDialPayerTest(dialPayers, nil, "timeout", 7)
	if held := len(dialPayers.protocolDialPayers["http"].payerCounts); held != 2 {
		t.Fatalf("a window bounded to 2 payers holds %d", held)
	}
	*now = now.Add(proxyDialPayersWindow)
	largest, others := dialPayersTestRequests(t, registry, "http")
	if largest != [3]float64{0, 3, 0} || others != [3]float64{0, 107, 0} {
		t.Errorf("published %v and %v, want 3 and 107 timeouts", largest, others)
	}
}

// Every label value is one of a fixed set, whatever payers were counted.
func TestDialPayersNameNoPayer(t *testing.T) {
	dialPayers, registry, now := newDialPayersTest(t)
	for range 50 {
		payer := server.NewId()
		recordDialPayerTest(dialPayers, &payer, "timeout", 1)
	}
	*now = now.Add(proxyDialPayersWindow)
	allowed := map[string]map[string]bool{
		"protocol": {"http": true, "socks": true},
		"payers":   {"largest": true, "others": true},
		"outcome":  {"admitted": true, "timeout": true, "dial_failed": true},
	}
	series := 0
	for name, family := range gatherProxyMetricFamilies(t, registry) {
		for _, metric := range family.Metric {
			series += 1
			for _, label := range metric.Label {
				if !allowed[label.GetName()][label.GetValue()] {
					t.Errorf("%s has the label %s=%q", name, label.GetName(), label.GetValue())
				}
			}
		}
	}
	if series != 14 {
		t.Errorf("%d series, want 14", series)
	}
}

// Has the manager count its payers in a registry of the test's own, on the
// bubble's clock, and build each proxy's device for its payer: one whose
// every dial fails, or one that dials.
func configureDialPayersTestManager(t *testing.T, manager *ProxyDeviceManager, payers map[server.Id]server.Id, failing map[server.Id]bool) *prometheus.Registry {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	manager.dialPayers = newProxyDialPayers(registry, time.Now)
	window := newLazyOpenTestWindow()
	window.addExit()
	var dials atomic.Int32
	buildFailing := failingDialTestDevices(manager, window, &dials)
	buildDialing := newLazyOpenTestDevices(t, manager, window).build
	manager.proxyDeviceBuilder = func(proxyId server.Id) (*ProxyDevice, error) {
		build := buildDialing
		if failing[proxyId] {
			build = buildFailing
		}
		device, err := build(proxyId)
		if err == nil {
			payer := payers[proxyId]
			device.networkId = &payer
		}
		return device, err
	}
	return registry
}

// CONNECTs through the production handler count for the network that pays for
// their proxy: a customer's two proxies, whose dials time out, are one payer,
// and the largest.
func TestHttpConnectsCountForTheirPayer(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		manager := newHttpConnectTestManager(t)
		failingPayer, otherPayer := server.NewId(), server.NewId()
		failingA, failingB, otherFailing, otherDialing := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		registry := configureDialPayersTestManager(t, manager,
			map[server.Id]server.Id{failingA: failingPayer, failingB: failingPayer, otherFailing: otherPayer, otherDialing: otherPayer},
			map[server.Id]bool{failingA: true, failingB: true, otherFailing: true},
		)
		core := newHttpConnectTestProxy(manager)
		connect := func(proxyId server.Id, want int) {
			t.Helper()
			seedHttpConnectTestLock(manager, proxyId, true)
			client, handlerDone := startAdmissionTestConnect(t, core, proxyId)
			if code := readAdmissionTestStatus(t, client); code != want {
				t.Errorf("status %d, want %d", code, want)
			}
			client.Close()
			<-handlerDone
		}
		connect(failingA, http.StatusGatewayTimeout)
		connect(failingB, http.StatusGatewayTimeout)
		connect(otherFailing, http.StatusGatewayTimeout)
		connect(otherDialing, http.StatusOK)

		time.Sleep(proxyDialPayersWindow)
		largest, others := dialPayersTestRequests(t, registry, "http")
		if largest != [3]float64{0, 2, 0} || others != [3]float64{1, 1, 0} {
			t.Errorf("published %v and %v, want the failing payer's 2 timeouts as the largest and 1 admitted and 1 timeout of the other", largest, others)
		}
		if got := dialPayersTestFailing(t, registry, "http"); got != 2 {
			t.Errorf("%v failing payers, want 2", got)
		}
	})
}

// SOCKS dials count for their payer, apart from the HTTP requests.
func TestSocksConnectsCountForTheirPayer(t *testing.T) {
	configureHttpBudgetTest(t)
	synctest.Test(t, func(t *testing.T) {
		manager := newHttpConnectTestManager(t)
		failing, dialing := server.NewId(), server.NewId()
		registry := configureDialPayersTestManager(t, manager,
			map[server.Id]server.Id{failing: server.NewId(), dialing: server.NewId()},
			map[server.Id]bool{failing: true},
		)
		core := (&socks5Server{ctx: manager.ctx, settings: DefaultProxySettings(), proxyDeviceManager: manager}).newSocksProxy()
		for _, proxyId := range []server.Id{failing, dialing} {
			seedHttpConnectTestLock(manager, proxyId, true)
			client, stop := serveSocksAdmissionTest(manager.ctx, core)
			if rep := socksAdmissionTestConnect(t, client, proxyId); (rep != 0) != (proxyId == failing) {
				t.Errorf("a dial answered %d", rep)
			}
			client.Close()
			stop()
		}

		time.Sleep(proxyDialPayersWindow)
		largest, others := dialPayersTestRequests(t, registry, "socks")
		if largest != [3]float64{0, 0, 1} || others != [3]float64{1, 0, 0} {
			t.Errorf("published %v and %v, want 1 failed dial and 1 admitted", largest, others)
		}
		if largest, others := dialPayersTestRequests(t, registry, "http"); largest != [3]float64{} || others != [3]float64{} {
			t.Errorf("the SOCKS dials also counted as HTTP: %v and %v", largest, others)
		}
	})
}

// A request whose device never opened has no known payer, and still counts.
func TestProxyPayerNeedsAnInstalledDevice(t *testing.T) {
	manager := newHttpConnectTestManager(t)
	if payer := manager.proxyPayer(server.NewId()); payer != nil {
		t.Errorf("a proxy without a device has the payer %v", payer)
	}
}
