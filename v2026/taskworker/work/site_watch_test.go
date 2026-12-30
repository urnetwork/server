package work

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026/sitewatch"
)

// A clock that a site's handler advances, so a check's latency is exact.
// Safe for concurrent use.
type testSiteWatchClock struct {
	stateLock sync.Mutex
	now       time.Time
}

func (self *testSiteWatchClock) Now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.now
}

func (self *testSiteWatchClock) Advance(duration time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.now = self.now.Add(duration)
}

// The sites of a test run: one TLS server behind every name, serving a
// certificate for the names from a test CA, and a transport that dials the
// server whatever the name, refuses a connection to refusedHost, and trusts
// only the test CA at the run's time. Each name's handler is set by the test.
type testSiteWatchWorld struct {
	server *httptest.Server
	// the time of the run, at which the certificate is verified
	now *time.Time
	// the clock latencies are measured with, which handlers advance
	clock *testSiteWatchClock
	// closed at cleanup, to free a handler that waits for its client
	release chan struct{}

	stateLock    sync.Mutex
	hostHandlers map[string]http.HandlerFunc
	hostRequests map[string]int
	userAgents   []string
	pool         *x509.CertPool
}

const testSiteWatchRefusedHost = "refused.example"

// Starts the sites with a leaf certificate for names valid until notAfter.
func newTestSiteWatchWorld(t *testing.T, now *time.Time, notAfter time.Time, names ...string) *testSiteWatchWorld {
	t.Helper()
	world := &testSiteWatchWorld{
		now:          now,
		clock:        &testSiteWatchClock{now: *now},
		release:      make(chan struct{}),
		hostHandlers: map[string]http.HandlerFunc{},
		hostRequests: map[string]int{},
		pool:         x509.NewCertPool(),
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "site watch test ca"},
		NotBefore:             now.Add(-365 * 24 * time.Hour),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDer, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCertificate, err := x509.ParseCertificate(caDer)
	if err != nil {
		t.Fatal(err)
	}
	world.pool.AddCert(caCertificate)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: names[0]},
		DNSNames:     names,
		NotBefore:    notAfter.Add(-90 * 24 * time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDer, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCertificate, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	world.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		handler := func() http.HandlerFunc {
			world.stateLock.Lock()
			defer world.stateLock.Unlock()
			world.hostRequests[host] += 1
			world.userAgents = append(world.userAgents, r.UserAgent())
			return world.hostHandlers[host]
		}()
		if handler == nil {
			http.NotFound(w, r)
			return
		}
		handler(w, r)
	}))
	world.server.TLS = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{leafDer, caDer}, PrivateKey: leafKey}},
	}
	world.server.StartTLS()
	t.Cleanup(func() {
		close(world.release)
		world.server.Close()
	})
	return world
}

func (self *testSiteWatchWorld) handle(host string, handler http.HandlerFunc) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.hostHandlers[host] = handler
}

func (self *testSiteWatchWorld) requests(host string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.hostRequests[host]
}

func (self *testSiteWatchWorld) transport() *http.Transport {
	address := self.server.Listener.Addr().String()
	return &http.Transport{
		DialContext: func(ctx context.Context, network string, dialAddress string) (net.Conn, error) {
			if strings.HasPrefix(dialAddress, testSiteWatchRefusedHost+":") {
				return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", address)
		},
		TLSClientConfig: &tls.Config{
			RootCAs: self.pool,
			Time:    func() time.Time { return *self.now },
		},
	}
}

func (self *testSiteWatchWorld) dependencies(targets ...*sitewatch.Target) *siteWatchDependencies {
	return &siteWatchDependencies{
		env:       func() string { return "main" },
		targets:   func() []*sitewatch.Target { return targets },
		transport: self.transport,
		now:       func() time.Time { return *self.now },
		clock:     self.clock.Now,
	}
}

// A handler that takes latency on the world's clock, then answers status and
// body.
func (self *testSiteWatchWorld) answer(latency time.Duration, status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		self.clock.Advance(latency)
		w.WriteHeader(status)
		w.Write([]byte(body))
	}
}

// The defaults, whose request timeout only a handler that never answers
// reaches, however loaded the machine running the test.
func testSiteWatchSettings() *SiteWatchSettings {
	return DefaultSiteWatchSettings()
}

// Pins the site watch collector's clock for one test, from the test goroutine
// only, and starts the test without an observation.
func pinTestSiteWatchClock(t testing.TB, now *time.Time) {
	t.Helper()
	siteWatchObservations.stateLock.Lock()
	previous := siteWatchObservations.nowForTest
	previousObservation := siteWatchObservations.observation
	siteWatchObservations.nowForTest = func() time.Time { return *now }
	siteWatchObservations.observation = nil
	siteWatchObservations.stateLock.Unlock()
	t.Cleanup(func() {
		siteWatchObservations.stateLock.Lock()
		defer siteWatchObservations.stateLock.Unlock()
		siteWatchObservations.nowForTest = previous
		siteWatchObservations.observation = previousObservation
	})
}

func testSiteWatchSeries(target string) map[string]string {
	return map[string]string{"target": target}
}

func requireTestSiteWatchGaugeAbsent(t testing.TB, name string, labels map[string]string) {
	t.Helper()
	if value, ok := testGatheredExtenderDnsGauge(t, name, labels); ok {
		t.Fatalf("%s%v = %v is exported, want none", name, labels, value)
	}
}

func testSiteWatchChecks(target string, outcome string) float64 {
	return testutil.ToFloat64(siteWatchChecksCounter.WithLabelValues(target, outcome))
}

// A signed InRelease as an apt repository serves it, its signature made up.
const testSiteWatchInRelease = `-----BEGIN PGP SIGNED MESSAGE-----
Hash: SHA512

Origin: Example
Label: Example
Suite: stable
Codename: stable
Date: Wed, 02 Dec 2026 04:25:50 UTC
Architectures: amd64 arm64
Components: main
Description: Example packages
SHA256:
 a65ba93f1b406d83083722832b01af8a4840880a06ee7e45af52f2ffa70bcddb     2394 main/binary-amd64/Packages
 9c8a4d7f349f45bad458936574b8fecdc6e73f5d9d6feb9b940e277d01c4fb56      900 main/binary-amd64/Packages.gz
-----BEGIN PGP SIGNATURE-----

iHUEARYKAB0WIQRleGFtcGxlZXhhbXBsZWV4YW1wbGVleGFtcGxlAAoJEGV4YW1w
bGVleGFtcGxlZXhhbXBsZQ==
=s6sx
-----END PGP SIGNATURE-----
`

// A run checks every target and exports each one's check: up, the status,
// the latency, the check and success times and the certificate's days to
// expiry, with the run's time; it counts each check by outcome, sends the
// watch's User-Agent, and carries the state to the next run in its arguments,
// through json as the task stores them.
func TestSiteWatchExportsEachTargetsCheck(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	pinTestSiteWatchClock(t, &now)
	notAfter := now.Add(60 * 24 * time.Hour)
	world := newTestSiteWatchWorld(t, &now, notAfter, "www.example", "apt.example")
	world.handle("www.example", world.answer(0, http.StatusOK, "<!doctype html><title>example</title>"))
	world.handle("apt.example", world.answer(0, http.StatusOK, testSiteWatchInRelease))
	targets := []*sitewatch.Target{
		{Name: "www.example", Url: "https://www.example/", Status: http.StatusOK},
		{Name: "apt.example", Url: "https://apt.example/dists/stable/InRelease", Status: http.StatusOK, Body: sitewatch.BodyCheckAptInRelease},
	}
	okCount := testSiteWatchChecks("www.example", sitewatch.OutcomeOk)

	result, err := runSiteWatch(context.Background(), &SiteWatchArgs{}, testSiteWatchSettings(), world.dependencies(targets...))
	if err != nil {
		t.Fatal(err)
	}
	if result.Checks != 2 || result.Failed != 0 || result.Skip != "" || len(result.State.Targets) != 2 {
		t.Fatalf("result = %+v", *result)
	}
	for _, name := range []string{"www.example", "apt.example"} {
		state := result.State.Targets[name]
		if state == nil || state.Outcome != sitewatch.OutcomeOk || state.StatusCode != http.StatusOK || !state.CheckedAt.Equal(now) ||
			!state.SucceededAt.Equal(now) || !state.WatchedSince.Equal(now) || !state.CertificateNotAfter.Equal(notAfter) {
			t.Fatalf("%s state = %+v", name, state)
		}
		series := testSiteWatchSeries(name)
		requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_up", series, 1)
		requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_status_code", series, 200)
		requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_check_timestamp_seconds", series, float64(now.Unix()))
		requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_success_timestamp_seconds", series, float64(now.Unix()))
		requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_certificate_expiry_days", series, 60)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_run_timestamp_seconds", map[string]string{}, float64(now.Unix()))
	if got := testSiteWatchChecks("www.example", sitewatch.OutcomeOk); got != okCount+1 {
		t.Fatalf("ok count = %v, want %v", got, okCount+1)
	}
	world.stateLock.Lock()
	userAgents := slices.Clone(world.userAgents)
	world.stateLock.Unlock()
	if len(userAgents) != 2 || userAgents[0] != sitewatch.UserAgent || userAgents[1] != sitewatch.UserAgent {
		t.Fatalf("user agents = %v", userAgents)
	}

	stateJson, err := json.Marshal(result.State)
	if err != nil {
		t.Fatal(err)
	}
	var carried SiteWatchArgs
	if err := json.Unmarshal(stateJson, &carried); err != nil {
		t.Fatal(err)
	}
	carriedState := carried.Targets["apt.example"]
	if carriedState == nil || !carriedState.SucceededAt.Equal(now) || !carriedState.CheckedAt.Equal(now) ||
		!carriedState.CertificateNotAfter.Equal(notAfter) || carriedState.Outcome != sitewatch.OutcomeOk {
		t.Fatalf("carried state = %s", stateJson)
	}
}

// A check that fails, by another status or a refused connection, exports the
// target down and the status it answered (0 for none), and leaves the last
// success where it was, so the time without a success grows by each run; a
// check that gets no certificate keeps the expiry of the last one. A target
// that never passed counts from when the watch began, and a pass restores it.
func TestSiteWatchFailedCheckKeepsTheLastSuccess(t *testing.T) {
	start := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := start
	pinTestSiteWatchClock(t, &now)
	// 30 days after the third run
	notAfter := start.Add(30*24*time.Hour + 10*time.Minute)
	world := newTestSiteWatchWorld(t, &now, notAfter, "www.example", testSiteWatchRefusedHost)
	world.handle("www.example", world.answer(0, http.StatusOK, "ok"))
	world.handle(testSiteWatchRefusedHost, world.answer(0, http.StatusOK, "ok"))
	www := &sitewatch.Target{Name: "www.example", Url: "https://www.example/", Status: http.StatusOK}
	refused := &sitewatch.Target{Name: testSiteWatchRefusedHost, Url: "https://" + testSiteWatchRefusedHost + "/", Status: http.StatusOK}
	settings := testSiteWatchSettings()
	dependencies := world.dependencies(www, refused)

	first, err := runSiteWatch(context.Background(), &SiteWatchArgs{}, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if first.Checks != 2 || first.Failed != 1 || first.State.Targets["www.example"].Outcome != sitewatch.OutcomeOk {
		t.Fatalf("first run = %+v", *first)
	}
	// the refused target never passed: its success is when the watch began
	refusedState := first.State.Targets[testSiteWatchRefusedHost]
	if refusedState.Outcome != sitewatch.OutcomeNetwork || refusedState.StatusCode != 0 || !refusedState.SucceededAt.IsZero() ||
		!refusedState.WatchedSince.Equal(start) || !refusedState.CertificateNotAfter.IsZero() {
		t.Fatalf("refused state = %+v", *refusedState)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_up", testSiteWatchSeries(testSiteWatchRefusedHost), 0)
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_status_code", testSiteWatchSeries(testSiteWatchRefusedHost), 0)
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_success_timestamp_seconds", testSiteWatchSeries(testSiteWatchRefusedHost), float64(start.Unix()))
	requireTestSiteWatchGaugeAbsent(t, "urnetwork_taskworker_site_watch_certificate_expiry_days", testSiteWatchSeries(testSiteWatchRefusedHost))

	statusCount := testSiteWatchChecks("www.example", sitewatch.OutcomeStatus)
	networkCount := testSiteWatchChecks("www.example", sitewatch.OutcomeNetwork)
	world.handle("www.example", world.answer(0, http.StatusServiceUnavailable, "cloudflare"))
	now = start.Add(settings.Cadence)
	unavailable, err := runSiteWatch(context.Background(), first.State, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	wwwState := unavailable.State.Targets["www.example"]
	if unavailable.Failed != 2 || wwwState.Outcome != sitewatch.OutcomeStatus || wwwState.StatusCode != http.StatusServiceUnavailable ||
		!wwwState.SucceededAt.Equal(start) || !wwwState.CheckedAt.Equal(now) || !wwwState.CertificateNotAfter.Equal(notAfter) {
		t.Fatalf("unavailable run = %+v, www %+v", *unavailable, *wwwState)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_up", testSiteWatchSeries("www.example"), 0)
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_status_code", testSiteWatchSeries("www.example"), 503)
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_check_timestamp_seconds", testSiteWatchSeries("www.example"), float64(now.Unix()))
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_success_timestamp_seconds", testSiteWatchSeries("www.example"), float64(start.Unix()))

	// a refused connection presents no certificate: the last one's expiry stays
	www.Url = "https://" + testSiteWatchRefusedHost + "/"
	now = start.Add(2 * settings.Cadence)
	unreachable, err := runSiteWatch(context.Background(), unavailable.State, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	wwwState = unreachable.State.Targets["www.example"]
	if wwwState.Outcome != sitewatch.OutcomeNetwork || wwwState.StatusCode != 0 || !wwwState.SucceededAt.Equal(start) || !wwwState.CertificateNotAfter.Equal(notAfter) {
		t.Fatalf("unreachable www = %+v", *wwwState)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_status_code", testSiteWatchSeries("www.example"), 0)
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_success_timestamp_seconds", testSiteWatchSeries("www.example"), float64(start.Unix()))
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_certificate_expiry_days", testSiteWatchSeries("www.example"), 30)
	if got := testSiteWatchChecks("www.example", sitewatch.OutcomeStatus); got != statusCount+1 {
		t.Fatalf("status count = %v, want %v", got, statusCount+1)
	}
	if got := testSiteWatchChecks("www.example", sitewatch.OutcomeNetwork); got != networkCount+1 {
		t.Fatalf("network count = %v, want %v", got, networkCount+1)
	}

	www.Url = "https://www.example/"
	world.handle("www.example", world.answer(0, http.StatusOK, "ok"))
	now = start.Add(3 * settings.Cadence)
	recovered, err := runSiteWatch(context.Background(), unreachable.State, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if wwwState := recovered.State.Targets["www.example"]; wwwState.Outcome != sitewatch.OutcomeOk || !wwwState.SucceededAt.Equal(now) {
		t.Fatalf("recovered www = %+v", *wwwState)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_up", testSiteWatchSeries("www.example"), 1)
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_success_timestamp_seconds", testSiteWatchSeries("www.example"), float64(now.Unix()))
}

// A site slow but within the request timeout passes and exports its latency,
// the handler's advance of the run's clock. One that never answers fails the
// check as a timeout, with no status, once the client gives up: measured on
// the real clock, its latency is at least the request timeout, which is the
// only bound a loaded machine cannot break.
func TestSiteWatchSlowResponse(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	pinTestSiteWatchClock(t, &now)
	world := newTestSiteWatchWorld(t, &now, now.Add(60*24*time.Hour), "slow.example")
	target := &sitewatch.Target{Name: "slow.example", Url: "https://slow.example/", Status: http.StatusOK}
	settings := testSiteWatchSettings()
	dependencies := world.dependencies(target)

	world.handle("slow.example", world.answer(2500*time.Millisecond, http.StatusOK, "slow"))
	slow, err := runSiteWatch(context.Background(), &SiteWatchArgs{}, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if state := slow.State.Targets["slow.example"]; state.Outcome != sitewatch.OutcomeOk || state.Latency != 2500*time.Millisecond {
		t.Fatalf("slow state = %+v", *state)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_up", testSiteWatchSeries("slow.example"), 1)
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_latency_seconds", testSiteWatchSeries("slow.example"), 2.5)

	timeoutCount := testSiteWatchChecks("slow.example", sitewatch.OutcomeTimeout)
	world.handle("slow.example", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-world.release:
		}
		// a return would answer 200, and a client that is closing its
		// connection can still read it
		panic(http.ErrAbortHandler)
	})
	settings.Check.RequestTimeout = time.Second
	dependencies.clock = time.Now
	now = now.Add(settings.Cadence)
	timedOut, err := runSiteWatch(context.Background(), slow.State, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	state := timedOut.State.Targets["slow.example"]
	if timedOut.Failed != 1 || state.Outcome != sitewatch.OutcomeTimeout || state.StatusCode != 0 || state.Latency < settings.Check.RequestTimeout ||
		!state.SucceededAt.Equal(now.Add(-settings.Cadence)) {
		t.Fatalf("timed out state = %+v", *state)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_up", testSiteWatchSeries("slow.example"), 0)
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_status_code", testSiteWatchSeries("slow.example"), 0)
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_latency_seconds", testSiteWatchSeries("slow.example"), state.Latency.Seconds())
	if got := testSiteWatchChecks("slow.example", sitewatch.OutcomeTimeout); got != timeoutCount+1 {
		t.Fatalf("timeout count = %v, want %v", got, timeoutCount+1)
	}
}

// A certificate near its expiry still passes, and its days to expiry are
// exported, falling as time passes between runs; one that has expired fails
// the check as tls, and its expiry, read from the certificate that did not
// verify, exports as negative days.
func TestSiteWatchCertificateExpiry(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	pinTestSiteWatchClock(t, &now)
	target := &sitewatch.Target{Name: "cert.example", Url: "https://cert.example/", Status: http.StatusOK}
	settings := testSiteWatchSettings()

	expiring := newTestSiteWatchWorld(t, &now, now.Add(10*24*time.Hour+12*time.Hour), "cert.example")
	expiring.handle("cert.example", expiring.answer(0, http.StatusOK, "ok"))
	passed, err := runSiteWatch(context.Background(), &SiteWatchArgs{}, settings, expiring.dependencies(target))
	if err != nil {
		t.Fatal(err)
	}
	if state := passed.State.Targets["cert.example"]; state.Outcome != sitewatch.OutcomeOk {
		t.Fatalf("expiring state = %+v", *state)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_certificate_expiry_days", testSiteWatchSeries("cert.example"), 10.5)
	collected := now
	// a 64th of a day later, still within the observation's ttl
	now = collected.Add(22*time.Minute + 30*time.Second)
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_certificate_expiry_days", testSiteWatchSeries("cert.example"), 10.5-1.0/64)

	tlsCount := testSiteWatchChecks("cert.example", sitewatch.OutcomeTls)
	now = collected.Add(settings.Cadence)
	expired := newTestSiteWatchWorld(t, &now, now.Add(-2*24*time.Hour), "cert.example")
	expired.handle("cert.example", expired.answer(0, http.StatusOK, "ok"))
	refused, err := runSiteWatch(context.Background(), passed.State, settings, expired.dependencies(target))
	if err != nil {
		t.Fatal(err)
	}
	state := refused.State.Targets["cert.example"]
	if state.Outcome != sitewatch.OutcomeTls || state.StatusCode != 0 || !state.CertificateNotAfter.Equal(now.Add(-2*24*time.Hour)) || !state.SucceededAt.Equal(collected) {
		t.Fatalf("expired state = %+v", *state)
	}
	if requests := expired.requests("cert.example"); requests != 0 {
		t.Fatalf("the expired site got %d requests, want none", requests)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_up", testSiteWatchSeries("cert.example"), 0)
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_certificate_expiry_days", testSiteWatchSeries("cert.example"), -2)
	if got := testSiteWatchChecks("cert.example", sitewatch.OutcomeTls); got != tlsCount+1 {
		t.Fatalf("tls count = %v, want %v", got, tlsCount+1)
	}
}

// The apt InRelease must be a signed release file: an unsigned Release or an
// HTML page answered with 200 fails the check as body, with its status.
func TestSiteWatchBadInReleaseFailsTheCheck(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	pinTestSiteWatchClock(t, &now)
	world := newTestSiteWatchWorld(t, &now, now.Add(60*24*time.Hour), "apt.example")
	target := &sitewatch.Target{Name: "apt.example", Url: "https://apt.example/dists/stable/InRelease", Status: http.StatusOK, Body: sitewatch.BodyCheckAptInRelease}
	settings := testSiteWatchSettings()
	unsigned, _, _ := strings.Cut(strings.TrimPrefix(testSiteWatchInRelease, "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n"), "-----BEGIN PGP SIGNATURE-----")
	for _, body := range []string{unsigned, "<!doctype html><title>Not Found</title>"} {
		bodyCount := testSiteWatchChecks("apt.example", sitewatch.OutcomeBody)
		world.handle("apt.example", world.answer(0, http.StatusOK, body))
		result, err := runSiteWatch(context.Background(), &SiteWatchArgs{}, settings, world.dependencies(target))
		if err != nil {
			t.Fatal(err)
		}
		state := result.State.Targets["apt.example"]
		if result.Failed != 1 || state.Outcome != sitewatch.OutcomeBody || state.StatusCode != http.StatusOK || !state.SucceededAt.IsZero() {
			t.Fatalf("state for %q = %+v", body, *state)
		}
		requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_up", testSiteWatchSeries("apt.example"), 0)
		requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_status_code", testSiteWatchSeries("apt.example"), 200)
		if got := testSiteWatchChecks("apt.example", sitewatch.OutcomeBody); got != bodyCount+1 {
			t.Fatalf("body count = %v, want %v", got, bodyCount+1)
		}
	}
}

// A redirect is answered as is, not followed: a key URL that starts to
// redirect fails as status, and the redirect's target is never asked.
func TestSiteWatchRedirectIsNotFollowed(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	pinTestSiteWatchClock(t, &now)
	world := newTestSiteWatchWorld(t, &now, now.Add(60*24*time.Hour), "www.example", "elsewhere.example")
	world.handle("www.example", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example/", http.StatusMovedPermanently)
	})
	world.handle("elsewhere.example", world.answer(0, http.StatusOK, "elsewhere"))
	target := &sitewatch.Target{Name: "www.example", Url: "https://www.example/", Status: http.StatusOK}
	result, err := runSiteWatch(context.Background(), &SiteWatchArgs{}, testSiteWatchSettings(), world.dependencies(target))
	if err != nil {
		t.Fatal(err)
	}
	if state := result.State.Targets["www.example"]; state.Outcome != sitewatch.OutcomeStatus || state.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("state = %+v", *state)
	}
	if requests := world.requests("elsewhere.example"); requests != 0 {
		t.Fatalf("the redirect's target got %d requests", requests)
	}
}

// A process exports a run's observation for ObservationTtl only, so a watch
// that stops leaves no gauge.
func TestSiteWatchObservationExpires(t *testing.T) {
	start := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := start
	pinTestSiteWatchClock(t, &now)
	world := newTestSiteWatchWorld(t, &now, start.Add(60*24*time.Hour), "www.example")
	world.handle("www.example", world.answer(0, http.StatusOK, "ok"))
	target := &sitewatch.Target{Name: "www.example", Url: "https://www.example/", Status: http.StatusOK}
	settings := testSiteWatchSettings()
	if _, err := runSiteWatch(context.Background(), &SiteWatchArgs{}, settings, world.dependencies(target)); err != nil {
		t.Fatal(err)
	}
	now = start.Add(settings.ObservationTtl - time.Second)
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_run_timestamp_seconds", map[string]string{}, float64(start.Unix()))
	requireTestWatchGauge(t, "urnetwork_taskworker_site_watch_check_timestamp_seconds", testSiteWatchSeries("www.example"), float64(start.Unix()))
	now = start.Add(settings.ObservationTtl)
	requireTestSiteWatchGaugeAbsent(t, "urnetwork_taskworker_site_watch_run_timestamp_seconds", map[string]string{})
	requireTestSiteWatchGaugeAbsent(t, "urnetwork_taskworker_site_watch_up", testSiteWatchSeries("www.example"))
	requireTestSiteWatchGaugeAbsent(t, "urnetwork_taskworker_site_watch_success_timestamp_seconds", testSiteWatchSeries("www.example"))
	requireTestSiteWatchGaugeAbsent(t, "urnetwork_taskworker_site_watch_certificate_expiry_days", testSiteWatchSeries("www.example"))
}

// Outside its envs the watch makes no transport, asks nothing, exports
// nothing and keeps its state.
func TestSiteWatchSkipsOutsideItsEnvs(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	pinTestSiteWatchClock(t, &now)
	world := newTestSiteWatchWorld(t, &now, now.Add(60*24*time.Hour), "www.example")
	world.handle("www.example", world.answer(0, http.StatusOK, "ok"))
	dependencies := world.dependencies(&sitewatch.Target{Name: "www.example", Url: "https://www.example/", Status: http.StatusOK})
	dependencies.env = func() string { return "local" }
	made := 0
	dependencies.transport = func() *http.Transport {
		made += 1
		return world.transport()
	}
	args := &SiteWatchArgs{Targets: map[string]*SiteWatchTargetState{"www.example": {SucceededAt: now.Add(-time.Hour)}}}
	result, err := runSiteWatch(context.Background(), args, testSiteWatchSettings(), dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != args || !strings.Contains(result.Skip, "main") || made != 0 || world.requests("www.example") != 0 {
		t.Fatalf("result %+v made %d transports, asked %d times", *result, made, world.requests("www.example"))
	}
	requireTestSiteWatchGaugeAbsent(t, "urnetwork_taskworker_site_watch_run_timestamp_seconds", map[string]string{})
}

// A canceled run fails, so the task retries it with the same state, and
// exports nothing.
func TestSiteWatchCanceledRunFails(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	pinTestSiteWatchClock(t, &now)
	world := newTestSiteWatchWorld(t, &now, now.Add(60*24*time.Hour), "www.example")
	world.handle("www.example", world.answer(0, http.StatusOK, "ok"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	target := &sitewatch.Target{Name: "www.example", Url: "https://www.example/", Status: http.StatusOK}
	if _, err := runSiteWatch(ctx, &SiteWatchArgs{}, testSiteWatchSettings(), world.dependencies(target)); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	requireTestSiteWatchGaugeAbsent(t, "urnetwork_taskworker_site_watch_run_timestamp_seconds", map[string]string{})
}

// The defaults check every 5 minutes in main only, finish every check within
// a run, and export a run for longer than SiteWatchStale's 15 minutes, so a
// target left unchecked is seen before its gauges go.
func TestDefaultSiteWatchSettings(t *testing.T) {
	settings := DefaultSiteWatchSettings()
	if settings.Cadence != 5*time.Minute || !slices.Equal(settings.Envs, []string{"main"}) || settings.Check == nil {
		t.Fatalf("settings = %+v", *settings)
	}
	if settings.ObservationTtl <= 15*time.Minute+settings.Cadence || settings.MaxTime <= settings.Check.RequestTimeout || settings.Check.MaxBodyBytes <= 0 {
		t.Fatalf("settings = %+v, check %+v", *settings, *settings.Check)
	}
}
