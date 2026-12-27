package loopbackpprof

// The loopback pprof listener (listener.go): what it binds, serves and
// refuses, each service's port gauge and kill switch, and its bounds. Each
// service's start that serves it has its own test (connect/run.go,
// api/run.go, taskworker/run.go, cli/proxy/main.go).

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/push"

	"github.com/urnetwork/server/v2026"
)

// A connect listener publishing in a registry of its own, closed at the
// test's end.
func testPprofListener(t *testing.T, settings *Settings) (*Listener, *prometheus.Registry) {
	t.Helper()
	return testPprofServiceListener(t, Connect, settings)
}

// A listener of service publishing in a registry of its own, closed at the
// test's end.
func testPprofServiceListener(t *testing.T, service *Service, settings *Settings) (*Listener, *prometheus.Registry) {
	t.Helper()
	registry := prometheus.NewRegistry()
	listener, err := New(service, settings, registry)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(listener.Close)
	return listener, registry
}

// A request of path on the loopback port, on a connection of its own: the
// status and the body. A transport failure is status 0.
func testPprofRequest(method string, port int, path string) (int, http.Header, []byte) {
	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		// a hang guard: no request here waits on time
		Timeout: 60 * time.Second,
	}
	request, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
	if err != nil {
		return 0, nil, nil
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, nil
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, nil, nil
	}
	return response.StatusCode, response.Header, body
}

// A GET of path on the listener: the status and the body.
func testPprofGet(listener *Listener, path string) (int, []byte) {
	status, _, body := testPprofRequest(http.MethodGet, listener.address.Port, path)
	return status, body
}

// The protobuf of a gzipped profile, as runtime/pprof writes it.
func testPprofProto(body []byte) ([]byte, bool) {
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, false
	}
	decoded, err := io.ReadAll(reader)
	return decoded, err == nil && 0 < len(decoded)
}

// The connect port gauge's value in the registry, or 0 without one.
func testPprofPort(t *testing.T, gatherer prometheus.Gatherer) int {
	t.Helper()
	return testPprofServicePort(t, Connect, gatherer)
}

// The service's port gauge's value in the registry, or 0 without one.
func testPprofServicePort(t *testing.T, service *Service, gatherer prometheus.Gatherer) int {
	t.Helper()
	families, err := gatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == service.PortGaugeName() {
			if len(family.Metric) != 1 || 0 < len(family.Metric[0].Label) {
				t.Fatalf("the port gauge has series %v, want one unlabeled", family.Metric)
			}
			return int(family.Metric[0].GetGauge().GetValue())
		}
	}
	return 0
}

// Whether a connection to address is accepted.
func testPprofAccepts(network string, address string) bool {
	conn, err := net.DialTimeout(network, address, 5*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// Whether this process's CPU profiler is free. Under go test -cpuprofile, as
// test.sh runs, the test binary holds it for the whole run, so every CPU
// profile the listener starts answers 409 and its wait never begins.
func testPprofCpuProfilerFree() bool {
	if err := pprof.StartCPUProfile(io.Discard); err != nil {
		return false
	}
	pprof.StopCPUProfile()
	return true
}

// Skips a test about the listener's own CPU profiles while the process's
// profiler is held elsewhere.
func testPprofRequireCpuProfiler(t *testing.T) {
	t.Helper()
	if !testPprofCpuProfilerFree() {
		t.Skip("this process's CPU profiler is held (go test -cpuprofile), so every CPU profile answers 409")
	}
}

// The first value from a CPU profile's wait hook, or the test fails: a hang
// guard, since a profile the listener refuses never begins its wait.
func testPprofAwaitWait[T any](t *testing.T, started <-chan T) T {
	t.Helper()
	select {
	case value := <-started:
		return value
	case <-time.After(30 * time.Second):
		t.Fatal("the CPU profile's wait never began")
	}
	var zero T
	return zero
}

// Every service's listener binds 127.0.0.1 on a port the kernel picks, and
// the port answers on no other address of the host: not ::1, not any address
// of the host's interfaces.
func TestLoopbackPprofBindsTheLoopbackOnly(t *testing.T) {
	interfaceAddresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, service := range Services() {
		listener, _ := testPprofServiceListener(t, service, DefaultSettings())
		if !listener.address.IP.Equal(net.IPv4(127, 0, 0, 1)) || listener.address.Port == 0 || listener.Port() != listener.address.Port {
			t.Fatalf("%s bound %s, want 127.0.0.1 on a picked port", service.Name(), listener.address)
		}
		port := strconv.Itoa(listener.Port())
		if !testPprofAccepts("tcp4", net.JoinHostPort("127.0.0.1", port)) {
			t.Fatalf("%s's loopback port refuses connections", service.Name())
		}
		if testPprofAccepts("tcp6", net.JoinHostPort("::1", port)) {
			t.Errorf("%s's port answers on ::1", service.Name())
		}
		for _, interfaceAddress := range interfaceAddresses {
			ipNet, ok := interfaceAddress.(*net.IPNet)
			// a link-local address needs a zone to dial
			if !ok || ipNet.IP.IsLoopback() || ipNet.IP.IsLinkLocalUnicast() {
				continue
			}
			if testPprofAccepts("tcp", net.JoinHostPort(ipNet.IP.String(), port)) {
				t.Errorf("%s's port answers on the host's address %s", service.Name(), ipNet.IP)
			}
		}
	}
}

// The address is fixed: IPv4's loopback on a picked port, as connect's
// listener has always bound. No environment variable names another: a
// service's variable set to an address turns its listener off, and neither
// it nor any other variable moves the listener off the loopback.
func TestLoopbackPprofAddressIsFixed(t *testing.T) {
	if listenNetwork != "tcp4" || listenAddress != "127.0.0.1:0" {
		t.Fatalf("the listener binds %s %s, want tcp4 127.0.0.1:0", listenNetwork, listenAddress)
	}
	for _, service := range Services() {
		for _, value := range []string{"0.0.0.0:6060", ":6060", "[::]:6060", "192.0.2.1:6060", "203.0.113.7", "::"} {
			t.Setenv(service.EnvName(), value)
			registry := prometheus.NewRegistry()
			listener, err := NewFromEnv(service, DefaultSettings(), registry)
			if listener != nil || err != nil {
				listener.Close()
				t.Fatalf("%s=%q started %v, %v; an address is not a true value", service.EnvName(), value, listener, err)
			}
			if published := testPprofServicePort(t, service, registry); published != 0 {
				t.Fatalf("%s=%q published port %d", service.EnvName(), value, published)
			}
		}
		t.Setenv(service.EnvName(), "1")
		for _, name := range []string{"PPROF_ADDR", "PPROF_ADDRESS", "PPROF_HOST", "PPROF_PORT", "HOST", "WARP_HOST"} {
			t.Setenv(name, "0.0.0.0")
		}
		listener, err := NewFromEnv(service, DefaultSettings(), prometheus.NewRegistry())
		if err != nil {
			t.Fatal(err)
		}
		if !listener.address.IP.Equal(net.IPv4(127, 0, 0, 1)) {
			t.Errorf("%s bound %s with wildcard addresses in the environment", service.Name(), listener.address)
		}
		listener.Close()
	}
}

// A listener whose address is not the loopback is refused: the guard after
// the bind refuses any wildcard, public, private or documentation address of
// either family, and an address that is not TCP.
func TestLoopbackPprofRefusesAListenerOffTheLoopback(t *testing.T) {
	for _, address := range []net.Addr{
		&net.TCPAddr{IP: net.IPv4zero, Port: 6060},
		&net.TCPAddr{IP: net.IPv6zero, Port: 6060},
		&net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 6060},
		&net.TCPAddr{IP: net.ParseIP("198.51.100.1"), Port: 6060},
		&net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 6060},
		&net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 6060},
		&net.TCPAddr{IP: net.ParseIP("fe80::1"), Port: 6060, Zone: "en0"},
		&net.TCPAddr{Port: 6060},
		&net.UnixAddr{Name: "/tmp/pprof.example.sock", Net: "unix"},
	} {
		if _, err := loopbackAddress(testPprofAddrListener{address: address}); err == nil {
			t.Errorf("a listener on %s passed the loopback guard", address)
		}
	}
	for _, address := range []net.Addr{
		&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 6060},
		&net.TCPAddr{IP: net.IPv6loopback, Port: 6060},
	} {
		if _, err := loopbackAddress(testPprofAddrListener{address: address}); err != nil {
			t.Errorf("a listener on the loopback %s was refused: %s", address, err)
		}
	}
}

// A listener that reports address and accepts nothing.
type testPprofAddrListener struct {
	address net.Addr
}

func (self testPprofAddrListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (self testPprofAddrListener) Close() error              { return nil }
func (self testPprofAddrListener) Addr() net.Addr            { return self.address }

// Each service publishes its own gauge, named for it, so the services of one
// host push their ports apart; two services' listeners publish side by side
// in one registry.
func TestLoopbackPprofPublishesEachServicesPort(t *testing.T) {
	names := map[string]bool{}
	registry := prometheus.NewRegistry()
	for _, service := range Services() {
		if want := "urnetwork_" + service.Name() + "_pprof_port"; service.PortGaugeName() != want {
			t.Errorf("%s publishes %s, want %s", service.Name(), service.PortGaugeName(), want)
		}
		if want := strings.ToUpper(service.Name()) + "_PPROF"; service.EnvName() != want {
			t.Errorf("%s's kill switch is %s, want %s", service.Name(), service.EnvName(), want)
		}
		if names[service.PortGaugeName()] {
			t.Errorf("two services publish %s", service.PortGaugeName())
		}
		names[service.PortGaugeName()] = true
		listener, err := New(service, DefaultSettings(), registry)
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		if published := testPprofServicePort(t, service, registry); published != listener.Port() {
			t.Errorf("%s published port %d, bound %d", service.Name(), published, listener.Port())
		}
	}
}

// The CPU profile and the four snapshots answer with their profiles, and a
// snapshot with debug=1 answers in text. The CPU profile's cases need the
// process's profiler, so they're left out while it's held elsewhere.
func TestLoopbackPprofServesTheChosenProfiles(t *testing.T) {
	settings := DefaultSettings()
	settings.cpuProfileWaitForTest = func(context.Context, time.Duration) time.Duration {
		// a real profile, stopped at once
		return 0
	}
	listener, _ := testPprofListener(t, settings)
	cpuProfilerFree := testPprofCpuProfilerFree()
	if !cpuProfilerFree {
		t.Log("this process's CPU profiler is held (go test -cpuprofile): the CPU profile's cases are left out")
	}
	for _, c := range []struct {
		path       string
		sampleType string
	}{
		{path: "/debug/pprof/profile", sampleType: "cpu"},
		{path: "/debug/pprof/profile?seconds=1", sampleType: "cpu"},
		{path: "/debug/pprof/heap", sampleType: "inuse_space"},
		{path: "/debug/pprof/heap?debug=0", sampleType: "inuse_space"},
		{path: "/debug/pprof/allocs", sampleType: "alloc_space"},
		{path: "/debug/pprof/mutex", sampleType: "contentions"},
		{path: "/debug/pprof/block", sampleType: "contentions"},
	} {
		if c.sampleType == "cpu" && !cpuProfilerFree {
			continue
		}
		status, header, body := testPprofRequest(http.MethodGet, listener.address.Port, c.path)
		if status != http.StatusOK || header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("GET %s answered %d %q, want 200 with a profile", c.path, status, header.Get("Content-Type"))
			continue
		}
		decoded, ok := testPprofProto(body)
		if !ok || !bytes.Contains(decoded, []byte(c.sampleType)) {
			t.Errorf("GET %s answered no profile of %s", c.path, c.sampleType)
		}
	}
	for _, path := range []string{"/debug/pprof/heap?debug=1", "/debug/pprof/allocs?debug=1"} {
		status, body := testPprofGet(listener, path)
		if status != http.StatusOK || !bytes.HasPrefix(body, []byte("heap profile:")) {
			t.Errorf("GET %s answered %d, want 200 with a text heap profile", path, status)
		}
	}
}

// goroutine, trace, cmdline, symbol, threadcreate and the index are 404, as
// is every other path; a served path answers only GET.
func TestLoopbackPprofServesNothingElse(t *testing.T) {
	listener, _ := testPprofListener(t, DefaultSettings())
	for _, path := range []string{
		"/debug/pprof/goroutine",
		"/debug/pprof/goroutine?debug=2",
		"/debug/pprof/trace",
		"/debug/pprof/trace?seconds=1",
		"/debug/pprof/cmdline",
		"/debug/pprof/symbol",
		"/debug/pprof/threadcreate",
		"/debug/pprof/",
		"/debug/pprof",
		"/debug/pprof/heap/",
		"/debug/pprof/HEAP",
		"/debug/pprof/x/../goroutine",
		"/",
		"/metrics",
		// no census without one in the settings
		"/debug/timercensus",
		"/debug/timercensus?seconds=1",
	} {
		if status, _ := testPprofGet(listener, path); status != http.StatusNotFound {
			t.Errorf("GET %s answered %d, want 404", path, status)
		}
	}
	for _, method := range []string{http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete} {
		for _, path := range []string{"/debug/pprof/profile", "/debug/pprof/heap"} {
			if status, _, _ := testPprofRequest(method, listener.address.Port, path); status != http.StatusMethodNotAllowed {
				t.Errorf("%s %s answered %d, want 405", method, path, status)
			}
		}
		if status, _, _ := testPprofRequest(method, listener.address.Port, "/debug/pprof/goroutine"); status != http.StatusNotFound {
			t.Errorf("%s /debug/pprof/goroutine answered %d, want 404", method, status)
		}
	}
}

// A snapshot takes only debug, 0 or 1: no delta (seconds), no forced GC.
func TestLoopbackPprofRefusesUnservedSnapshotParameters(t *testing.T) {
	listener, _ := testPprofListener(t, DefaultSettings())
	for _, path := range []string{
		"/debug/pprof/heap?seconds=30",
		"/debug/pprof/allocs?seconds=30",
		"/debug/pprof/mutex?seconds=30",
		"/debug/pprof/heap?gc=1",
		"/debug/pprof/heap?debug=2",
		"/debug/pprof/heap?debug=",
		"/debug/pprof/heap?debug=1&debug=1",
		"/debug/pprof/block?debug=1&seconds=30",
	} {
		if status, _ := testPprofGet(listener, path); status != http.StatusBadRequest {
			t.Errorf("GET %s answered %d, want 400", path, status)
		}
	}
}

// A CPU profile lasts its seconds, the default without them, and never more
// than the cap; a malformed seconds is refused before any profile starts. The
// profiled cases need the process's profiler, so they're left out while it's
// held elsewhere; the refusals and the cap's arithmetic don't.
func TestLoopbackPprofCapsCpuProfileSeconds(t *testing.T) {
	settings := DefaultSettings()
	waits := make(chan time.Duration, 1)
	settings.cpuProfileWaitForTest = func(_ context.Context, duration time.Duration) time.Duration {
		waits <- duration
		return 0
	}
	listener, _ := testPprofListener(t, settings)
	cpuProfilerFree := testPprofCpuProfilerFree()
	if !cpuProfilerFree {
		t.Log("this process's CPU profiler is held (go test -cpuprofile): the profiled cases are left out")
	}
	for _, c := range []struct {
		query    string
		duration time.Duration
	}{
		{query: "", duration: 30 * time.Second},
		{query: "?seconds=1", duration: 1 * time.Second},
		{query: "?seconds=30", duration: 30 * time.Second},
		{query: "?seconds=60", duration: 60 * time.Second},
		{query: "?seconds=61", duration: 60 * time.Second},
		{query: "?seconds=3600", duration: 60 * time.Second},
		{query: "?seconds=9223372036854775807", duration: 60 * time.Second},
	} {
		if !cpuProfilerFree {
			break
		}
		if status, _ := testPprofGet(listener, "/debug/pprof/profile"+c.query); status != http.StatusOK {
			t.Errorf("GET /debug/pprof/profile%s answered %d, want 200", c.query, status)
			continue
		}
		select {
		case duration := <-waits:
			if duration != c.duration {
				t.Errorf("GET /debug/pprof/profile%s profiled %s, want %s", c.query, duration, c.duration)
			}
		default:
			t.Errorf("GET /debug/pprof/profile%s answered without profiling", c.query)
		}
	}
	for _, query := range []string{
		"?seconds=0",
		"?seconds=-1",
		"?seconds=1.5",
		"?seconds=30s",
		"?seconds=",
		"?seconds=9223372036854775808",
		"?seconds=30&seconds=30",
		"?debug=1",
		"?gc=1",
	} {
		if status, _ := testPprofGet(listener, "/debug/pprof/profile"+query); status != http.StatusBadRequest {
			t.Errorf("GET /debug/pprof/profile%s answered %d, want 400", query, status)
		}
		select {
		case duration := <-waits:
			t.Errorf("GET /debug/pprof/profile%s profiled %s", query, duration)
		default:
		}
	}

	// the cap is the setting's, a fraction of a second included
	for seconds, duration := range map[int64]time.Duration{
		1: 1 * time.Second,
		2: 1500 * time.Millisecond,
	} {
		if got := cutSeconds(seconds, 1500*time.Millisecond); got != duration {
			t.Errorf("%d seconds under a 1.5 s cap profiles %s, want %s", seconds, got, duration)
		}
	}
}

// The port gauge carries the bound port, unlabeled, while the listener
// serves, and is withdrawn with the port when it closes.
func TestLoopbackPprofPublishesItsPortUntilClosed(t *testing.T) {
	registry := prometheus.NewRegistry()
	listener, err := New(Connect, DefaultSettings(), registry)
	if err != nil {
		t.Fatal(err)
	}
	port := listener.address.Port
	if published := testPprofPort(t, registry); published != port {
		t.Fatalf("the gauge carries %d, the listener bound %d", published, port)
	}
	// a second listener can't publish beside the first
	if second, err := New(Connect, DefaultSettings(), registry); err == nil {
		second.Close()
		t.Fatal("a second listener published its port in the same registry")
	}

	listener.Close()
	listener.Close()
	if published := testPprofPort(t, registry); published != 0 {
		t.Fatalf("the gauge carries %d after the listener closed", published)
	}
	if testPprofAccepts("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port))) {
		t.Fatal("the port accepts after the listener closed")
	}
	var absent *Listener
	absent.Close()
}

// The port gauge pushes under the stats push's grouping
// (server.StatsPushReservedLabelNames), as connect pushes it.
func TestLoopbackPprofPortPushesUnderStatsPushGrouping(t *testing.T) {
	_, registry := testPprofListener(t, DefaultSettings())
	pushServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer pushServer.Close()

	// the job is the push client's own label; every other reserved name groups
	pusher := push.New(pushServer.URL, "connect").Gatherer(registry)
	for _, labelName := range server.StatsPushReservedLabelNames() {
		if labelName != "job" {
			pusher = pusher.Grouping(labelName, "test")
		}
	}
	if err := pusher.Push(); err != nil {
		t.Fatal(err)
	}
}

// A service's variable (CONNECT_PPROF, PROXY_PPROF, API_PPROF,
// TASKWORKER_PPROF) unset or true serves; 0, false, or any other value binds
// and publishes nothing.
func TestLoopbackPprofKillSwitch(t *testing.T) {
	for value, want := range map[string]bool{
		"":      true,
		"1":     true,
		"true":  true,
		" 1 ":   true,
		"0":     false,
		"false": false,
		"off":   false,
		"no":    false,
		"2":     false,
	} {
		if enabled(value) != want {
			t.Errorf("%q enabled %t, want %t", value, !want, want)
		}
	}

	for _, service := range Services() {
		t.Setenv(service.EnvName(), "0")
		registry := prometheus.NewRegistry()
		listener, err := NewFromEnv(service, DefaultSettings(), registry)
		if listener != nil || err != nil {
			listener.Close()
			t.Fatalf("%s=0 started %v, %v", service.EnvName(), listener, err)
		}
		if published := testPprofServicePort(t, service, registry); published != 0 {
			t.Fatalf("%s=0 published port %d", service.EnvName(), published)
		}

		t.Setenv(service.EnvName(), "")
		listener, err = NewFromEnv(service, DefaultSettings(), registry)
		if err != nil {
			t.Fatal(err)
		}
		if published := testPprofServicePort(t, service, registry); published == 0 || published != listener.Port() {
			t.Fatalf("unset %s published port %d", service.EnvName(), published)
		}
		listener.Close()
	}
}

// Past MaxConcurrentRequestCount a request is refused at once, and served
// again once a place is free.
func TestLoopbackPprofRefusesRequestsBeyondItsCapacity(t *testing.T) {
	testPprofRequireCpuProfiler(t)
	settings := DefaultSettings()
	settings.MaxConcurrentRequestCount = 1
	started := make(chan struct{})
	release := make(chan struct{})
	settings.cpuProfileWaitForTest = func(context.Context, time.Duration) time.Duration {
		close(started)
		<-release
		return 0
	}
	listener, _ := testPprofListener(t, settings)

	cpuStatuses := make(chan int, 1)
	go func() {
		status, _ := testPprofGet(listener, "/debug/pprof/profile")
		cpuStatuses <- status
	}()
	testPprofAwaitWait(t, started)
	if status, _ := testPprofGet(listener, "/debug/pprof/heap"); status != http.StatusServiceUnavailable {
		t.Errorf("a snapshot during the one place's CPU profile answered %d, want 503", status)
	}
	close(release)
	if status := <-cpuStatuses; status != http.StatusOK {
		t.Errorf("the CPU profile answered %d, want 200", status)
	}
	if status, _ := testPprofGet(listener, "/debug/pprof/heap"); status != http.StatusOK {
		t.Errorf("a snapshot after the CPU profile answered %d, want 200", status)
	}
}

// The process runs one CPU profile at a time: a second is refused with 409
// while a snapshot is still served.
func TestLoopbackPprofRefusesASecondCpuProfile(t *testing.T) {
	testPprofRequireCpuProfiler(t)
	settings := DefaultSettings()
	settings.MaxConcurrentRequestCount = 3
	started := make(chan struct{})
	release := make(chan struct{})
	settings.cpuProfileWaitForTest = func(context.Context, time.Duration) time.Duration {
		close(started)
		<-release
		return 0
	}
	listener, _ := testPprofListener(t, settings)

	cpuStatuses := make(chan int, 1)
	go func() {
		status, _ := testPprofGet(listener, "/debug/pprof/profile")
		cpuStatuses <- status
	}()
	testPprofAwaitWait(t, started)
	if status, _ := testPprofGet(listener, "/debug/pprof/profile"); status != http.StatusConflict {
		t.Errorf("a second CPU profile answered %d, want 409", status)
	}
	if status, _ := testPprofGet(listener, "/debug/pprof/allocs"); status != http.StatusOK {
		t.Errorf("a snapshot during the CPU profile answered %d, want 200", status)
	}
	close(release)
	if status := <-cpuStatuses; status != http.StatusOK {
		t.Errorf("the first CPU profile answered %d, want 200", status)
	}
}

// While the process's profiler is held elsewhere, as go test -cpuprofile
// holds it, a CPU profile is refused with 409 at once, never begun and never
// stopping the other profile, and a snapshot is still served.
func TestLoopbackPprofRefusesACpuProfileWhileTheProcessProfilerIsHeld(t *testing.T) {
	if testPprofCpuProfilerFree() {
		// hold it here, as another profiler in the process would
		if err := pprof.StartCPUProfile(io.Discard); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pprof.StopCPUProfile)
	}
	settings := DefaultSettings()
	var waitCount atomic.Int32
	settings.cpuProfileWaitForTest = func(context.Context, time.Duration) time.Duration {
		waitCount.Add(1)
		return 0
	}
	listener, _ := testPprofListener(t, settings)

	if status, _ := testPprofGet(listener, "/debug/pprof/profile?seconds=1"); status != http.StatusConflict {
		t.Errorf("a CPU profile while the process's profiler is held answered %d, want 409", status)
	}
	if waitCount.Load() != 0 {
		t.Errorf("%d refused CPU profiles began their wait", waitCount.Load())
	}
	if testPprofCpuProfilerFree() {
		t.Error("the refused CPU profile stopped the profile that held the process's profiler")
	}
	if status, _ := testPprofGet(listener, "/debug/pprof/heap"); status != http.StatusOK {
		t.Errorf("a snapshot while the process's profiler is held answered %d, want 200", status)
	}
}

// Close ends a CPU profile in flight at once rather than waiting out its
// seconds, waits for it, and leaves the process's profiler free.
func TestLoopbackPprofCloseEndsACpuProfileInFlight(t *testing.T) {
	testPprofRequireCpuProfiler(t)
	settings := DefaultSettings()
	started := make(chan time.Duration, 1)
	settings.cpuProfileWaitForTest = func(_ context.Context, duration time.Duration) time.Duration {
		started <- duration
		// the real wait, which only the listener's close can end
		return duration
	}
	listener, err := New(Connect, settings, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}

	cpuDone := make(chan struct{})
	go func() {
		defer close(cpuDone)
		testPprofGet(listener, "/debug/pprof/profile?seconds=60")
	}()
	if duration := testPprofAwaitWait(t, started); duration != 60*time.Second {
		t.Fatalf("the CPU profile waits %s, want 60s", duration)
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		listener.Close()
	}()
	select {
	case <-closed:
	case <-time.After(30 * time.Second):
		// a hang guard: Close cancels the wait rather than outlasting it
		t.Fatal("Close waited out the CPU profile")
	}
	<-cpuDone
	if err := pprof.StartCPUProfile(io.Discard); err != nil {
		t.Fatalf("the profiler is still busy after Close: %s", err)
	}
	pprof.StopCPUProfile()
}

// A CPU profile whose wait panics, which net/http recovers, still stops the
// process's profiler and gives back its place, so the next one is served.
func TestLoopbackPprofStopsTheProfilerWhenAProfilePanics(t *testing.T) {
	testPprofRequireCpuProfiler(t)
	settings := DefaultSettings()
	settings.MaxConcurrentRequestCount = 1
	var waitCount atomic.Int32
	settings.cpuProfileWaitForTest = func(context.Context, time.Duration) time.Duration {
		if waitCount.Add(1) == 1 {
			panic("the test's panic during a CPU profile")
		}
		return 0
	}
	listener, _ := testPprofListener(t, settings)

	if status, _ := testPprofGet(listener, "/debug/pprof/profile"); status == http.StatusOK {
		t.Fatal("the panicking CPU profile answered 200")
	}
	if status, _ := testPprofGet(listener, "/debug/pprof/profile"); status != http.StatusOK {
		t.Fatalf("the CPU profile after a panic answered %d, want 200", status)
	}
	if waitCount.Load() != 2 {
		t.Fatalf("%d CPU profiles waited, want 2", waitCount.Load())
	}
}

// Settings that would leave a wait unbounded or serve nothing are refused,
// before anything binds.
func TestLoopbackPprofRefusesInvalidSettings(t *testing.T) {
	for _, change := range []func(*Settings){
		func(settings *Settings) { settings.DefaultCpuProfileDuration = 0 },
		func(settings *Settings) { settings.MaxCpuProfileDuration = -time.Second },
		func(settings *Settings) { settings.DefaultTimerCensusDuration = 0 },
		func(settings *Settings) { settings.MaxTimerCensusDuration = -time.Second },
		func(settings *Settings) { settings.MaxConcurrentRequestCount = 0 },
		func(settings *Settings) { settings.ReadHeaderTimeout = 0 },
		func(settings *Settings) { settings.WriteTimeoutMargin = 0 },
		func(settings *Settings) { settings.IdleTimeout = 0 },
	} {
		settings := DefaultSettings()
		change(settings)
		registry := prometheus.NewRegistry()
		if listener, err := New(Connect, settings, registry); err == nil {
			listener.Close()
			t.Errorf("settings %+v started a listener", settings)
		}
		if published := testPprofPort(t, registry); published != 0 {
			t.Errorf("refused settings published port %d", published)
		}
	}
}

// No service serves pprof or expvar any other way: no non-test file of the
// repository imports net/http/pprof, whose init registers every profile,
// goroutine and cmdline among them, on http.DefaultServeMux, or expvar, whose
// init registers the command line and memory stats there. A handler on a
// public mux would serve them to anyone; this listener is the one way in.
func TestLoopbackPprofIsTheOnlyProfileServer(t *testing.T) {
	root := filepath.Join("..", "..")
	judgedCount := 0
	err := filepath.WalkDir(root, func(osPath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			// what the go tool leaves out of a module's packages
			if osPath != root && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), osPath, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		judgedCount += 1
		for _, spec := range file.Imports {
			if importPath, _ := strconv.Unquote(spec.Path.Value); importPath == "net/http/pprof" || importPath == "expvar" {
				t.Errorf("%s imports %s", filepath.ToSlash(osPath), importPath)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the repository: %v", err)
	}
	if judgedCount < 100 {
		t.Fatalf("the walk read %d files, so it read the wrong tree", judgedCount)
	}
}
