// Connection announcements own connection registration, measurement, and the
// final model cleanup for one accepted client transport.
package connect

import (
	"context"
	// "fmt"
	"math"
	"net/netip"
	"runtime"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	clientconnect "github.com/urnetwork/connect"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/internal/timersweep"
	"github.com/urnetwork/server/model"
)

// connectionNewCounter splits reconnects into drain-excused (benign, caused by
// a server drain / migrate) vs organic, so a deploy's reliability impact shows
// up as excused instead of a score dip (CONNECTDRAIN2.md §3.5)
var connectionNewCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "connection_new",
		Help:      "New (non-established) connection syncs, split by whether a drain excuse marker was consumed",
	},
	[]string{"excused"},
)

var drainExcusesConsumedCounter = prometheus.NewCounter(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "drain_excuses_consumed",
		Help:      "Drain excuse markers consumed by the announce new-connection branch",
	},
)

var connectionSyncReadFailuresCounter = prometheus.NewCounter(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "connection_sync_read_failures_total",
		Help:      "Sync rounds of live connection announcements whose read failed; the round was retried later and the transport kept",
	},
)

// The announcement workers' writes, by operation: the measurement publisher's
// database write, the verify egress lease refresh and clear in Redis, and the
// sync rounds' record or clear of a connection's address facts.
var connectionWorkerFailuresCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "connection_worker_failures_total",
		Help:      "Writes of live connection announcement workers that failed; the write was retried later and the transport kept",
	},
	[]string{"operation"},
)

const (
	connectionWorkerOperationMeasurementWrite  = "measurement_write"
	connectionWorkerOperationVerifyEgressLease = "verify_egress_lease"
	connectionWorkerOperationConnectionAddress = "connection_address"
)

// How long registered connections live, from the commit of their row to their
// final disconnect. A connection's row is deleted as it closes (owner,
// 2026-12-10), so this aggregate, with no label, is what remains of the closed
// connections' lifetimes that the connect storm diagnostic read from their
// rows (monitor pg/connects-rate).
var connectionLifetimeHistogram = prometheus.NewHistogram(
	prometheus.HistogramOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "connection_lifetime_seconds",
		Help:      "Lifetimes of registered connections, from the commit of their row to their final disconnect, which deletes the row",
		// 1 s to about 36 hours
		Buckets: prometheus.ExponentialBuckets(1, 2, 18),
	},
)

func init() {
	prometheus.MustRegister(connectionNewCounter)
	prometheus.MustRegister(drainExcusesConsumedCounter)
	prometheus.MustRegister(connectionSyncReadFailuresCounter)
	prometheus.MustRegister(connectionWorkerFailuresCounter)
	prometheus.MustRegister(connectionLifetimeHistogram)
	for _, operation := range []string{
		connectionWorkerOperationMeasurementWrite,
		connectionWorkerOperationVerifyEgressLease,
		connectionWorkerOperationConnectionAddress,
	} {
		connectionWorkerFailuresCounter.WithLabelValues(operation)
	}
}

// connectionCleanupTimeout bounds the detached database/redis cleanup that
// runs after the transport context has been canceled. Cleanup must outlive the
// transport, but it must not be able to leave a postgres transaction waiting
// forever if the process loses a response between UPDATE and COMMIT.
const connectionCleanupTimeout = 30 * time.Second

func connectionCleanupContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), connectionCleanupTimeout)
}

func DefaultConnectionAnnounceSettings() *ConnectionAnnounceSettings {
	return &ConnectionAnnounceSettings{
		SyncConnectionTimeout: model.ReliabilityBlockDuration / 2,
		SyncRetryMaxTimeout:   2 * model.ReliabilityBlockDuration,
		LocationRetryTimeout:  5 * time.Minute,
		// PeerRegisterTtl is derived from ExchangeResidentTtl in
		// NewConnectHandler (must equal the heartbeat refresh ttl or
		// disconnect detection is delayed); this default is a placeholder.
		PeerRegisterTtl: 300 * time.Second,
		// a client admitted after its announce: looked for from 100 ms,
		// doubling to 2 s, for up to 30 s (registerWhenResident)
		PeerRegisterResidentPollTimeout:    100 * time.Millisecond,
		PeerRegisterResidentPollMaxTimeout: 2 * time.Second,
		PeerRegisterResidentWait:           30 * time.Second,
		// overridden in NewConnectHandler from ExchangeSettings.EnableNetworkPeers
		// (the single source of truth); this default is only the pre-wiring value.
		EnableNetworkPeers:     false,
		EnableDrainExcuse:      false,
		MaxLatencyCount:        16,
		MinTestTimeout:         12 * time.Hour,
		MaxTestTimeout:         24 * time.Hour,
		TestRetryTimeout:       5 * time.Minute,
		MaxUnfinishedTestCount: 4,

		MaxClientUnfinishedSpeedCount: 8,
		ClientUnfinishedSpeedTimeout:  24 * time.Hour,

		LatencySampleWindowCount: 4,
		SpeedSampleWindowCount:   4,

		PassiveSpeedWindowDuration: 5 * time.Second,
		PassiveSpeedMinByteCount:   512 * model.Kib,
		// aligned with the `bytesPerSecondCutoff` used by provider ranking
		SyntheticSpeedBytesPerSecond: 4 * model.Mib,
		SyntheticSpeedTimeout:        60 * time.Second,

		Batch: *DefaultConnectionAnnounceBatchSettings(),
	}
}

type ConnectionAnnounceSettings struct {
	SyncConnectionTimeout time.Duration
	// a sync round whose read failed, or a worker write that failed, is
	// retried after SyncConnectionTimeout, doubling with each further
	// consecutive failure up to this bound
	SyncRetryMaxTimeout  time.Duration
	LocationRetryTimeout time.Duration
	// ttl for the network peer registration made at announce
	PeerRegisterTtl time.Duration
	// for a connection whose announce found no resident yet: how soon it looks
	// again, the backoff's bound, and how long it keeps looking before the
	// resident's heartbeat is left to register the client
	// (registerWhenResident)
	PeerRegisterResidentPollTimeout    time.Duration
	PeerRegisterResidentPollMaxTimeout time.Duration
	PeerRegisterResidentWait           time.Duration
	// set from ExchangeSettings.EnableNetworkPeers in NewConnectHandler (the
	// single network-peers switch); gates the announce-time peer registration
	EnableNetworkPeers bool
	// set from ExchangeSettings.EnableDrainExcuse in NewConnectHandler (the
	// single drain-excuse switch); gates consuming drain excuse markers in the
	// new-connection branch (CONNECTDRAIN2.md §3.1)
	EnableDrainExcuse bool
	MaxLatencyCount   int
	MinTestTimeout    time.Duration
	MaxTestTimeout    time.Duration
	// how long a connection waits for the result of a test before it starts
	// another, doubling with each further test in a row without one. From
	// `MaxUnfinishedTestCount` in a row the wait is the ordinary one between
	// two finished tests (transport_announce_measurement_pace.go).
	TestRetryTimeout       time.Duration
	MaxUnfinishedTestCount int
	// the speed tests without a result that a client is sent at most in
	// `ClientUnfinishedSpeedTimeout`, over all of its connections
	MaxClientUnfinishedSpeedCount int
	ClientUnfinishedSpeedTimeout  time.Duration

	LatencySampleWindowCount int
	SpeedSampleWindowCount   int

	// passive speed measures the actual traffic rate in windows of
	// `PassiveSpeedWindowDuration`, and updates the speed result whenever a
	// new maximum is reached. Windows that move less than
	// `PassiveSpeedMinByteCount` are not counted as samples. The windows run
	// only while the client provides.
	PassiveSpeedWindowDuration time.Duration
	PassiveSpeedMinByteCount   ByteCount
	// a connection that has not passively demonstrated at least
	// `SyntheticSpeedBytesPerSecond` after `SyntheticSpeedTimeout` runs a
	// synthetic speed test. Connections with faster active traffic prove
	// their speed passively and are never disrupted by a synthetic test
	// (during a test the client transport echoes all messages upstream
	// instead of delivering them).
	SyntheticSpeedBytesPerSecond ByteCount
	SyntheticSpeedTimeout        time.Duration

	// the batcher the handler makes from these settings, which commits the
	// announcements' sync round reads and stats writes, verify egress lease
	// refreshes and measurement writes in groups
	// (transport_announce_batch.go)
	Batch ConnectionAnnounceBatchSettings

	// LifecycleStarted and LifecycleDone are optional, nonblocking observers
	// for test fixtures that must join asynchronous connection cleanup. They
	// are nil in production.
	LifecycleStarted func()
	LifecycleDone    func()
	// Synchronous test barrier after the Redis recorder returns.
	reliabilityStatsRecordedForTest func(server.Id, model.ClientReliabilityStats)
	// Runs after the fresh connection identity and initial samples are admitted.
	connectionRegisteredForTest func(*ConnectionAnnounce)
	// Runs after the announce looked up the client's resident for its peer
	// registration, with whether it found one.
	peerRegisterLookedUpForTest func(found bool)
	// Runs when registerWhenResident found the client's resident, with whether
	// it registered the client.
	peerRegisterResidentFoundForTest func(registered bool)
	// Runs after the final model cleanup with the connection and the result of
	// its disconnect.
	connectionDisconnectedForTest func(server.Id, error)
	// Replaces connectionVerifySettings.
	verifySettingsForTest func() (*model.VerifySettings, bool)
	// Observes each provider liveness lease write's outcome for the connection.
	livenessLeaseWrittenForTest func(outcome string)
	// Replaces the process's lease writer.
	livenessLeaseWriterForTest *providerLivenessLeaseWriter
	// Observe each arm and fire of the announcement's sweep timers, by kind:
	// announceTimerWindow, announceTimerSync, announceTimerTest and
	// announceTimerVerify. An arm is reported just before it is made.
	announceTimerArmedForTest func(kind string, timeout time.Duration)
	announceTimerFiredForTest func(kind string)

	// the process's timer sweep, set from the exchange in NewConnectHandler.
	// The announce window, the sync rounds, the test schedule, the verify
	// egress refreshes and the passive samples wait on it, each firing at its
	// deadline or at most one sweep tick after it (LBALTOPT2.md §8.1). Nil
	// gives each of those timers a sweep of its own.
	timerSweep *timersweep.Sweep
	// the handler's batcher, made from Batch in NewConnectHandler. Nil, as
	// for an announcement a test builds, uses the process's default batcher.
	batcher *connectionAnnounceBatcher
}

type LatencyTest struct {
	TestId server.Id
}

// The writer sends the requested bytes as probes between a start and a stop
// control. A response counts only when the probes the reader got back between
// the echoed controls total exactly that.
type SpeedTest struct {
	TestId         uint32
	TotalByteCount model.ByteCount
}

// Speed probes share their exact wire grammar with the client. Real Transfer
// frames interleaved by the writer remain data at both ends of the connection.
const speedTestProbeByteCount = clientconnect.TransportSpeedTestProbeByteCount

func setSpeedTestProbeHeader(probe []byte, testId uint32) {
	clientconnect.SetTransportSpeedTestProbeHeader(probe, testId)
}

func isSpeedTestProbe(message []byte, testId uint32) bool {
	return clientconnect.IsTransportSpeedTestProbe(message, testId)
}

func DefaultTestConfig() *TestConfig {
	return &TestConfig{
		MaxLatencyCount: 2,
		// warm up then test
		MaxSpeedCount:       2,
		SpeedTotalByteCount: 512 * model.Kib,
	}
}

func V0TestConfig() *TestConfig {
	return &TestConfig{
		MaxLatencyCount: 0,
		MaxSpeedCount:   0,
	}
}

type TestConfig struct {
	MaxLatencyCount     int
	MaxSpeedCount       int
	SpeedTotalByteCount ByteCount
}

func (self *TestConfig) AllowLatency() bool {
	return 0 < self.MaxLatencyCount
}

func (self *TestConfig) AllowSpeed() bool {
	return 0 < self.MaxSpeedCount
}

// Owns the asynchronous model registration and all measurement children for
// one transport. Packet counters and measurement responses take only stateLock.
// One joined child publishes a bounded, cumulative scalar snapshot, so neither
// a packet callback nor its state lock waits for a measurement transaction.
// Close is nonjoining; the handler owner uses CloseAndWait.
type ConnectionAnnounce struct {
	ctx           context.Context
	cancel        context.CancelFunc
	networkId     server.Id
	clientId      server.Id
	clientAddress string
	// ipFamilyIntent is the family the transport declared it intends to
	// prove: 0 (legacy), 4 or 6. Recorded with the connection; the observed
	// family is derived from clientAddress at the model.
	ipFamilyIntent int
	// the client's app version from its auth, for the provider rollout gauge
	// (providerVersionConnection); "" when it sent none
	appVersion string
	// the transport declared its client intends to provide publicly
	// (provider_intent.go): its row records its address as it connects, as
	// for a client whose registered provide modes provide
	provideIntent bool
	handlerId     server.Id
	// the handler's reconcile, which holds this connection's row from its
	// registration until the end of its final disconnect; nil without a
	// handler owner (transport_announce_reconcile.go)
	connectionReconcile *handlerConnectionReconcile
	announceTimeout     time.Duration

	settings *ConnectionAnnounceSettings

	startTime time.Time

	stateLock           sync.Mutex
	connectionId        *server.Id
	receiveMessageCount uint64
	receiveByteCount    ByteCount
	sendMessageCount    uint64
	sendByteCount       ByteCount
	// whether the client provides for discovery (Public or Network), as the
	// announcement last read it: the connection is measured only while it
	// does (owner, 2026-12-10)
	providing bool

	measurementWake     chan struct{}
	measurementSnapshot connectionMeasurements
	measurementPending  bool
	measurementsClosed  bool

	latencyCount int
	latencyTest  *LatencyTest
	// zero until the writer takes the current test, whose result counts only
	// from then on
	latencyTestSendTime time.Time
	latencyPace         connectionTestPace
	minLatencyMillis    uint64
	speedCount          int
	speedTestId         uint32
	speedTest           *SpeedTest
	// as latencyTestSendTime
	speedTestSendTime time.Time
	speedPace         connectionTestPace
	// whether the client's unfinished speed tests hold one of this connection
	clientSpeedTestCounted bool
	maxBytesPerSecond      model.ByteCount

	passiveWindowStartTime        time.Time
	passiveWindowSendByteCount    ByteCount
	passiveWindowReceiveByteCount ByteCount
	passiveMaxBytesPerSecond      ByteCount
	// whether the publisher has a window open, which it closes with a sample.
	// It opens them only while the client provides.
	passiveWindowOpen bool
	// a client that began to provide waits for its first closed window before
	// a synthetic speed test: until then nobody has sampled its connection
	syntheticSpeedHeld bool
	// what the connection moved while no window sampled it, and whether that
	// alone showed SyntheticSpeedBytesPerSecond (addUnsampledWithLock)
	unsampledSend        unsampledBurst
	unsampledReceive     unsampledBurst
	unsampledSpeedProven bool

	// while now is before this time, a provide key change is not counted as
	// `ProvideChangedCount`: the sync consumed a drain excuse marker, and the
	// first re-announce after a drain-caused reconnect is mechanical, not a
	// real provide flap. Only touched by the run goroutine's sync loop.
	provideChangeSuppressUntil time.Time

	testConfig         *TestConfig
	PendingLatencyTest chan *LatencyTest
	PendingSpeedTest   chan *SpeedTest

	workerStateLock sync.Mutex
	workerClosing   bool
	workerGroup     sync.WaitGroup
	done            chan struct{}

	beforeWorkersWaitForTest func()
	// Nil in production. Tests hold an acquired transaction before its sample
	// write, after the packet-state lock has been released.
	beforeMeasurementWriteForTest func()
	measurementPublishedForTest   func(connectionMeasurements)
}

// Scalar event values become cumulative counts and capped integer averages
// under stateLock. A publisher copies this whole snapshot before durable work;
// coalescing never discards a sample's contribution or the other metric.
type connectionMeasurements struct {
	connectionId       server.Id
	latency            bool
	latencyMillis      uint64
	latencySampleCount uint64
	speed              bool
	bytesPerSecond     ByteCount
	speedSampleCount   uint64
}

// The announcement of a transport that a ConnectHandler owns, the only kind in
// production: connectionReconcile is that handler's, holds the row while the
// transport lives, and retires it if its final disconnect fails. ipFamilyIntent
// is the address family the transport declared it intends to prove (0, 4 or
// 6), appVersion the client's app version from its auth, and provideIntent
// whether the transport declared provide intent. Tests announce without a
// reconcile through NewConnectionAnnounce* (transport_announce_testing_test.go).
func newConnectionAnnounceWithReconcile(
	ctx context.Context,
	cancel context.CancelFunc,
	networkId server.Id,
	clientId server.Id,
	clientAddress string,
	ipFamilyIntent int,
	appVersion string,
	provideIntent bool,
	handlerId server.Id,
	connectionReconcile *handlerConnectionReconcile,
	announceTimeout time.Duration,
	testConfig *TestConfig,
	settings *ConnectionAnnounceSettings,
) *ConnectionAnnounce {
	announce := &ConnectionAnnounce{
		ctx:                    ctx,
		cancel:                 cancel,
		networkId:              networkId,
		clientId:               clientId,
		clientAddress:          clientAddress,
		ipFamilyIntent:         ipFamilyIntent,
		appVersion:             appVersion,
		provideIntent:          provideIntent,
		handlerId:              handlerId,
		connectionReconcile:    connectionReconcile,
		announceTimeout:        announceTimeout,
		settings:               settings,
		testConfig:             testConfig,
		startTime:              time.Now(),
		passiveWindowStartTime: time.Now(),
		PendingLatencyTest:     make(chan *LatencyTest),
		PendingSpeedTest:       make(chan *SpeedTest),
		measurementWake:        make(chan struct{}, 1),
		done:                   make(chan struct{}),
	}
	lifecycleStarted := settings.LifecycleStarted
	lifecycleDone := settings.LifecycleDone
	if lifecycleStarted != nil {
		lifecycleStarted()
	}
	go func() {
		defer close(announce.done)
		if lifecycleDone != nil {
			defer lifecycleDone()
		}
		server.HandleError(announce.run, cancel)
	}()
	return announce
}

// Starts one child only while the announcement lifecycle still accepts work.
// A raise ends that child only and leaves the client's transport connected.
// The children write measurements and verify leases, and a failed database
// or Redis write says nothing about the connection: canceling the transport
// for it would disconnect every live client whose write fell in an outage.
func (self *ConnectionAnnounce) startWorker(run func()) bool {
	self.workerStateLock.Lock()
	defer self.workerStateLock.Unlock()
	if self.workerClosing {
		return false
	}
	self.workerGroup.Add(1)
	go server.HandleError(func() {
		defer self.workerGroup.Done()
		run()
	})
	return true
}

// Closes child admission before joining every previously admitted worker.
func (self *ConnectionAnnounce) closeWorkersAndWait() {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.measurementsClosed = true
		self.measurementPending = false
		self.endTestsWithLock()
	}()
	self.workerStateLock.Lock()
	self.workerClosing = true
	self.workerStateLock.Unlock()
	if self.beforeWorkersWaitForTest != nil {
		self.beforeWorkersWaitForTest()
	}
	self.workerGroup.Wait()
}

// Runs registration until cancellation, then joins every child before the
// uncanceled final model cleanup. Completion is published only after cleanup.
func (self *ConnectionAnnounce) run() {
	var cleanup func()
	defer func() {
		self.cancel()
		self.closeWorkersAndWait()
		if cleanup != nil {
			cleanup()
		}
	}()
	if 0 < self.announceTimeout {
		model.SetPendingNetworkClientConnection(self.ctx, self.clientId, self.announceTimeout+5*time.Second)
		// both halves of the window on the sweep: the registration comes at
		// most two ticks after the window, well inside the pending marker's
		// five seconds of slack
		self.announceTimerArmedForTest(announceTimerWindow, self.announceTimeout/2)
		announceWait := self.settings.timerSweep.NewTimer(self.announceTimeout / 2)
		defer announceWait.Stop()
		select {
		case <-self.ctx.Done():
			return
		case <-announceWait.C:
			self.announceTimerFiredForTest(announceTimerWindow)
		}

		if self.testConfig.AllowLatency() || self.testConfig.AllowSpeed() {
			nextLatency := false
			nextSpeed := false
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				if self.latencyTest == nil && self.speedTest == nil {
					if self.testConfig.AllowLatency() {
						nextLatency = true
					} else if self.allowSyntheticSpeedWithLock() {
						nextSpeed = true
					}
				}
			}()
			if nextLatency || nextSpeed {
				provideModes, err := model.GetProvideModes(self.ctx, self.clientId)
				if err == nil && provideModes[model.ProvideModePublic] {
					if nextLatency {
						self.nextLatency()
					} else if nextSpeed {
						self.nextSpeed()
					}
				}
			}
		}

		self.announceTimerArmedForTest(announceTimerWindow, self.announceTimeout/2)
		announceWait.Reset(self.announceTimeout / 2)
		select {
		case <-self.ctx.Done():
			return
		case <-announceWait.C:
			self.announceTimerFiredForTest(announceTimerWindow)
		}
	}

	// FIXME remove ip
	// glog.Infof("[t]announce %s [%s]\n", self.clientId, self.clientAddress)

	// Whether the client provides as it connects: its transport declared
	// provide intent, or the provide modes it registered provide for
	// discovery (the announce window gives a reconnecting client's provide
	// time to land). Only then does its row record the address facts and is
	// the connection located; a client that does not provide leaves no
	// address data on the server, and the sync rounds below record them if
	// it starts (owner, 2026-12-10). A read that fails is no provide modes:
	// the first round reads them again.
	providing := self.provideIntent
	if !providing {
		if readErr := self.recoverLiveCall(func() {
			provideModes, err := model.GetProvideModes(self.ctx, self.clientId)
			providing = err == nil && providesForDiscovery(provideModes)
		}); readErr != nil {
			providing = false
		}
	}
	self.setProviding(providing)

	// verify egress feeder (observed source ip, sn/VALIDATOR.md §8): while
	// its client provides, this connection's observed address is a candidate
	// provider egress for `/verify` source-ip attribution
	// (transport_announce_verify_lease.go).
	// The settings resolve before the connection row commits: they raise when
	// verify.yml cannot be read, and a raise after the commit but before the
	// cleanup below is registered would leave the row connected.
	resolveVerifySettings := connectionVerifySettings
	if self.settings.verifySettingsForTest != nil {
		resolveVerifySettings = self.settings.verifySettingsForTest
	}
	verifySettings, verifyEnabled := resolveVerifySettings()
	verifyEgressIp, verifyEgressOk := netip.Addr{}, false
	if verifyEnabled {
		verifyEgressIp, verifyEgressOk = model.ParseVerifyEgressIp(self.clientAddress)
	}

	// FIXME compute expected latency between client and this edge
	// FIXME store edge coordinated in the config as host variables
	// FIXME pass the host coordinate in here so the expected latency can be set
	// The handler's reconcile holds the row from the moment its id returns. A
	// registration that raises after its commit ends unheld, and the reconcile
	// retires the row it may have left.
	var connectionId server.Id
	var clientAddressHash [32]byte
	var err error
	func() {
		var heldConnectionId *server.Id
		endConnect := self.connectionReconcile.beginConnect()
		defer func() {
			endConnect(heldConnectionId)
		}()
		connectionId, clientAddressHash, err = controller.ConnectNetworkClientWithOptions(
			self.ctx,
			self.clientId,
			self.clientAddress,
			self.handlerId,
			self.settings.LocationRetryTimeout,
			&model.ConnectNetworkClientOptions{
				IpFamilyIntent:          self.ipFamilyIntent,
				Providing:               providing,
				AuthenticatedNetworkIds: []server.Id{self.networkId},
			},
		)
		if err == nil {
			heldConnectionId = &connectionId
		}
	}()
	if err != nil {
		// the client address hash is not logged: a peppered hash of an ipv4
		// address is reversible over the address space (owner 2026-12-01: no
		// logs, full stop)
		glog.Infof("[t]could not connect client. err = %s\n", err)
		return
	}
	// the connection's verify egress lease; nil when verification is off or
	// the address cannot be attributed
	var verifyLease *connectionVerifyLease
	connectedTime := time.Now()
	// Registered as soon as the committed row's id exists, so a raise in any
	// later step still disconnects the row, exactly once. Handler retirement
	// does not cover a row whose handler is alive, so when this final
	// disconnect fails the release hands the row to the handler's reconcile.
	cleanup = func() {
		// whether the final disconnect was written; DisconnectNetworkClient
		// raises a failed write, and returns an error only for a row no longer
		// connected
		disconnectWritten := false
		defer func() {
			self.connectionReconcile.release(connectionId, disconnectWritten)
		}()
		server.HandleError(func() {
			// The transport is normally canceled before cleanup begins. Preserve
			// its values but detach cancellation, then add a hard bound so a lost
			// database response cannot strand an idle transaction indefinitely.
			cleanupCtx, cleanupCancel := connectionCleanupContext(self.ctx)
			defer cleanupCancel()
			// deletes the connection's row (owner, 2026-12-10)
			disconnectErr := model.DisconnectNetworkClient(cleanupCtx, connectionId)
			disconnectWritten = true
			connectionLifetimeHistogram.Observe(time.Since(connectedTime).Seconds())
			// the workers are joined: a lease that may be in place is
			// released, and none was ever written for a client that did not
			// provide
			if verifyLease != nil && verifyLease.held {
				model.ClearVerifyConnectionEgress(cleanupCtx, self.clientId, connectionId, verifyEgressIp, verifySettings)
			}
			if glog.V(1) {
				glog.Infof("[t]disconnect client\n")
			}
			if disconnectedForTest := self.settings.connectionDisconnectedForTest; disconnectedForTest != nil {
				disconnectedForTest(connectionId, disconnectErr)
			}
		})
	}

	if verifyEgressOk {
		verifyLease = newConnectionVerifyLease(self, connectionId, verifyEgressIp, verifySettings)
		// fed now, before the connection is registered, for a client that
		// provides as it connects
		verifyLease.set(providing)
	}

	self.setConnectionId(connectionId)
	self.startWorker(self.runMeasurementPublisher)
	// the device's last app version, off the announce path; a failed write
	// never ends the transport
	self.startWorker(func() {
		if versionErr := self.recoverLiveCall(func() {
			model.SetDeviceClientVersion(self.ctx, self.clientId, self.appVersion)
		}); versionErr != nil {
			glog.Infof("[t]could not set device client version. err = %s\n", versionErr)
		}
	})
	if registered := self.settings.connectionRegisteredForTest; registered != nil {
		registered(self)
	}

	// the provider rollout gauge, kept current from the provide modes each
	// sync below reads anyway
	providerVersion := newProviderVersionConnection(defaultProviderVersionConnections, self.appVersion)
	defer providerVersion.release()
	// the client's provider liveness lease, written by the process's writer
	// from now, pending the rounds below finding the client providing for
	// discovery (transport_announce_liveness_lease.go)
	livenessLeaseWriter := defaultProviderLivenessLeaseWriter
	if self.settings.livenessLeaseWriterForTest != nil {
		livenessLeaseWriter = self.settings.livenessLeaseWriterForTest
	}
	livenessLease := livenessLeaseWriter.begin(self.clientId, self.settings.livenessLeaseWrittenForTest)
	defer livenessLease.end()

	// register this client in the network peer registry, now that the
	// connection has survived the announce window. 2026-07-15 outage:
	// registration used to run on the resident nomination hot path, where
	// connection churn turned per-nomination publishes into a pubsub storm
	// (subscriber output buffers pushed redis nodes to maxmemory) and the
	// registry write then hung new connections against those full nodes.
	// Announce-time registration means churny connections that die before
	// announcing never publish a peer event at all. A failure here fails the
	// announce and tears down the connection (announce's contract) — the
	// panic propagates to run's HandleError cancel. Proxy clients do not pass
	// through announce and register via the resident heartbeat alone.
	// While the concurrent client limit is enforced, the client has counted
	// since its nomination's gate, by a hold that each registration here takes
	// over, so it counts once (model.AdmitNetworkPeer).
	// EnableNetworkPeers: see ExchangeSettings — network peers are disabled
	// 2026-07-15 pending a pubsub throughput redesign.
	if self.settings.EnableNetworkPeers {
		peerNetworkId, topLevel, profileCategory, peerProfile, peersEnabled := model.GetNetworkPeerProfile(self.ctx, self.clientId)
		// every client is counted whether or not the network's peers are on,
		// as the resident registers it; on an Embed plan with peers off only a
		// provider install is
		peerCategory, registered := profileCategory, false
		if topLevel && peerProfile != nil {
			peerCategory, registered = model.NetworkPeerRegistryCategory(self.ctx, peerNetworkId, profileCategory, peersEnabled)
		}
		if !registered {
			// not a device of its own, or one that nothing counts
		} else if peerCategory == model.NetworkPeerCategoryProvider {
			// a provider install is counted at once but is never a peer: no
			// metadata, events or subscriptions
			model.AddNetworkProviderPeer(self.ctx, peerNetworkId, self.clientId, self.settings.PeerRegisterTtl)
		} else if peerCategory != model.NetworkPeerCategoryProxy {
			// The announce runs beside the transport's nomination, and may come
			// first. Every other client is registered only once a nomination
			// admitted it, which its resident shows: the gate passes a client
			// that is registered already, so one registered before its own gate
			// would be let in whatever the count.
			// ttl 0: read-only lookup — extending the resident record's expiry
			// is the resident keepalive's job, not the announce's
			resident := model.GetResidentForClient(self.ctx, self.clientId, 0)
			if lookedUp := self.settings.peerRegisterLookedUpForTest; lookedUp != nil {
				lookedUp(resident != nil)
			}
			if resident != nil {
				self.registerAdmittedPeer(peerNetworkId, peerCategory, peerProfile, resident.ResidentId)
			} else {
				// no resident nominated yet: the transport nominates at its
				// own pace, a reconnect interval after a refused or failed
				// first nomination, so register once it exists
				// (registerWhenResident) rather than leave the admitted client
				// unlisted, and counted only by its gate's hold, until the
				// resident's first heartbeat
				self.startWorker(func() {
					self.registerWhenResident(peerCategory)
				})
			}
		}
	}
	// nothing is written to the connected sidecar set here: the resident's
	// nomination added a sidecar's client, and its poll keeps the entry
	// (model.AdmitSidecarClient)

	nextTestTime := server.NowUtc().Add(self.settings.MaxTestTimeout)
	nextTest := func() time.Duration {
		timeout := nextTestTime.Sub(server.NowUtc())
		if 0 < timeout {
			return timeout
		}
		self.startTest(func() (nextLatency bool, nextSpeed bool) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.scheduledTestWithLock()
		}())
		timeout = self.settings.nextTestTimeout()
		nextTestTime = server.NowUtc().Add(timeout)
		return timeout
	}

	established := self.announceTimeout == 0
	nextStartTime := server.NowUtc()
	// consecutive sync rounds whose read failed
	syncFailureCount := 0
	// whether the row records the connection's address facts, as it does
	// from the connect for a client that provides as it connects, and
	// consecutive failures to record or clear them
	addressRecorded := providing
	addressFailureCount := 0
	// whether the last read found the client providing publicly, which a
	// round's reliability stats follow
	statsProvideEnabled := false
	// One timer for the next test and one for the next sync round, each re-armed
	// only after it fires. A time.After for both on every round left the one
	// that did not fire in the timer heap, the test's for 12 to 24 hours. Both
	// wait on the sweep, outside the runtime's timer heaps: a round may start
	// a sweep tick late, and its stats cover the time from the last round's
	// end to its own, so no time is lost.
	testTimeout := nextTest()
	self.announceTimerArmedForTest(announceTimerTest, testTimeout)
	testTimer := self.settings.timerSweep.NewTimer(testTimeout)
	defer testTimer.Stop()
	syncTimeout := self.retryTimeout(syncFailureCount)
	self.announceTimerArmedForTest(announceTimerSync, syncTimeout)
	syncTimer := self.settings.timerSweep.NewTimer(syncTimeout)
	defer syncTimer.Stop()
	// a fired sync timer is re-armed after the round, for its outcome
	syncTimerFired := false
	for {
		if syncTimerFired {
			syncTimeout = self.retryTimeout(syncFailureCount)
			self.announceTimerArmedForTest(announceTimerSync, syncTimeout)
			syncTimer.Reset(syncTimeout)
			syncTimerFired = false
		}
		select {
		case <-self.ctx.Done():
			return
		case <-testTimer.C:
			self.announceTimerFiredForTest(announceTimerTest)
			testTimeout = nextTest()
			self.announceTimerArmedForTest(announceTimerTest, testTimeout)
			testTimer.Reset(testTimeout)
		case <-syncTimer.C:
			syncTimerFired = true
			self.announceTimerFiredForTest(announceTimerSync)
			roundEndTime := server.NowUtc()

			// FIXME need events to support kicking off connections from the model
			/*
				status := model.GetNetworkClientConnectionStatus(self.ctx, connectionId)
				if err := status.Err(); err != nil {
					glog.Infof("[t][%s]connection err = %s\n", connectionId, err)
					return
				}
			*/

			// The read comes first: a round whose read fails consumes nothing,
			// so the next round's provide changes and stats cover this one.
			var changedCount int
			var currentProvideModes map[model.ProvideMode]bool
			if readErr := self.recoverLiveCall(func() {
				// with the process's other due rounds, in one batch
				changedCount, currentProvideModes = self.batcher().getProvideKeyChanges(self.ctx, self.clientId, nextStartTime)
			}); readErr != nil {
				syncFailureCount += 1
				defaultLiveFailureLog.record(liveFailureOperationSyncRead, syncFailureCount, readErr)
				continue
			}
			syncFailureCount = 0
			startTime := nextStartTime
			nextStartTime = roundEndTime

			var receiveMessageCount uint64
			var receiveByteCount ByteCount
			var sendMessageCount uint64
			var sendByteCount ByteCount
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				receiveMessageCount = self.receiveMessageCount
				receiveByteCount = self.receiveByteCount
				sendMessageCount = self.sendMessageCount
				sendByteCount = self.sendByteCount
				self.receiveMessageCount = 0
				self.receiveByteCount = 0
				self.sendMessageCount = 0
				self.sendByteCount = 0
			}()

			stats := &model.ClientReliabilityStats{
				ReceiveMessageCount: receiveMessageCount,
				ReceiveByteCount:    receiveByteCount,
				SendMessageCount:    sendMessageCount,
				SendByteCount:       sendByteCount,
			}

			provideEnabled := currentProvideModes[model.ProvideModePublic]
			providerVersion.update(provideEnabled, nextStartTime)
			livenessLease.afterRead(currentProvideModes)

			// The address facts, measurements and verify lease follow
			// whether the client provides for discovery: a client that
			// starts providing has its address recorded and its connection
			// located from the address held in memory, so it is found
			// without reconnecting, and one that stops has them cleared
			// (owner, 2026-12-10). A write that fails keeps the transport
			// and is retried next round.
			providing := providesForDiscovery(currentProvideModes)
			self.setProviding(providing)
			if providing != addressRecorded {
				var addressErr error
				if raised := self.recoverLiveCall(func() {
					if providing {
						// a row no longer connected is neither recorded
						// nor retried
						_, addressErr = controller.RecordConnectionAddress(
							self.ctx,
							connectionId,
							self.clientAddress,
							self.ipFamilyIntent,
							self.settings.LocationRetryTimeout,
						)
					} else {
						model.ClearConnectionAddress(self.ctx, connectionId)
					}
				}); raised != nil {
					addressErr = raised
				}
				if addressErr != nil {
					addressFailureCount += 1
					defaultLiveFailureLog.record(liveFailureOperationConnectionAddress, addressFailureCount, addressErr)
				} else {
					addressFailureCount = 0
					addressRecorded = providing
				}
			}
			if verifyLease != nil {
				verifyLease.set(providing)
			}

			// stats only matter for providers: a round is recorded while
			// the client provides publicly, and once more for the change
			// that ends it, which invalidates its block. A client that does
			// not provide records none, though every client's provide
			// counts as a change (owner, 2026-12-10).
			recordStats := provideEnabled || (0 < changedCount && statsProvideEnabled)
			statsProvideEnabled = provideEnabled
			if recordStats {
				if established {
					if provideEnabled {
						self.startTest(func() (nextLatency bool, nextSpeed bool) {
							self.stateLock.Lock()
							defer self.stateLock.Unlock()
							return self.dueTestWithLock(time.Now())
						}())
					}

					// add reliability stats if all of:
					// 1. established provide public (no changes in block)
					// 2. established connection
					// 3. at least one message count
					// OR
					// 1. new connection (this will invalidate the block)
					// OR
					// 1. provide change (this will invalidate the block)

					stats.ConnectionEstablishedCount = 1
					if provideEnabled {
						stats.ProvideEnabledCount = 1
					}
					if 0 < changedCount {
						if server.NowUtc().Before(self.provideChangeSuppressUntil) {
							// the mechanical provide re-announce after a
							// drain-excused reconnect, not a real provide flap
						} else if self.settings.EnableDrainExcuse && model.HasDrainProvideChangeExcuse(self.ctx, self.clientId) {
							// this client is inside a drain window (marker
							// armed at drain broadcast); the change is the
							// mechanical re-announce. Only checked when a
							// change is present, so the hot path adds nothing
						} else {
							if glog.V(1) {
								glog.Infof("[t]provide change counted client=%s changed=%d enableExcuse=%t\n", self.clientId, changedCount, self.settings.EnableDrainExcuse)
							}
							stats.ProvideChangedCount = 1
						}
					}
				} else {
					established = provideEnabled
					if self.settings.EnableDrainExcuse && model.TakeDrainExcuse(self.ctx, self.clientId) != nil {
						// the reconnect was caused by a server drain / migrate
						// (CONNECTDRAIN2.md §3.1). Record it as excused so the
						// block stays valid, and suppress the mechanical
						// provide re-announce that follows
						stats.ConnectionExcusedNewCount = 1
						self.provideChangeSuppressUntil = server.NowUtc().Add(2 * model.ReliabilityBlockDuration)
						drainExcusesConsumedCounter.Inc()
						connectionNewCounter.WithLabelValues("true").Inc()
					} else {
						stats.ConnectionNewCount = 1
						connectionNewCounter.WithLabelValues("false").Inc()
					}
				}
				// record to redis only (never pg): the per-sync stats of every
				// connected provider were the single largest statement load on
				// the database. RollupClientReliabilityStats drains the redis
				// counters into `client_reliability` per block. With the
				// process's other due rounds, in one batch.
				self.batcher().recordReliabilityStats(self.ctx, model.ClientReliabilityStatsRecord{
					NetworkId:         self.networkId,
					ClientId:          self.clientId,
					ClientAddressHash: clientAddressHash,
					StatsStartTime:    startTime,
					StatsEndTime:      nextStartTime,
					Stats:             *stats,
				})
				if recorded := self.settings.reliabilityStatsRecordedForTest; recorded != nil {
					recorded(self.clientId, *stats)
				}
			}
		}
	}
}

// The kinds of the announcement's sweep timers, as its test observers name
// them.
const (
	announceTimerWindow = "window"
	announceTimerSync   = "sync"
	announceTimerTest   = "test"
	announceTimerVerify = "verify"
)

func (self *ConnectionAnnounce) announceTimerArmedForTest(kind string, timeout time.Duration) {
	if armed := self.settings.announceTimerArmedForTest; armed != nil {
		armed(kind, timeout)
	}
}

func (self *ConnectionAnnounce) announceTimerFiredForTest(kind string) {
	if fired := self.settings.announceTimerFiredForTest; fired != nil {
		fired(kind)
	}
}

// Runs one database or Redis read or write of a live announcement and returns
// its raise as an error. A raise in run() ends the announcement, and run
// cancels the client's transport as it returns: a database outage then
// disconnected every live connection whose sync fell in it, exactly while the
// disconnect writes could not commit (2026-10-13). A raise in a worker ends
// only the worker, because HandleError does not call the context.CancelFunc
// that startWorker hands it, so the connection silently lost its measurement
// writes or its verify lease refreshes for the rest of its life. A failed
// read or write says nothing about the connection, so the caller keeps going
// and retries. The announcement's own end still raises, and so does a
// programming fault: a runtime error, or a raise that is not an error.
func (self *ConnectionAnnounce) recoverLiveCall(call func()) (callErr error) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if self.ctx.Err() != nil {
			panic(r)
		}
		if _, fault := r.(runtime.Error); fault {
			panic(r)
		}
		err, ok := r.(error)
		if !ok {
			panic(r)
		}
		callErr = err
	}()
	call()
	return nil
}

// registerAdmittedPeer registers a client that a nomination admitted, by its
// registry category, which is any but a provider's. residentId is its
// resident's.
func (self *ConnectionAnnounce) registerAdmittedPeer(
	networkId server.Id,
	category model.NetworkPeerCategory,
	profile *model.NetworkPeer,
	residentId server.Id,
) {
	switch category {
	case model.NetworkPeerCategoryIsolated:
		// an isolated client (ACL group "isolated") is counted at once but is
		// never a peer: no metadata, events or subscriptions
		model.AddNetworkIsolatedPeer(self.ctx, networkId, self.clientId, self.settings.PeerRegisterTtl)
	case model.NetworkPeerCategorySidecar:
		// a device whose client is a declared no-egress sidecar's is counted
		// at once and never a peer either
		model.AddNetworkSidecarPeer(self.ctx, networkId, self.clientId, self.settings.PeerRegisterTtl)
	case model.NetworkPeerCategoryUnlisted:
		// a client of a network whose peers are off is counted at once and
		// never a peer either
		model.AddNetworkUnlistedPeer(self.ctx, networkId, self.clientId, self.settings.PeerRegisterTtl)
	case model.NetworkPeerCategoryClient:
		model.AddNetworkPeer(self.ctx, networkId, profile, residentId, self.settings.PeerRegisterTtl)
	}
}

// registerWhenResident registers the client once its resident exists, for a
// connection whose announce found none: its transport's first nomination was
// refused or failed (a draining exchange, a nomination race), or is still in
// flight. The resident's own heartbeat would register it, but only at its
// first refresh, ExchangeResidentTtl/4 (75 s) after it starts, and until then
// the admitted client was unlisted, and, before the concurrent client gate
// held a slot for it from its nomination (model.AdmitNetworkPeer), uncounted,
// so the network's concurrent client limit let one more client in. It looks
// with a backoff from
// PeerRegisterResidentPollTimeout, doubling up to PeerRegisterResidentPollMaxTimeout,
// for at most PeerRegisterResidentWait; past that the heartbeat registers it.
// It ends with the connection.
//
// When the resident exists it reads the client's profile again, as the
// heartbeat's re-add does, and registers only an active top-level client: a
// device removed from the network (or isolated) while this waited stays
// unregistered, though a nomination may still admit it until the removal's
// close reaches its transport (releaseRemovedClientSlot's rule that a removed
// client is never added back). So does one that is registered by another
// category than announcedCategory by then.
func (self *ConnectionAnnounce) registerWhenResident(announcedCategory model.NetworkPeerCategory) {
	deadline := time.Now().Add(self.settings.PeerRegisterResidentWait)
	poll := self.settings.PeerRegisterResidentPollTimeout
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(poll):
		}
		if resident := model.GetResidentForClient(self.ctx, self.clientId, 0); resident != nil {
			registered := false
			peerNetworkId, topLevel, profileCategory, peerProfile, peersEnabled := model.GetNetworkPeerProfile(self.ctx, self.clientId)
			if topLevel && peerProfile != nil {
				if peerCategory, counted := model.NetworkPeerRegistryCategory(self.ctx, peerNetworkId, profileCategory, peersEnabled); counted && peerCategory == announcedCategory {
					self.registerAdmittedPeer(peerNetworkId, peerCategory, peerProfile, resident.ResidentId)
					registered = true
				}
			}
			if found := self.settings.peerRegisterResidentFoundForTest; found != nil {
				found(registered)
			}
			return
		}
		if !time.Now().Before(deadline) {
			return
		}
		poll = min(2*poll, self.settings.PeerRegisterResidentPollMaxTimeout)
	}
}

// The wait before the next attempt after failureCount consecutive failures:
// the sync interval for none or one, then doubling up to SyncRetryMaxTimeout.
// The sync loop waits it between rounds, so a failed round retries at the
// next regular tick; the workers wait it before retrying a failed write.
func (self *ConnectionAnnounce) retryTimeout(failureCount int) time.Duration {
	timeout := self.settings.SyncConnectionTimeout
	maxTimeout := max(self.settings.SyncRetryMaxTimeout, timeout)
	for i := 1; i < failureCount && timeout < maxTimeout; i += 1 {
		timeout *= 2
	}
	return min(timeout, maxTimeout)
}

// Connect and API are separate processes, so the observed-egress writer must
// resolve the same canonical verify.yml settings as the API reader. Using the
// model defaults here creates a second, unkeyed Redis namespace whenever the
// deployment configures the required egress HMAC key.
func connectionVerifySettings() (*model.VerifySettings, bool) {
	if !controller.StEnabled() {
		return nil, false
	}
	return controller.VerifySettings(), true
}

// Sets whether the client provides for discovery, as the announcement read it.
// While it does not, the connection is neither tested nor sampled, and no
// measurement is admitted (addMeasurementsWithLock). A client that begins to
// provide starts a fresh passive window, so its first sample covers none of
// the time before, and wakes the publisher to open it. A window still open
// from when it last provided goes on instead.
func (self *ConnectionAnnounce) setProviding(providing bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	begins := providing && !self.providing
	self.providing = providing
	if begins && !self.passiveWindowOpen {
		self.passiveWindowStartTime = time.Now()
		self.passiveWindowSendByteCount = 0
		self.passiveWindowReceiveByteCount = 0
		self.syntheticSpeedHeld = true
		select {
		case self.measurementWake <- struct{}{}:
		default:
		}
	}
}

// Opens a passive window if the client provides and none is open, and reports
// whether it did. The publisher then arms the sample that closes it.
func (self *ConnectionAnnounce) openPassiveWindow() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.providing || self.passiveWindowOpen {
		return false
	}
	self.passiveWindowOpen = true
	return true
}

func (self *ConnectionAnnounce) isPassiveWindowOpen() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.passiveWindowOpen
}

// Installs the freshly minted registration identity and admits earlier samples
// in the same critical section as later responses. Identities are not reused.
func (self *ConnectionAnnounce) setConnectionId(connectionId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	self.connectionId = &connectionId
	self.measurementSnapshot = connectionMeasurements{connectionId: connectionId}
	self.addMeasurementsWithLock(connectionMeasurements{
		latency:        0 < self.latencyCount,
		latencyMillis:  self.minLatencyMillis,
		speed:          0 < self.speedCount,
		bytesPerSecond: self.maxBytesPerSecond,
	})
}

func (self *ConnectionAnnounce) ConnectionId() *server.Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	return self.connectionId
}

func (self *ConnectionAnnounce) ReceiveMessage(messageByteCount ByteCount) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	self.receiveMessageCount += 1
	self.receiveByteCount += messageByteCount
	self.passiveWindowReceiveByteCount += messageByteCount
	self.addUnsampledWithLock(&self.unsampledReceive, messageByteCount)
}

func (self *ConnectionAnnounce) SendMessage(messageByteCount ByteCount) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	self.sendMessageCount += 1
	self.sendByteCount += messageByteCount
	self.passiveWindowSendByteCount += messageByteCount
	self.addUnsampledWithLock(&self.unsampledSend, messageByteCount)
}

// Notes what one direction moved while no passive window samples it: while the
// client does not provide, and until its first window after it began to closes.
// A connection that was busy then has shown its speed and is not disrupted by a
// synthetic test, as when every connection was sampled all along.
func (self *ConnectionAnnounce) addUnsampledWithLock(burst *unsampledBurst, messageByteCount ByteCount) {
	if self.passiveWindowOpen && !self.syntheticSpeedHeld || self.unsampledSpeedProven || !self.testConfig.AllowSpeed() {
		return
	}
	window := self.settings.PassiveSpeedWindowDuration
	windowByteCount := self.settings.SyntheticSpeedBytesPerSecond * ByteCount(window/time.Millisecond) / 1000
	// a window may run a sweep tick long
	if burst.add(messageByteCount, windowByteCount/unsampledBurstStepCount, window+self.settings.timerSweep.Tick()) {
		self.unsampledSpeedProven = true
		self.unsampledSend = unsampledBurst{}
		self.unsampledReceive = unsampledBurst{}
	}
}

// The steps a window's bytes at the synthetic threshold are counted in. A
// window that holds them all holds the ends of this many steps, so the steps
// between the first and the last of those took no longer than the window.
const unsampledBurstStepCount = 8

// Finds the bursts of one direction that would have shown the synthetic
// threshold in a passive window, wherever that window began. It reads the clock
// once a step, 2.5 MiB with the default settings, and not for every message. It
// misses no such window. It also takes a burst that fills only 7 of 8 parts of
// one, which means a synthetic test fewer, never one more.
type unsampledBurst struct {
	// the bytes since the last step ended
	byteCount ByteCount
	// when the last steps ended, one fewer than unsampledBurstStepCount, the
	// oldest at stepIndex once all are there. Nil until a step ends, as it
	// stays for most connections.
	stepTimes []time.Time
	stepIndex int
}

// Adds bytes and reports whether they end a burst: unsampledBurstStepCount-1
// steps in at most timeout.
func (self *unsampledBurst) add(byteCount ByteCount, stepByteCount ByteCount, timeout time.Duration) bool {
	self.byteCount += byteCount
	if stepByteCount <= 0 || self.byteCount < stepByteCount {
		return false
	}
	now := time.Now()
	for stepByteCount <= self.byteCount {
		self.byteCount -= stepByteCount
		if len(self.stepTimes) < unsampledBurstStepCount-1 {
			self.stepTimes = append(self.stepTimes, now)
			continue
		}
		if now.Sub(self.stepTimes[self.stepIndex]) <= timeout {
			return true
		}
		self.stepTimes[self.stepIndex] = now
		self.stepIndex = (self.stepIndex + 1) % len(self.stepTimes)
	}
	return false
}

// samplePassiveSpeed closes the current passive window and updates the speed
// result when the window rate is a new maximum for the connection. The next
// window opens at once while the client provides; else none does until the
// client begins to.
func (self *ConnectionAnnounce) samplePassiveSpeed() {
	self.updateMeasurements(func() connectionMeasurements {
		now := time.Now()
		windowMillis := ByteCount(now.Sub(self.passiveWindowStartTime) / time.Millisecond)
		windowByteCount := max(self.passiveWindowSendByteCount, self.passiveWindowReceiveByteCount)
		self.passiveWindowStartTime = now
		self.passiveWindowSendByteCount = 0
		self.passiveWindowReceiveByteCount = 0
		self.passiveWindowOpen = self.providing
		self.syntheticSpeedHeld = false

		if windowByteCount < self.settings.PassiveSpeedMinByteCount {
			return connectionMeasurements{}
		}
		if windowMillis <= 0 {
			return connectionMeasurements{}
		}

		bytesPerSecond := 1000 * windowByteCount / windowMillis
		if self.passiveMaxBytesPerSecond < bytesPerSecond {
			self.passiveMaxBytesPerSecond = bytesPerSecond
			if glog.V(1) {
				glog.Infof("[ta][%s]passive speed %.2fmib/s\n", self.clientId, float64(bytesPerSecond)/float64(1024*1024))
			}
			return connectionMeasurements{speed: true, bytesPerSecond: bytesPerSecond}
		}
		return connectionMeasurements{}
	})
}

// a synthetic speed test runs only when the connection has not passively
// demonstrated `SyntheticSpeedBytesPerSecond` after `SyntheticSpeedTimeout`.
// Prefer passive samples from busy connections. Synthetic probes only add
// measurement traffic when the connection has not shown the threshold rate.
// The connection is sampled only while its client provides, so what it showed
// before counts too, and a client that began to provide waits for its first
// passive window. A test held back runs at the next sync round.
func (self *ConnectionAnnounce) allowSyntheticSpeedWithLock() bool {
	if !self.testConfig.AllowSpeed() {
		return false
	}
	if self.syntheticSpeedHeld || self.unsampledSpeedProven {
		return false
	}
	if self.settings.SyntheticSpeedBytesPerSecond <= self.passiveMaxBytesPerSecond {
		return false
	}
	if time.Now().Sub(self.startTime) < self.settings.SyntheticSpeedTimeout {
		return false
	}
	return true
}

// Requests shutdown without waiting for model cleanup. Internal callbacks may
// use this; the external connection owner must use CloseAndWait.
func (self *ConnectionAnnounce) Close() {
	self.cancel()
}

// Cancels the announcement and joins registration, child workers, and final
// model cleanup. It must be called by the external connection owner.
func (self *ConnectionAnnounce) CloseAndWait() {
	self.cancel()
	<-self.done
}

func (self *ConnectionAnnounce) nextLatency() {
	latencyTest := func() *LatencyTest {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.beginLatencyWithLock(time.Now())
	}()
	self.startWorker(func() {
		select {
		case <-self.ctx.Done():
		case self.PendingLatencyTest <- latencyTest:
		}
	})
}

func (self *ConnectionAnnounce) SendLatency(latencyTest *LatencyTest) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.latencyTest != nil && self.latencyTest.TestId == latencyTest.TestId {
		self.latencyTestSendTime = time.Now()
		self.latencyPace.send(connectionTestLatency)
		return true
	}
	return false
}

// Applies one matching latency response and publishes its completed sample
// without holding the lock used by ordinary packet counters.
func (self *ConnectionAnnounce) ReceiveLatency(latencyTest *LatencyTest) (success bool) {
	receiveTime := time.Now()
	nextLatency := false
	nextSpeed := false
	self.updateMeasurements(func() connectionMeasurements {
		measurements := connectionMeasurements{}
		if self.latencyTest != nil && self.latencyTest.TestId == latencyTest.TestId && !self.latencyTestSendTime.IsZero() {
			latencyMillis := uint64(max(0, (receiveTime.Sub(self.latencyTestSendTime)+time.Millisecond/2)/time.Millisecond))

			if glog.V(1) {
				glog.Infof("[ta][%s]latency %dms\n", self.clientId, latencyMillis)
			}

			self.latencyCount += 1
			if self.latencyCount == 1 || latencyMillis < self.minLatencyMillis {
				self.minLatencyMillis = latencyMillis
			}

			self.latencyTest = nil
			self.latencyPace.finish(connectionTestLatency)

			nextLatency = self.latencyCount < self.settings.MaxLatencyCount
			if !nextLatency {
				measurements.latency = true
				measurements.latencyMillis = self.minLatencyMillis
				if self.allowSyntheticSpeedWithLock() {
					nextSpeed = (self.speedCount == 0 && self.speedTest == nil)
				}
			}

			success = true
		}
		return measurements
	})
	if nextLatency {
		self.nextLatency()
	} else if nextSpeed {
		self.nextSpeed()
	}
	return
}

func (self *ConnectionAnnounce) nextSpeed() {
	speedTest := func() *SpeedTest {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.beginSpeedWithLock(time.Now())
	}()
	self.startWorker(func() {
		if !self.admitClientSpeedTest() {
			return
		}
		select {
		case <-self.ctx.Done():
		case self.PendingSpeedTest <- speedTest:
		}
	})
}

func (self *ConnectionAnnounce) SendSpeed(speedTest *SpeedTest) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.speedTest != nil && self.speedTest.TestId == speedTest.TestId {
		self.speedTestSendTime = time.Now()
		self.speedPace.send(connectionTestSpeed)
		return true
	}
	return false
}

// Applies one matching speed response and publishes its completed sample
// without holding the lock used by ordinary packet counters.
func (self *ConnectionAnnounce) ReceiveSpeed(speedTest *SpeedTest) (success bool) {
	receiveTime := time.Now()
	nextSpeed := false
	clientSpeedTestCounted := false
	self.updateMeasurements(func() connectionMeasurements {
		measurements := connectionMeasurements{}
		if speedTest != nil && self.speedTest != nil && self.speedTest.TestId == speedTest.TestId && self.speedTest.TotalByteCount == speedTest.TotalByteCount && !self.speedTestSendTime.IsZero() {
			testMillis := max(1, model.ByteCount((receiveTime.Sub(self.speedTestSendTime)+time.Millisecond/2)/time.Millisecond))
			bytesPerSecond := (1000*speedTest.TotalByteCount + testMillis/2) / testMillis

			if glog.V(1) {
				glog.Infof("[ta][%s]speed %.2fmib/s\n", self.clientId, float64(bytesPerSecond)/float64(1024*1024))
			}

			self.speedCount += 1
			if self.speedCount == 1 || self.maxBytesPerSecond < bytesPerSecond {
				self.maxBytesPerSecond = bytesPerSecond
			}

			self.speedTest = nil
			self.speedPace.finish(connectionTestSpeed)
			clientSpeedTestCounted = self.clientSpeedTestCounted
			self.clientSpeedTestCounted = false

			nextSpeed = self.speedCount < self.testConfig.MaxSpeedCount
			if !nextSpeed {
				measurements.speed = true
				measurements.bytesPerSecond = self.maxBytesPerSecond
			}

			success = true
		}
		return measurements
	})
	if clientSpeedTestCounted {
		// off the transport's reader, and finished also when the connection
		// ends meanwhile. One that already ends starts no worker: the count
		// then ends with its window
		self.startWorker(func() {
			clearCtx, clearCancel := connectionCleanupContext(self.ctx)
			defer clearCancel()
			model.ClearClientUnfinishedSpeedTests(clearCtx, self.clientId)
		})
	}
	if nextSpeed {
		self.nextSpeed()
	}
	return
}

// Applies one measurement state transition and admits its scalar result without
// waiting for the publisher. This is safe on the shared transport reader.
func (self *ConnectionAnnounce) updateMeasurements(updateWithLock func() connectionMeasurements) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.addMeasurementsWithLock(updateWithLock())
}

// Each fresh connection has one announcement and no preexisting measurement
// rows (ConnectNetworkClientWithOptions mints its id inside registration).
// Fold every sample in order before coalescing publication, retaining both
// metrics. Counts saturate at the database bigint limit; further samples for a
// saturated metric are ignored rather than wrapping or changing an unfenced
// value. Closing refuses admission and discards the final unpublished snapshot.
// A sample taken while the client does not provide is not admitted: only a
// provider's connection is measured (owner, 2026-12-10).
func (self *ConnectionAnnounce) addMeasurementsWithLock(measurements connectionMeasurements) {
	if self.connectionId == nil || self.measurementsClosed || !self.providing ||
		(self.ctx != nil && self.ctx.Err() != nil) || (!measurements.latency && !measurements.speed) {
		return
	}
	updated := false
	snapshot := &self.measurementSnapshot
	if measurements.latency && snapshot.latencySampleCount < math.MaxInt64 {
		snapshot.latencySampleCount++
		snapshot.latencyMillis = connectionMeasurementAverage(
			snapshot.latencyMillis, measurements.latencyMillis,
			snapshot.latencySampleCount, self.settings.LatencySampleWindowCount,
		)
		snapshot.latency = true
		updated = true
	}
	if measurements.speed && snapshot.speedSampleCount < math.MaxInt64 {
		snapshot.speedSampleCount++
		snapshot.bytesPerSecond = ByteCount(connectionMeasurementAverage(
			uint64(snapshot.bytesPerSecond), uint64(measurements.bytesPerSecond),
			snapshot.speedSampleCount, self.settings.SpeedSampleWindowCount,
		))
		snapshot.speed = true
		updated = true
	}
	if updated {
		snapshot.connectionId = *self.connectionId
		self.measurementPending = true
		select {
		case self.measurementWake <- struct{}{}:
		default:
		}
	}
}

// Computes floor(((window-1)*previous + sample)/window) without overflowing
// the intermediate product. A nonpositive configuration means a one-sample
// window; the first sample always replaces the initial zero value.
func connectionMeasurementAverage(previous, sample, sampleCount uint64, sampleWindowCount int) uint64 {
	window := min(sampleCount, uint64(max(1, sampleWindowCount)))
	if window <= 1 {
		return sample
	}
	if previous <= sample {
		return previous + (sample-previous)/window
	}
	difference := previous - sample
	value := previous - difference/window
	if difference%window != 0 {
		value--
	}
	return value
}

// Reuses the passive-sampling child as the only measurement database owner:
// one in-flight snapshot and one coalesced successor, with no additional worker
// per connection. A database stall may delay passive sampling, as before, but
// cannot delay the reader. Cancellation joins this child before model cleanup.
// A write that fails keeps the transport: the snapshot stays pending, and the
// latest one is written after the bounded backoff. Snapshots are cumulative
// and their count fence makes a replay idempotent, so nothing is lost.
func (self *ConnectionAnnounce) runMeasurementPublisher() {
	// one timer for the passive samples, re-armed after each fires: a
	// time.After per sample created a timer every window for each connection.
	// It waits on the sweep, so a window may run a sweep tick long; the sample
	// divides by the window's measured length. It is armed only while a window
	// is open, and both are nil until the client first provides: most clients
	// never do.
	var passiveSampleTimer *timersweep.Timer
	var passiveSample <-chan struct{}
	defer func() {
		if passiveSampleTimer != nil {
			passiveSampleTimer.Stop()
		}
	}()
	// consecutive failed writes; while a retry waits, no write is attempted
	writeFailureCount := 0
	var writeRetryTime <-chan time.Time
	for {
		if self.openPassiveWindow() {
			if passiveSampleTimer == nil {
				passiveSampleTimer = self.settings.timerSweep.NewTimer(self.settings.PassiveSpeedWindowDuration)
				passiveSample = passiveSampleTimer.C
			} else {
				passiveSampleTimer.Reset(self.settings.PassiveSpeedWindowDuration)
			}
		}
		passiveSampleDue := false
		select {
		case <-self.ctx.Done():
			return
		case <-self.measurementWake:
		case <-passiveSample:
			passiveSampleDue = true
		case <-writeRetryTime:
			writeRetryTime = nil
		}
		if self.ctx.Err() != nil {
			return
		}
		// A continuously ready wake must not postpone an expired sample timer.
		if !passiveSampleDue {
			select {
			case <-passiveSample:
				passiveSampleDue = true
			default:
			}
		}
		if passiveSampleDue {
			self.samplePassiveSpeed()
		}
		if writeRetryTime == nil {
			measurements, pending := func() (connectionMeasurements, bool) {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				if self.measurementsClosed || !self.measurementPending {
					return connectionMeasurements{}, false
				}
				self.measurementPending = false
				return self.measurementSnapshot, true
			}()
			if pending {
				if writeErr := self.recoverLiveCall(func() {
					if self.beforeMeasurementWriteForTest != nil {
						// a test holds this connection's own transaction
						self.writeMeasurements(measurements)
					} else {
						// with the process's other pending snapshots, in one
						// batch
						self.batcher().writeMeasurements(self.ctx, measurements)
					}
				}); writeErr != nil {
					writeFailureCount += 1
					defaultLiveFailureLog.record(liveFailureOperationMeasurementWrite, writeFailureCount, writeErr)
					func() {
						self.stateLock.Lock()
						defer self.stateLock.Unlock()
						if !self.measurementsClosed {
							self.measurementPending = true
						}
					}()
					writeRetryTime = time.After(self.retryTimeout(writeFailureCount))
				} else {
					writeFailureCount = 0
					if published := self.measurementPublishedForTest; published != nil {
						published(measurements)
					}
				}
			}
		}
		if passiveSampleDue && self.isPassiveWindowOpen() {
			passiveSampleTimer.Reset(self.settings.PassiveSpeedWindowDuration)
		}
	}
}

// Persists absolute cumulative values from the single publisher. The count
// fence makes replay after an ambiguous transaction result idempotent and
// prevents an older snapshot from regressing either metric independently.
func (self *ConnectionAnnounce) writeMeasurements(measurements connectionMeasurements) {
	writeConnectionMeasurements(self.ctx, measurements, self.beforeMeasurementWriteForTest)
}

// One snapshot's write in its own transaction, writeMeasurements' and a
// batch's for a snapshot that cannot share its statements. beforeWrite, nil
// in production, runs inside the transaction before its statements.
func writeConnectionMeasurements(ctx context.Context, measurements connectionMeasurements, beforeWrite func()) {
	server.Tx(ctx, func(tx server.PgTx) {
		if beforeWrite != nil {
			beforeWrite()
		}
		if measurements.latency {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_client_latency (connection_id, latency_ms, sample_count)
				VALUES ($1, $2, $3)
				ON CONFLICT (connection_id) DO UPDATE
				SET latency_ms = EXCLUDED.latency_ms, sample_count = EXCLUDED.sample_count
				WHERE network_client_latency.sample_count < EXCLUDED.sample_count
			`, measurements.connectionId, measurements.latencyMillis, measurements.latencySampleCount))
		}
		if measurements.speed {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_client_speed (connection_id, bytes_per_second, sample_count)
				VALUES ($1, $2, $3)
				ON CONFLICT (connection_id) DO UPDATE
				SET bytes_per_second = EXCLUDED.bytes_per_second, sample_count = EXCLUDED.sample_count
				WHERE network_client_speed.sample_count < EXCLUDED.sample_count
			`, measurements.connectionId, measurements.bytesPerSecond, measurements.speedSampleCount))
		}
	})
}

// The announcement's batcher: its handler's, or the process's default.
func (self *ConnectionAnnounce) batcher() *connectionAnnounceBatcher {
	if self.settings.batcher != nil {
		return self.settings.batcher
	}
	return defaultConnectionAnnounceBatcher
}
