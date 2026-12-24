package proxy

// The data plane of a unique-exit hosted proxy (HOSTED-PROXY-UNIQUE-EXIT.md §5,
// model/proxy_unique_exit_model.go):
//   - the device follows its exit assignment, and repins its location when the
//     provider changes (a replacement or a rotate);
//   - a parked proxy, an idle auto proxy whose exit failed, has its new exit
//     drawn when its device asks for its exit, which it does as it loads
//     (model.AllocateParkedProxyExit): the sweep draws none while nobody uses
//     the proxy;
//   - it confirms its exit through its own tunnel with the operator's /ip echo,
//     and the model compares the keyed address with the network's other
//     exits; a strict device in use confirms at every poll;
//   - repeated failed confirms report the exit unreachable, which the sweeper
//     replaces after the grace;
//   - while an auto proxy's exit is held, the device keeps checking it, and
//     the check that finds it answering gives it back to the proxy;
//   - the throughput share holds a pinned proxy to its provider's estimate
//     times UniqueExitSettings.ThroughputShare, so a scraper's load cannot take
//     a home's whole line.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

var proxyUniqueExitSharePoliced = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_proxy_unique_exit_share_policed_packets_total",
	Help: "WireGuard packets of unique-exit proxies dropped by the throughput share, by direction",
}, []string{"direction"})

func init() {
	prometheus.MustRegister(proxyUniqueExitSharePoliced)
}

// uniqueExitShare is a token bucket in bytes. A zero rate is unlimited: a
// provider with no throughput estimate has no share to hold it to.
type uniqueExitShare struct {
	mutex          sync.Mutex
	bytesPerSecond float64
	burst          float64
	tokens         float64
	last           time.Time
	now            func() time.Time
	sleep          func(ctx context.Context, d time.Duration) error
}

// the burst is a quarter second of the rate, never below the largest single
// read or write the proxy moves at once
const uniqueExitShareMinBurst = 64 * 1024

func newUniqueExitShare(now func() time.Time) *uniqueExitShare {
	return &uniqueExitShare{
		now: now,
		sleep: func(ctx context.Context, d time.Duration) error {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		},
	}
}

func (self *uniqueExitShare) setRate(bytesPerSecond float64) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.bytesPerSecond = max(0, bytesPerSecond)
	self.burst = max(uniqueExitShareMinBurst, self.bytesPerSecond/4)
	self.tokens = self.burst
	self.last = self.now()
}

func (self *uniqueExitShare) refillLocked(now time.Time) {
	if elapsed := now.Sub(self.last); 0 < elapsed {
		self.tokens = min(self.burst, self.tokens+elapsed.Seconds()*self.bytesPerSecond)
	}
	self.last = now
}

// allow spends n bytes if the bucket holds them, without waiting: for packets,
// which are dropped rather than queued when over the share.
func (self *uniqueExitShare) allow(n int) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.bytesPerSecond <= 0 {
		return true
	}
	self.refillLocked(self.now())
	if float64(n) <= self.tokens {
		self.tokens -= float64(n)
		return true
	}
	return false
}

// reserve spends n bytes now and returns how long to wait until they are
// covered. The tokens may go negative, which makes later callers wait in turn.
func (self *uniqueExitShare) reserve(n int) time.Duration {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.bytesPerSecond <= 0 {
		return 0
	}
	self.refillLocked(self.now())
	self.tokens -= float64(n)
	if 0 <= self.tokens {
		return 0
	}
	return time.Duration(-self.tokens / self.bytesPerSecond * float64(time.Second))
}

// wait spends n bytes, waiting as long as the share needs.
func (self *uniqueExitShare) wait(ctx context.Context, n int) error {
	if d := self.reserve(n); 0 < d {
		return self.sleep(ctx, d)
	}
	return nil
}

// chunk is how much of a write to pace at once, or 0 when the share is
// unlimited (no rate yet, or no estimate) and the write goes out whole.
func (self *uniqueExitShare) chunk() int {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.bytesPerSecond <= 0 {
		return 0
	}
	return max(1, int(self.burst))
}

// uniqueExitGate is a strict unique-exit device's fail-closed switch
// (HOSTED-PROXY-RESIDENTIAL-LOCK.md): while it is closed the device opens no
// proxied connection, ends the ones it has at their next read or write, and
// drops WireGuard packets, so no traffic leaves through an exit whose last
// confirm was not the pinned address. An address that changes between two
// confirms carries traffic until the second (proxyUniqueExit.confirmInterval).
// Only the exit confirm's own echo, which dials the tunnel directly, passes. A
// device that is not strict has no gate.
type uniqueExitGate struct {
	closed atomic.Bool
}

// newUniqueExitGate starts closed: a strict device carries nothing until its
// first confirm matches.
func newUniqueExitGate() *uniqueExitGate {
	gate := &uniqueExitGate{}
	gate.closed.Store(true)
	return gate
}

func (self *uniqueExitGate) open()  { self.closed.Store(false) }
func (self *uniqueExitGate) close() { self.closed.Store(true) }

// isClosed is false for a nil gate: a device without one is never gated.
func (self *uniqueExitGate) isClosed() bool {
	return self != nil && self.closed.Load()
}

var errUniqueExitGateClosed = errors.New("the proxy's strict exit is not confirmed: no traffic leaves through another address")

// uniqueExitShareConn paces a proxied connection to the device's share. TCP
// flow control carries the pace back to the provider, so nothing is dropped.
// A strict device's gate ends the connection when it closes.
type uniqueExitShareConn struct {
	net.Conn
	ctx   context.Context
	share *uniqueExitShare
	gate  *uniqueExitGate
}

func (self *uniqueExitShareConn) Read(b []byte) (int, error) {
	if self.gate.isClosed() {
		return 0, errUniqueExitGateClosed
	}
	n, err := self.Conn.Read(b)
	if 0 < n {
		if self.gate.isClosed() {
			// read while the gate closed: from an exit that may no longer be
			// the pinned address, so it is not delivered
			return 0, errUniqueExitGateClosed
		}
		if waitErr := self.share.wait(self.ctx, n); waitErr != nil && err == nil {
			err = waitErr
		}
	}
	return n, err
}

func (self *uniqueExitShareConn) Write(b []byte) (int, error) {
	if self.gate.isClosed() {
		return 0, errUniqueExitGateClosed
	}
	written := 0
	for written < len(b) {
		size := self.share.chunk()
		if size <= 0 {
			n, err := self.Conn.Write(b[written:])
			return written + n, err
		}
		end := min(len(b), written+size)
		if err := self.share.wait(self.ctx, end-written); err != nil {
			return written, err
		}
		n, err := self.Conn.Write(b[written:end])
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// The model calls the device makes, injectable for tests.
type proxyUniqueExitSource interface {
	GetProxyExitForDevice(ctx context.Context, proxyClientId server.Id) *model.ProxyExitForDevice
	// a parked proxy's new exit, and the device's view after
	// (model.AllocateParkedProxyExit)
	AllocateParkedProxyExit(ctx context.Context, proxyClientId server.Id, now time.Time) *model.ProxyExitForDevice
	// observedKeys is the echoed address under every listed key secret, the
	// primary first (model.UniqueExitEgressKeys)
	ConfirmProxyExit(ctx context.Context, proxyClientId server.Id, assignmentId server.Id, observedKeys [][]byte, now time.Time) string
	ReportProxyExitFailing(ctx context.Context, proxyClientId server.Id, assignmentId server.Id, reason string, now time.Time)
}

type modelProxyUniqueExitSource struct{}

func (modelProxyUniqueExitSource) GetProxyExitForDevice(ctx context.Context, proxyClientId server.Id) *model.ProxyExitForDevice {
	return model.GetProxyExitForDevice(ctx, proxyClientId)
}

func (modelProxyUniqueExitSource) AllocateParkedProxyExit(ctx context.Context, proxyClientId server.Id, now time.Time) *model.ProxyExitForDevice {
	return model.AllocateParkedProxyExit(ctx, proxyClientId, now)
}

func (modelProxyUniqueExitSource) ConfirmProxyExit(ctx context.Context, proxyClientId server.Id, assignmentId server.Id, observedKeys [][]byte, now time.Time) string {
	return model.ConfirmProxyExitKeys(ctx, proxyClientId, assignmentId, observedKeys, now)
}

func (modelProxyUniqueExitSource) ReportProxyExitFailing(ctx context.Context, proxyClientId server.Id, assignmentId server.Id, reason string, now time.Time) {
	model.ReportProxyExitFailing(ctx, proxyClientId, assignmentId, reason, now)
}

// proxyUniqueExit is one device's loop. step does one pass and is what the
// tests drive; run repeats it.
type proxyUniqueExit struct {
	clientId    server.Id
	settings    *model.UniqueExitSettings
	source      proxyUniqueExitSource
	setLocation func(location *sdk.ConnectLocation)
	echo        func(ctx context.Context) (netip.Addr, error)
	share       *uniqueExitShare
	now         func() time.Time
	// the provider the device was created pinned to, which needs no repin
	initialProviderId *server.Id
	// a strict device's fail-closed switch; nil for every other device
	gate *uniqueExitGate
	// whether the device had user activity (traffic or an open) at or after
	// a time; nil reads as always in use
	userActivitySince func(since time.Time) bool

	// owned by the loop
	providerClientId *server.Id
	assignmentId     server.Id
	lastConfirm      time.Time
	confirmFailures  int
	// the last check of a held exit (stepHeld)
	lastHeldConfirm time.Time
}

// step follows the exit assignment and confirms it. A strict device (gate
// set) closes its gate whenever the exit is not active, is marked failing, or
// changed, and opens it only on a confirm that matched the pinned address:
// while the gate is closed it confirms at every step, so a pinned address
// that comes back reopens it within a poll. The model answers no match for a
// held exit while the sweeper would hold it again (a bad verdict, for example).
func (self *proxyUniqueExit) step(ctx context.Context) {
	exit := self.source.GetProxyExitForDevice(ctx, self.clientId)
	if exit != nil && exit.Parked {
		// the proxy was idle when its exit failed, and is in use again: this
		// device asks for the new exit the sweep did not draw while nobody
		// used the proxy, and follows it below
		exit = self.source.AllocateParkedProxyExit(ctx, self.clientId, self.now())
	}
	if exit == nil {
		// no live exit: a strict device has nothing it may carry
		self.gate.closeIfSet()
		return
	}
	if self.providerClientId == nil || *self.providerClientId != exit.ProviderClientId {
		// the first step finds the device already pinned where it was created;
		// a repin would only rebuild the window
		created := self.providerClientId == nil && self.initialProviderId != nil && *self.initialProviderId == exit.ProviderClientId
		if !created {
			// a strict device carries nothing until the new exit confirms
			self.gate.closeIfSet()
			self.setLocation(model.UniqueExitPinnedLocation(exit.ProviderClientId, exit.CountryCode))
		}
		providerClientId := exit.ProviderClientId
		self.providerClientId = &providerClientId
		self.share.setRate(self.settings.ThroughputShare * float64(exit.EstimatedBytesPerSecond))
		self.lastConfirm = time.Time{}
		self.confirmFailures = 0
	}
	if self.assignmentId != exit.AssignmentId {
		self.gate.closeIfSet()
		self.assignmentId = exit.AssignmentId
		self.lastConfirm = time.Time{}
		self.confirmFailures = 0
	}
	if self.gate != nil && (exit.State != "active" || exit.FailingReason != "") {
		// pending (never confirmed), held, or failing: offline, unreachable,
		// a collision, a class or an address change
		self.gate.close()
	}
	if exit.State == "replacing" && self.gate == nil {
		self.stepHeld(ctx, exit)
		return
	}
	now := self.now()
	if !self.lastConfirm.IsZero() && now.Sub(self.lastConfirm) < self.confirmInterval(now) {
		return
	}
	ip, err := self.echo(ctx)
	if err != nil {
		self.gate.closeIfSet()
		self.confirmFailures += 1
		// report at the threshold, then again at each further threshold's
		// worth of failures: the report is idempotent, and the sweeper acts on
		// the first one after the grace
		if threshold := max(1, self.settings.UnreachableConfirmFailures); self.confirmFailures%threshold == 0 {
			self.source.ReportProxyExitFailing(ctx, self.clientId, self.assignmentId, model.ProxyExitReasonUnreachable, now)
		}
		return
	}
	self.confirmFailures = 0
	outcome := self.source.ConfirmProxyExit(ctx, self.clientId, self.assignmentId, model.UniqueExitEgressKeys(ip), now)
	self.lastConfirm = now
	if self.gate != nil {
		if outcome == model.ProxyExitConfirmMatch {
			self.gate.open()
		} else {
			self.gate.close()
		}
	}
}

// stepHeld checks the held exit of a device without a gate. The sweeper moves
// the proxy to another exit when it finds one, and a later step follows it.
// Until then the device is still pinned to the held exit, so an auto proxy's
// device checks whether it answers again, every HeldConfirmInterval, and the
// model gives the exit back to the proxy unless the sweeper would hold it
// again, its provider is full, or another of the network's proxies has the
// address by now. A manual proxy's hold ends only with a rotate. A check that
// fails says nothing new: the exit is held already.
//
// Whoever gives the exit back, the first step after confirms it at once, not
// an interval after the last confirm from before the hold.
func (self *proxyUniqueExit) stepHeld(ctx context.Context, exit *model.ProxyExitForDevice) {
	self.lastConfirm = time.Time{}
	self.confirmFailures = 0
	if exit.ReplaceMode != model.UniqueExitReplaceAuto {
		return
	}
	now := self.now()
	if !self.lastHeldConfirm.IsZero() && now.Sub(self.lastHeldConfirm) < self.settings.HeldConfirmInterval {
		return
	}
	self.lastHeldConfirm = now
	ip, err := self.echo(ctx)
	if err != nil {
		return
	}
	switch self.source.ConfirmProxyExit(ctx, self.clientId, self.assignmentId, model.UniqueExitEgressKeys(ip), now) {
	case model.ProxyExitConfirmMatch, model.ProxyExitConfirmChangedUnique:
		// the exit is the proxy's again, confirmed now
		self.lastConfirm = now
	}
}

// confirmInterval is how long after the last confirm the next one is due. A
// strict device confirms at every step while its gate is closed. While the gate
// is open, it confirms at the strict interval when there was user activity
// within the in-use window or since the last confirm, and at the quiet interval
// otherwise. The last confirm's time is taken before its echo, so traffic that
// moved during or after an echo is always seen by the next step.
func (self *proxyUniqueExit) confirmInterval(now time.Time) time.Duration {
	if self.gate == nil {
		return self.settings.ConfirmInterval
	}
	if self.gate.isClosed() {
		return 0
	}
	inUseSince := now.Add(-self.settings.StrictInUseWindow)
	if self.lastConfirm.Before(inUseSince) {
		inUseSince = self.lastConfirm
	}
	if self.userActivitySince == nil || self.userActivitySince(inUseSince) {
		return self.settings.StrictConfirmInterval
	}
	return self.settings.StrictQuietConfirmInterval
}

// closeIfSet closes a strict device's gate; a nil gate has nothing to close.
func (self *uniqueExitGate) closeIfSet() {
	if self != nil {
		self.close()
	}
}

// uniqueExitPollJitter is the most that is added to the wait between two polls:
// a few seconds keep a host's devices from polling together.
func uniqueExitPollJitter(settings *model.UniqueExitSettings) time.Duration {
	return max(time.Second, settings.AssignmentPollInterval/4)
}

func (self *proxyUniqueExit) run(ctx context.Context) {
	for {
		if r := server.HandleError(func() {
			self.step(ctx)
		}); r != nil {
			glog.Infof("[upe]device %s step: %v\n", self.clientId, r)
		}
		jitter := time.Duration(rand.Int64N(int64(uniqueExitPollJitter(self.settings))))
		timer := time.NewTimer(self.settings.AssignmentPollInterval + jitter)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// the echo answers at most this many bytes
const uniqueExitEchoMaxBytes = 64 * 1024

var errUniqueExitEchoNoAddress = errors.New("the ip echo answered no address")

// uniqueExitEcho asks the operator's /ip echo, through this device's own
// tunnel, what address the exit egresses from. The echo is the endpoint the
// egress probe already uses for the same question.
func (self *ProxyDevice) uniqueExitEcho(ctx context.Context, apiUrl string, timeout time.Duration) (netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	transport := &http.Transport{
		DialContext:       self.dialTun,
		ForceAttemptHTTP2: false,
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: timeout}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(apiUrl, "/")+"/my-ip-info", nil)
	if err != nil {
		return netip.Addr{}, err
	}
	response, err := client.Do(request)
	if err != nil {
		return netip.Addr{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return netip.Addr{}, fmt.Errorf("the ip echo answered %d", response.StatusCode)
	}
	var info struct {
		Info struct {
			Ip string `json:"ip"`
		} `json:"info"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, uniqueExitEchoMaxBytes)).Decode(&info); err != nil {
		return netip.Addr{}, err
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(info.Info.Ip))
	if err != nil {
		return netip.Addr{}, errUniqueExitEchoNoAddress
	}
	return addr.Unmap(), nil
}

// the echo's own deadline: the device's first request also waits for its one
// window client to come up
const uniqueExitEchoTimeout = 20 * time.Second

// startUniqueExit runs the device's unique-exit loop until the device closes.
// initialProviderClientId is the provider the device was created pinned to.
// A strict proxy's device gets its gate, closed until the first confirm
// matches.
func (self *ProxyDevice) startUniqueExit(apiUrl string, initialProviderClientId *server.Id, strict bool) {
	loop := self.newUniqueExitLoop(apiUrl, initialProviderClientId, strict)
	go loop.run(self.ctx)
}

// newUniqueExitLoop gives the device its share, and a strict one its gate, and
// returns the loop that drives them.
func (self *ProxyDevice) newUniqueExitLoop(apiUrl string, initialProviderClientId *server.Id, strict bool) *proxyUniqueExit {
	share := newUniqueExitShare(time.Now)
	self.uniqueExitShare = share
	var gate *uniqueExitGate
	if strict {
		gate = newUniqueExitGate()
		self.uniqueExitGate = gate
	}
	return &proxyUniqueExit{
		clientId: self.clientId,
		settings: model.GetUniqueExitSettings(),
		source:   modelProxyUniqueExitSource{},
		setLocation: func(location *sdk.ConnectLocation) {
			self.deviceLocal.SetConnectLocation(location)
		},
		echo: func(ctx context.Context) (netip.Addr, error) {
			return self.uniqueExitEcho(ctx, apiUrl, uniqueExitEchoTimeout)
		},
		share:             share,
		now:               server.NowUtc,
		initialProviderId: initialProviderClientId,
		gate:              gate,
		userActivitySince: self.userActivitySince,
	}
}

// policeUniqueExitPacket spends one WireGuard packet of n bytes from the
// share (policeUniqueExitPackets).
func (self *ProxyDevice) policeUniqueExitPacket(direction string, n int) (allowed bool, reason wireGuardDropReason) {
	return self.policeUniqueExitPackets(direction, 1, n)
}

// policeUniqueExitPackets spends a burst of packetCount WireGuard packets, n
// bytes in all, from the share, which takes or drops the burst whole, and
// counts every packet of a burst it drops. A strict device's closed gate drops
// every packet. A device without unique exit allows all. When the burst is
// dropped, reason says why.
func (self *ProxyDevice) policeUniqueExitPackets(direction string, packetCount int, n int) (allowed bool, reason wireGuardDropReason) {
	if self.uniqueExitGate.isClosed() {
		return false, wireGuardDropStrictGate
	}
	share := self.uniqueExitShare
	if share == nil || share.allow(n) {
		return true, 0
	}
	// the counter counts packets: a burst dropped whole is every one of its
	// packets, not one
	proxyUniqueExitSharePoliced.WithLabelValues(direction).Add(float64(packetCount))
	return false, wireGuardDropShare
}
