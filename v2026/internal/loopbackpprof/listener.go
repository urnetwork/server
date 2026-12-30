// Package loopbackpprof is a loopback-only pprof listener for a service
// process: connect, proxy, api and taskworker (connect LBALTOPT1.md R1).
//
// It binds 127.0.0.1 on a port the kernel picks and nothing else. Where a
// service runs with host networking, as connect on the edges, that is the
// host's loopback: an operator on the host reaches the listener with curl, and
// nothing off the host does; in a container's own network it is the
// container's loopback. Several processes of a service can share a host, so
// each binds 127.0.0.1:0 and publishes the port as its service's gauge,
// urnetwork_<service>_pprof_port, which the stats push keys by host and block.
// The network and address are fixed, not settings, and a listener that binds
// anything but the loopback is closed and refused, so nothing can make it
// bind a wildcard or public address.
//
// Served, on GET only, and nothing else (404):
//   - /debug/pprof/profile: a CPU profile of the process for `seconds`, 30 by
//     default, cut to 60;
//   - /debug/pprof/heap, allocs, mutex and block: a snapshot, protobuf, or
//     text with `debug=1`;
//   - /debug/timercensus, on connect alone: which timers set off the runtime's
//     heap walks, as text, from a census of the process's timer changes for
//     `seconds`, 30 by default, cut to 60 (server timer_census_report.go). No
//     census runs outside a request.
//
// Not served: goroutine, whose dump of a connect process's millions of
// goroutines stops the world for as long as it takes; trace; cmdline;
// symbol; threadcreate; and the index. Nor are delta snapshots (`seconds` on
// a snapshot): take two and compare them with `go tool pprof -base`. The
// mutex and block sampling rates stay at Go's defaults, off, so those two
// profiles are empty unless something turns sampling on. net/http/pprof is
// not imported, since its init registers every profile, goroutine and
// cmdline included, on http.DefaultServeMux.
//
// The service's environment variable, CONNECT_PPROF, PROXY_PPROF, API_PPROF
// or TASKWORKER_PPROF, set to 0 (services.yml env_vars) turns the listener
// off. Only the service commands start it: the operator's one-process command
// and the tests run the services without it.
package loopbackpprof

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// A service that serves a loopback pprof listener: its name in logs, the
// environment variable that turns its listener off, and its port gauge. The
// services are fixed, so every gauge name is a literal.
type Service struct {
	name          string
	envName       string
	portGaugeOpts prometheus.GaugeOpts
}

// The services.
var (
	Connect = &Service{
		name:    "connect",
		envName: "CONNECT_PPROF",
		portGaugeOpts: prometheus.GaugeOpts{
			Name: "urnetwork_connect_pprof_port",
			Help: "Loopback TCP port of the process's pprof listener, on its host",
		},
	}
	Proxy = &Service{
		name:    "proxy",
		envName: "PROXY_PPROF",
		portGaugeOpts: prometheus.GaugeOpts{
			Name: "urnetwork_proxy_pprof_port",
			Help: "Loopback TCP port of the proxy process's pprof listener, in its network namespace",
		},
	}
	Api = &Service{
		name:    "api",
		envName: "API_PPROF",
		portGaugeOpts: prometheus.GaugeOpts{
			Name: "urnetwork_api_pprof_port",
			Help: "Loopback TCP port of the api process's pprof listener, in its network namespace",
		},
	}
	Taskworker = &Service{
		name:    "taskworker",
		envName: "TASKWORKER_PPROF",
		portGaugeOpts: prometheus.GaugeOpts{
			Name: "urnetwork_taskworker_pprof_port",
			Help: "Loopback TCP port of the taskworker process's pprof listener, in its network namespace",
		},
	}
)

// The services, in the order above.
func Services() []*Service {
	return []*Service{Connect, Proxy, Api, Taskworker}
}

// The service's name in logs.
func (self *Service) Name() string {
	return self.name
}

// The environment variable whose value turns the service's listener off.
func (self *Service) EnvName() string {
	return self.envName
}

// The name of the service's port gauge.
func (self *Service) PortGaugeName() string {
	return self.portGaugeOpts.Name
}

// IPv4 only, as the address below.
const listenNetwork = "tcp4"

// The loopback, on a port the kernel picks.
const listenAddress = "127.0.0.1:0"

// How the listener serves. Read-only once the listener starts.
type Settings struct {
	// a CPU profile's length when the request names no seconds: 30 s, as
	// net/http/pprof. Non-positive is refused at start.
	DefaultCpuProfileDuration time.Duration
	// the longest CPU profile, to which a longer request is cut: 60 s, twice
	// the default, which bounds how long one request holds the process's
	// profiler. Non-positive is refused at start.
	MaxCpuProfileDuration time.Duration
	// the requests served at once; one more is refused with 503. 2, so a
	// snapshot can be taken during a CPU profile, of which the process runs
	// one at a time anyway. Non-positive is refused at start.
	MaxConcurrentRequestCount int
	// the bound on reading a request's header: 10 s. Non-positive is refused
	// at start.
	ReadHeaderTimeout time.Duration
	// the time to build and write a response beyond the longer of
	// MaxCpuProfileDuration and MaxTimerCensusDuration; their sum is the HTTP
	// write timeout. 30 s. Non-positive is refused at start.
	WriteTimeoutMargin time.Duration
	// how long an idle connection stays open: 1 m. Non-positive is refused at
	// start.
	IdleTimeout time.Duration

	// Starts a census of the process's timer changes, and returns the finish
	// that ends it and gives its text, called once, or the reason it can't
	// start, such as a census that runs already. Nil, the default, for a
	// service without one, where /debug/timercensus is 404.
	StartTimerCensus func() (finish func() string, err error)
	// a census's length when the request names no seconds: 30 s, as a CPU
	// profile's, so the two can cover the same time. Non-positive is refused
	// at start.
	DefaultTimerCensusDuration time.Duration
	// the longest census, to which a longer request is cut: 60 s, which bounds
	// how long one request keeps every counted timer change sampled.
	// Non-positive is refused at start.
	MaxTimerCensusDuration time.Duration

	// Nil outside package tests. Called with the request's context and the
	// census's length before the census's wait, which waits the length it
	// returns.
	timerCensusWaitForTest func(ctx context.Context, duration time.Duration) time.Duration
	// Nil outside package tests. Called with the request's context and the CPU
	// profile's length before the profile's wait, which waits the length it
	// returns.
	cpuProfileWaitForTest func(ctx context.Context, duration time.Duration) time.Duration
}

// The listener's defaults, a new instance on every call.
func DefaultSettings() *Settings {
	return &Settings{
		DefaultCpuProfileDuration:  30 * time.Second,
		MaxCpuProfileDuration:      60 * time.Second,
		MaxConcurrentRequestCount:  2,
		ReadHeaderTimeout:          10 * time.Second,
		WriteTimeoutMargin:         30 * time.Second,
		IdleTimeout:                1 * time.Minute,
		DefaultTimerCensusDuration: 30 * time.Second,
		MaxTimerCensusDuration:     60 * time.Second,
	}
}

// Refuses settings that leave a wait unbounded or serve nothing.
func (self *Settings) validate() error {
	if self.DefaultCpuProfileDuration <= 0 || self.MaxCpuProfileDuration <= 0 {
		return errors.New("pprof listener CPU profile durations must be positive")
	}
	if self.DefaultTimerCensusDuration <= 0 || self.MaxTimerCensusDuration <= 0 {
		return errors.New("pprof listener timer census durations must be positive")
	}
	if self.MaxConcurrentRequestCount <= 0 {
		return errors.New("pprof listener concurrent request count must be positive")
	}
	if self.ReadHeaderTimeout <= 0 || self.WriteTimeoutMargin <= 0 || self.IdleTimeout <= 0 {
		return errors.New("pprof listener timeouts must be positive")
	}
	return nil
}

// The length of a request for seconds, cut to maxDuration.
func cutSeconds(seconds int64, maxDuration time.Duration) time.Duration {
	// compared in whole seconds first, so a large request can't overflow
	if int64(maxDuration/time.Second) < seconds {
		return maxDuration
	}
	return min(time.Duration(seconds)*time.Second, maxDuration)
}

// The length a request asks for with its one parameter, seconds, or
// defaultDuration without it, cut to maxDuration. Not ok, with the answer
// written, when the query names anything else or a malformed value.
func requestedDuration(w http.ResponseWriter, r *http.Request, defaultDuration time.Duration, maxDuration time.Duration) (duration time.Duration, ok bool) {
	value, present, ok := pprofQueryValue(r.URL.Query(), "seconds")
	if !ok {
		http.Error(w, "only one seconds parameter is accepted", http.StatusBadRequest)
		return 0, false
	}
	if !present {
		return min(defaultDuration, maxDuration), true
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds <= 0 {
		http.Error(w, "seconds must be a positive whole number", http.StatusBadRequest)
		return 0, false
	}
	return cutSeconds(seconds, maxDuration), true
}

// Waits duration, or until ctx is done: the client went away or the listener
// closes.
func waitDuration(ctx context.Context, duration time.Duration, waitForTest func(ctx context.Context, duration time.Duration) time.Duration) {
	if waitForTest != nil {
		duration = waitForTest(ctx, duration)
	}
	select {
	case <-ctx.Done():
	case <-time.After(duration):
	}
}

// Unset or a true value (1, t, true) serves. Any other value, 0 and false
// among them, turns the listener off, so a mistyped "off" does too.
func enabled(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	enabled, err := strconv.ParseBool(value)
	return err == nil && enabled
}

// The runtime/pprof profile a snapshot path serves.
func pprofSnapshotName(path string) (string, bool) {
	switch path {
	case "/debug/pprof/heap":
		return "heap", true
	case "/debug/pprof/allocs":
		return "allocs", true
	case "/debug/pprof/mutex":
		return "mutex", true
	case "/debug/pprof/block":
		return "block", true
	default:
		return "", false
	}
}

// The value of the one parameter a path accepts. Not ok when the query names
// another parameter or repeats this one.
func pprofQueryValue(query url.Values, name string) (value string, present bool, ok bool) {
	for key, values := range query {
		if key != name || len(values) != 1 {
			return "", false, false
		}
		value, present = values[0], true
	}
	return value, present, true
}

// One process's loopback pprof listener. Its methods are safe for concurrent
// use.
type Listener struct {
	service    *Service
	settings   *Settings
	address    *net.TCPAddr
	registerer prometheus.Registerer
	portGauge  prometheus.Gauge
	httpServer *http.Server
	// cancels the requests' parent context
	cancel context.CancelFunc
	// a place for each request being served
	admission chan struct{}
	// closed when the HTTP server stops serving
	served    chan struct{}
	closeOnce sync.Once
}

// The service's listener, or nil when its environment variable turns it off.
func NewFromEnv(service *Service, settings *Settings, registerer prometheus.Registerer) (*Listener, error) {
	if !enabled(os.Getenv(service.envName)) {
		glog.Infof("[%s]loopback pprof is off (%s)\n", service.name, service.envName)
		return nil, nil
	}
	return New(service, settings, registerer)
}

// Binds the loopback on a port the kernel picks, publishes the port in
// registerer as the service's gauge, and serves until Close.
func New(service *Service, settings *Settings, registerer prometheus.Registerer) (*Listener, error) {
	if err := settings.validate(); err != nil {
		return nil, err
	}
	listener, err := net.Listen(listenNetwork, listenAddress)
	if err != nil {
		return nil, err
	}
	// a guard on the fixed address above
	address, err := loopbackAddress(listener)
	if err != nil {
		listener.Close()
		return nil, err
	}
	portGauge := prometheus.NewGauge(service.portGaugeOpts)
	if err := registerer.Register(portGauge); err != nil {
		listener.Close()
		return nil, fmt.Errorf("publish the pprof port: %w", err)
	}
	portGauge.Set(float64(address.Port))

	ctx, cancel := context.WithCancel(context.Background())
	self := &Listener{
		service:    service,
		settings:   settings,
		address:    address,
		registerer: registerer,
		portGauge:  portGauge,
		cancel:     cancel,
		admission:  make(chan struct{}, settings.MaxConcurrentRequestCount),
		served:     make(chan struct{}),
	}
	self.httpServer = &http.Server{
		Handler:           http.HandlerFunc(self.serveHttp),
		ReadHeaderTimeout: settings.ReadHeaderTimeout,
		WriteTimeout:      max(settings.MaxCpuProfileDuration, settings.MaxTimerCensusDuration) + settings.WriteTimeoutMargin,
		IdleTimeout:       settings.IdleTimeout,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go server.HandleError(func() {
		self.run(listener)
	})
	glog.Infof("[%s]loopback pprof on port %d\n", service.name, address.Port)
	return self, nil
}

// The TCP address listener bound, or an error when it is not the loopback.
func loopbackAddress(listener net.Listener) (*net.TCPAddr, error) {
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !address.IP.IsLoopback() {
		return nil, fmt.Errorf("the pprof listener bound %s, not the loopback", listener.Addr())
	}
	return address, nil
}

// The port the listener bound.
func (self *Listener) Port() int {
	return self.address.Port
}

// Serves until Close.
func (self *Listener) run(listener net.Listener) {
	defer close(self.served)
	err := self.httpServer.Serve(listener)
	if !errors.Is(err, http.ErrServerClosed) {
		glog.Errorf("[%s]loopback pprof stopped serving (%s)\n", self.service.name, err)
	}
}

// Routes by exact path: another path is 404 whatever its method.
func (self *Listener) serveHttp(w http.ResponseWriter, r *http.Request) {
	snapshotName, snapshot := pprofSnapshotName(r.URL.Path)
	cpuProfile := r.URL.Path == "/debug/pprof/profile"
	timerCensus := r.URL.Path == "/debug/timercensus" && self.settings.StartTimerCensus != nil
	if !snapshot && !cpuProfile && !timerCensus {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "only GET is served", http.StatusMethodNotAllowed)
		return
	}
	switch {
	case cpuProfile:
		self.serveCpuProfile(w, r)
	case timerCensus:
		self.serveTimerCensus(w, r)
	default:
		self.serveSnapshot(w, r, snapshotName)
	}
}

// A CPU profile of the whole process for its seconds, or the default, cut to
// MaxCpuProfileDuration. It ends early when the client goes away or the
// listener closes. The process runs one CPU profile at a time, so a second
// is refused with 409.
func (self *Listener) serveCpuProfile(w http.ResponseWriter, r *http.Request) {
	duration, ok := requestedDuration(w, r, self.settings.DefaultCpuProfileDuration, self.settings.MaxCpuProfileDuration)
	if !ok {
		return
	}
	if !self.admit() {
		http.Error(w, "busy: other profiles are being served", http.StatusServiceUnavailable)
		return
	}
	defer self.release()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="profile"`)
	// the profiler writes w from its own goroutine when it stops, and
	// StopCPUProfile waits for that
	if err := pprof.StartCPUProfile(w); err != nil {
		w.Header().Del("Content-Disposition")
		http.Error(w, "a CPU profile is already running in this process", http.StatusConflict)
		return
	}
	// deferred, so even a panic net/http recovers can't leave the process's
	// profiler running
	defer pprof.StopCPUProfile()
	waitDuration(r.Context(), duration, self.settings.cpuProfileWaitForTest)
}

// A census of the process's timer changes for its seconds, or the default,
// cut to MaxTimerCensusDuration, as text. It ends early when the client goes
// away or the listener closes. One runs at a time, so a second is refused
// with 409.
func (self *Listener) serveTimerCensus(w http.ResponseWriter, r *http.Request) {
	duration, ok := requestedDuration(w, r, self.settings.DefaultTimerCensusDuration, self.settings.MaxTimerCensusDuration)
	if !ok {
		return
	}
	if !self.admit() {
		http.Error(w, "busy: other profiles are being served", http.StatusServiceUnavailable)
		return
	}
	defer self.release()

	finish, err := self.settings.StartTimerCensus()
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	text := ""
	func() {
		// deferred, so even a panic net/http recovers can't leave the census
		// running
		defer func() {
			text = finish()
		}()
		waitDuration(r.Context(), duration, self.settings.timerCensusWaitForTest)
	}()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	// a write error is the client gone, with no one left to tell
	_, _ = io.WriteString(w, text)
}

// A snapshot of one runtime/pprof profile, as protobuf, or as text with
// debug=1.
func (self *Listener) serveSnapshot(w http.ResponseWriter, r *http.Request, name string) {
	value, present, ok := pprofQueryValue(r.URL.Query(), "debug")
	if !ok {
		http.Error(w, "only one debug parameter is accepted; for a delta, compare two snapshots with go tool pprof -base", http.StatusBadRequest)
		return
	}
	debug := 0
	if present {
		switch value {
		case "0":
		case "1":
			debug = 1
		default:
			http.Error(w, "debug must be 0 or 1", http.StatusBadRequest)
			return
		}
	}
	if !self.admit() {
		http.Error(w, "busy: other profiles are being served", http.StatusServiceUnavailable)
		return
	}
	defer self.release()

	if debug == 0 {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	// the predefined profiles always exist. A write error is the client
	// gone, with no one left to tell
	_ = pprof.Lookup(name).WriteTo(w, debug)
}

// Takes one of the places for a request being served, or reports none is
// free.
func (self *Listener) admit() bool {
	select {
	case self.admission <- struct{}{}:
		return true
	default:
		return false
	}
}

// Gives back a place admit took.
func (self *Listener) release() {
	<-self.admission
}

// Stops serving, ends a CPU profile or a census in flight early, waits for the
// requests in flight, and withdraws the port. Safe on nil and more than once.
func (self *Listener) Close() {
	if self == nil {
		return
	}
	self.closeOnce.Do(func() {
		self.cancel()
		self.httpServer.Close()
		<-self.served
		// taking every place waits out the requests in flight and refuses one
		// that a closing connection starts late
		for range cap(self.admission) {
			self.admission <- struct{}{}
		}
		self.registerer.Unregister(self.portGauge)
	})
}
