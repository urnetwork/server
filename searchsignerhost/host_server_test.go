//go:build sidecar_pending

package searchsignerhost

// The search signer's block on the private stack (.stack/server-test.sh, the sidecar_pending leg, where this binary
// links MG-S1), each test on a database of its own that holds no server migration, as the signer's own holds none,
// and the test store's Redis: unready until MG-S1 is at its head, then ready, its mTLS listener answering the broker's
// own client (computeservice's SearchSignerClient over the transport compute-searchsigner-client.yml describes) and
// refusing a caller with no certificate, signing off by default, its jobs' lock taken on the signer's database and
// released at the drain; and the persistence reader on a real Redis.

import (
	"context"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/searchsigner"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/sidecarhost"
)

// How long a step that waits on another goroutine may take before the test fails.
const hostTestStepTimeout = 60 * time.Second

// Metrics whose ready and job leader gauges say each value they are set to, so a test waits for the block's latch
// and for its leader's lead.
type hostTestMetrics struct {
	sidecar.Metrics
	ready  chan float64
	leader chan float64
}

func (self *hostTestMetrics) Gauge(name string, help string, labelNames ...string) sidecar.MetricsGauge {
	gauge := self.Metrics.Gauge(name, help, labelNames...)
	switch name {
	case "urnetwork_searchsigner_ready":
		return &hostTestGauge{inner: gauge, values: self.ready}
	case "urnetwork_compute_signer_job_leader":
		return &hostTestGauge{inner: gauge, values: self.leader}
	}
	return gauge
}

type hostTestGauge struct {
	inner  sidecar.MetricsGauge
	values chan float64
}

func (self *hostTestGauge) Set(value float64, labelValues ...string) {
	self.inner.Set(value, labelValues...)
	self.values <- value
}

// The signer's Redis, which says once the held compute policy's state is asked for.
type hostTestPolicyRedis struct {
	sidecar.Redis
	once  sync.Once
	asked chan struct{}
}

func (self *hostTestPolicyRedis) HashGet(ctx context.Context, key string, field string) ([]byte, bool, error) {
	if key == computeservice.ComputePolicyRedisKey() {
		self.once.Do(func() { close(self.asked) })
	}
	return self.Redis.HashGet(ctx, key, field)
}

// Runs callback on a database of the test's own holding no server migration, with the test store's Redis.
func runHostTestDatabase(t *testing.T, callback func(t testing.TB, ctx context.Context)) {
	if !server.SidecarMgS1Linked() {
		t.Fatal("this binary links no MG-S1: build it under sidecar_pending")
	}
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(tb testing.TB) {
		callback(tb, context.Background())
	})
}

// The block on the private stores, through RunHost on loopback listeners: not ready below MG-S1's head and saying
// so, ready at it, /status ok; the broker's client signs (stopped: signing off, no policy), pulls reports and reads a
// day over mTLS, a client with no certificate is refused at the handshake; the jobs' lock is held on the signer's
// database while it runs and released at its drain.
func TestSearchSignerBlockServesOnThePrivateStores(t *testing.T) {
	runHostTestDatabase(t, func(t testing.TB, ctx context.Context) {
		world := newHostTestWorld(t)
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		statusListener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		signerListener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		signerAddress := signerListener.Addr().String()
		metrics := &hostTestMetrics{Metrics: world.metrics, ready: make(chan float64, 64), leader: make(chan float64, 64)}
		deps := world.deps(core.NewDb())
		policyRedis := &hostTestPolicyRedis{Redis: sidecarhost.NewRedis(nil), asked: make(chan struct{})}
		deps.Redis = policyRedis
		deps.SchemaReady = nil
		deps.Metrics = metrics
		deps.WarpStatus = &router.WarpStatusState{}
		deps.StatusListener = statusListener
		deps.SignerListener = signerListener
		settings := DefaultHostSettings()
		settings.Run.ReadyPollInterval = 10 * time.Millisecond
		// the database below MG-S1's head: the block cannot be ready, and says why
		if ready, why, err := server.SearchSignerSchemaReady(ctx); ready || err != nil || why == "" {
			t.Fatalf("before the migration: ready %t %q %v", ready, why, err)
		}
		if _, err := server.ApplySearchSignerDbMigrations(ctx, nil); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- RunHost(runCtx, settings, deps, 0, 9443)
		}()
		for latched, timeout := false, time.After(hostTestStepTimeout); !latched; {
			select {
			case value := <-metrics.ready:
				latched = value == 1
			case <-timeout:
				t.Fatalf("the block never latched ready: %s", deps.WarpStatus.Status())
			}
		}
		if status := deps.WarpStatus.Status(); status != "ok" {
			t.Fatalf("/status %q once ready", status)
		}
		// the block looks for the newest signed policy itself, in its own Redis first; none is there, so none is held
		select {
		case <-policyRedis.asked:
		case <-time.After(hostTestStepTimeout):
			t.Fatal("the block never looked for a compute policy")
		}
		transport := &http.Transport{TLSClientConfig: world.brokerTlsConfig(), ForceAttemptHTTP2: true}
		defer transport.CloseIdleConnections()
		client, err := computeservice.NewSearchSignerHttpClient("https://"+signerAddress, &http.Client{Transport: transport}, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Sign(ctx, &protocol.SearchSignRequest{Ticket: hostTestBytes("ticket"), Amount: 10_000, MinuteS: world.clock.Now().Truncate(time.Minute).Unix(), SealedPayee: []byte{1}, Engine: sidecar.WebSearchEngineParallel})
		if err != nil || response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_STOPPED {
			t.Fatalf("a sign with signing off answered %v %v", response, err)
		}
		if reports, err := client.Reports(ctx); err != nil || len(reports.GetReports()) != 0 {
			t.Fatalf("reports %v %v", reports, err)
		}
		dayS := world.clock.Now().UTC().Truncate(24 * time.Hour).Unix()
		if day, err := client.Day(ctx, &protocol.SearchSignerDayRequest{DayS: dayS}); err != nil || day.GetDayS() != dayS {
			t.Fatalf("the day %v %v", day, err)
		}
		noCertificate := world.brokerTlsConfig()
		noCertificate.Certificates = nil
		anonymous := &http.Transport{TLSClientConfig: noCertificate}
		defer anonymous.CloseIdleConnections()
		refused, err := computeservice.NewSearchSignerHttpClient("https://"+signerAddress, &http.Client{Transport: anonymous}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := refused.Reports(ctx); err == nil {
			t.Fatal("a client with no certificate was answered")
		}
		// the jobs' lock is held on the signer's database by this block's leader, once it leads
		for leading, timeout := false, time.After(hostTestStepTimeout); !leading; {
			select {
			case value := <-metrics.leader:
				leading = value == 1
			case <-timeout:
				t.Fatal("the block never took the jobs' lead")
			}
		}
		if held := hostTestJobLockHeld(t, ctx); !held {
			t.Fatal("no session holds the jobs' lock while the block runs")
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(hostTestStepTimeout):
			t.Fatal("RunHost did not return")
		}
		if held := hostTestJobLockHeld(t, ctx); held {
			t.Fatal("the jobs' lock outlived the block's drain")
		}
	})
}

// Whether a session holds the jobs' advisory lock: one session trying it is refused while another holds it.
func hostTestJobLockHeld(t testing.TB, ctx context.Context) bool {
	taken := false
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended('searchsigner.jobs', 0))`).Scan(&taken))
		if taken {
			_, err := conn.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended('searchsigner.jobs', 0))`)
			server.Raise(err)
		}
	}, server.OptReadWrite(), server.OptNoRetry())
	return !taken
}

// The persistence reader on a real Redis answers what CONFIG GET says of every node: a snapshot rule set reads as
// snapshots, the append-only file on as on.
func TestSearchSignerRedisPersistenceReadsTheInstance(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		persistence, err := hostRedisPersistence(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var save, appendOnly map[string]string
		server.Redis(ctx, func(client server.RedisClient) {
			var err error
			save, err = client.ConfigGet(ctx, "save").Result()
			server.Raise(err)
			appendOnly, err = client.ConfigGet(ctx, "appendonly").Result()
			server.Raise(err)
		})
		if persistence.Snapshots != (save["save"] != "") || persistence.AppendOnly != (appendOnly["appendonly"] != "no") {
			t.Fatalf("read %+v from save %q and appendonly %q", persistence, save["save"], appendOnly["appendonly"])
		}
		// a signer on an instance that keeps anything does not start
		if !persistence.Off() {
			world := newHostTestWorld(t)
			deps := world.deps(core.NewDb())
			deps.RedisPersistence = nil
			deps.SchemaReady = func(ctx context.Context) (bool, string, error) { return true, "", nil }
			engine, err := NewHost(ctx, nil, deps)
			if err != nil {
				t.Fatal(err)
			}
			defer engine.Close()
			if engine.Ready() {
				t.Fatal("a signer started on a Redis that keeps snapshots or an append-only file")
			}
		}
	})
}

// The settings the block runs under take the switch the block's config gives, the caller's own left as they were.
func TestSearchSignerHostTakesTheSigningSwitch(t *testing.T) {
	runHostTestDatabase(t, func(t testing.TB, ctx context.Context) {
		if _, err := server.ApplySearchSignerDbMigrations(ctx, nil); err != nil {
			t.Fatal(err)
		}
		world := newHostTestWorld(t)
		settings := DefaultHostSettings()
		for _, on := range []bool{false, true} {
			deps := world.deps(core.NewDb())
			deps.Redis = sidecarhost.NewRedis(nil)
			deps.SchemaReady = nil
			deps.JobLock = hostTestNoLock{}
			deps.SigningEnabled = func() bool { return on }
			engine, err := NewHost(ctx, settings, deps)
			if err != nil {
				t.Fatal(err)
			}
			if !engine.Ready() {
				t.Fatalf("not ready: %s", engine.Waiting())
			}
			if engine.Signer().Settings().Enabled != on || settings.Engine.Signer.Enabled {
				t.Fatalf("signing %t from the switch %t; the caller's settings %t", engine.Signer().Settings().Enabled, on, settings.Engine.Signer.Enabled)
			}
			engine.Close()
		}
	})
}

// A jobs' lock that is always held elsewhere, for a test that starts no pass.
type hostTestNoLock struct{}

func (hostTestNoLock) Hold(ctx context.Context, lead func(leadCtx context.Context)) (bool, error) {
	return false, nil
}

var _ searchsigner.SearchSignerJobLock = hostTestNoLock{}
