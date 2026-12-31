package proxy

// A comparison of how hosted devices start, inside each process: a small part
// of the devices draws a way when it opens and keeps it for life, so the ways
// see the same customers, exits, hour and restarts, and are never compared
// process against process. The release fixes the hours and the greatest part,
// and proxy.yml, under coldStartTrialKey, how much of that is in force
// (trial_share.go). Every other device starts as before and is not counted. So
// does the device of a proxy that names one provider: it has that exit alone and
// starts the same either way. The way that wins becomes the one behavior, and
// this file goes.
//
// The ways:
//   - full: every window in full from the start;
//   - hedge: one exit until the first user traffic, as today, with an exit added
//     while the first connection has no answer (connect's silent exit hedge);
//   - hold: today's way, one exit until the first user traffic. It changes
//     nothing for its devices, which are counted to compare with.
//
// Of the percentage in force, half the devices go the full way and half the
// hedge; the hold counts as many of the others as each of them has.
//
// What a way costs is counted beside what it gains: the contracts its devices
// were given, and the exits its open devices hold (cold_start_metrics.go).
//
// Every series of a start counts a device once, however many requests it
// carries. A device's start runs from its first request (the start of its dial
// budget, so the device's construction is in it) to the first byte a destination
// returned over any of its connections. `open` is how the device was opened
// (cold, reopen). `payers` keeps the network that opened the most devices in the
// process's last whole window apart (largest) from all others, so one
// customer's destinations do not decide the comparison. No network, proxy or
// client is in a label or a log.

import (
	"context"
	"encoding/base64"
	"errors"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	coldStartFull  = "full"
	coldStartHedge = "hedge"
	coldStartHold  = "hold"
)

const coldStartTrialKey = "cold_start_trial_percent"

// Seconds. A request's dial budget is 30 s; a later first byte came for a
// request after the device's first.
var coldStartBuckets = []float64{0.5, 1, 2, 3, 4, 5, 6, 8, 10, 15, 20, 30, 60}

type coldStartTrialSettings struct {
	Share *proxyTrialShareSettings
	// The kinds of opens whose devices may be drawn: new proxies' (cold) and
	// those that open again after a pause or a restart (reopen).
	Opens []string
	// How long the devices of each network are counted to find the largest.
	// Long enough that the largest customer stands out, and short enough to
	// follow one that starts or stops.
	PayersWindow time.Duration
	// The most networks one window counts apart; a later one is among the
	// others.
	PayersMaxCount int
}

func defaultColdStartTrialSettings() *coldStartTrialSettings {
	return &coldStartTrialSettings{
		Share: &proxyTrialShareSettings{
			Key:                coldStartTrialKey,
			MaxPercent:         20,
			From:               time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC),
			Until:              time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC),
			MinProcessAge:      2 * time.Hour,
			ConfigReadInterval: time.Minute,
		},
		Opens:          []string{proxyOpenCold, proxyOpenReopen},
		PayersWindow:   10 * time.Minute,
		PayersMaxCount: 4096,
	}
}

type coldStartArm struct {
	firstExit string
	stats     *connect.ColdStartStats
	// the exits the devices of the hedge may add between them; nil for the
	// other ways
	hedgeBudget *connect.SilentExitHedgeBudget
}

// Turns the hosted defaults into the way's. Nil, for a device that drew none,
// changes nothing.
func (self *coldStartArm) apply(deviceLocalSettings *sdk.DeviceLocalSettings) {
	if self == nil {
		return
	}
	deviceLocalSettings.ColdStartStats = self.stats
	deviceLocalSettings.SilentExitHedgeBudget = self.hedgeBudget
	if self.firstExit == coldStartFull {
		// without the host's record of user traffic no window is held
		deviceLocalSettings.UserTrafficCarried = nil
	}
}

// Safe for concurrent use.
type coldStartTrial struct {
	settings *coldStartTrialSettings
	// full, hedge, hold
	arms []*coldStartArm
	// the percentage of the devices opened at a time that goes another way than
	// today's
	percent func(now time.Time) int
	// a uniform draw from 0 to n-1
	draw func(n int) int
	now  func() time.Time

	devices   *prometheus.CounterVec
	requested *prometheus.CounterVec
	firstDial *prometheus.CounterVec
	firstByte *prometheus.HistogramVec
	contracts *prometheus.CounterVec
	live      *prometheus.GaugeVec

	stateLock sync.Mutex
	// the open window's devices by network, and the network with the most in
	// the window before it; guarded by stateLock
	windowIndex         int64
	networkDeviceCounts map[server.Id]int
	largestNetworkId    *server.Id
}

func newColdStartTrial(
	registerer prometheus.Registerer,
	settings *coldStartTrialSettings,
	percent func(now time.Time) int,
	draw func(n int) int,
	now func() time.Time,
) *coldStartTrial {
	labels := []string{"first_exit", "open", "payers"}
	trial := &coldStartTrial{
		settings: settings,
		percent:  percent,
		draw:     draw,
		now:      now,
		devices: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "cold_start_devices_total", Help: "Hosted devices opened, by the way each drew to start",
		}, labels),
		requested: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "cold_start_requested_total", Help: "Hosted devices that took a first request, by the way each drew to start",
		}, labels),
		firstDial: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "cold_start_first_dial_total", Help: "The outcome of the first dial through each hosted device (ok, timeout, error), by the way it drew to start",
		}, []string{"first_exit", "open", "payers", "outcome"}),
		firstByte: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "cold_start_first_byte_seconds",
			Help:    "Time from each hosted device's first request to the first byte a destination returned over any of its connections, by the way the device drew to start. A requested device that is not in it got none",
			Buckets: coldStartBuckets,
		}, labels),
		contracts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "cold_start_contracts_total", Help: "Contracts the hosted devices were given, by the way each device drew to start",
		}, []string{"first_exit", "payers"}),
		live: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "urnetwork", Subsystem: "proxy", Name: "cold_start_devices_live", Help: "Hosted devices that drew a way to start and are open, by that way",
		}, []string{"first_exit"}),
		networkDeviceCounts: map[server.Id]int{},
	}
	trial.windowIndex = trial.windowIndexNow()
	registerer.MustRegister(trial.devices, trial.requested, trial.firstDial, trial.firstByte, trial.contracts, trial.live)
	// what is in force now: 0 outside of the hours, on a process that is too
	// young, and without the entry in proxy.yml
	registerer.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "proxy", Name: "cold_start_trial_percent",
		Help: "The percentage of the hosted devices opened now that start another way than the others",
	}, func() float64 {
		return float64(trial.percent(trial.now()))
	}))
	for _, firstExit := range []string{coldStartFull, coldStartHedge, coldStartHold} {
		arm := &coldStartArm{firstExit: firstExit, stats: connect.NewColdStartStats()}
		if firstExit == coldStartHedge {
			arm.hedgeBudget = connect.NewSilentExitHedgeBudgetWithDefaults()
		}
		trial.arms = append(trial.arms, arm)
		registerer.MustRegister(newColdStartStatsCollector(arm.stats.Counts, prometheus.Labels{"first_exit": firstExit}))
	}
	return trial
}

// The process's comparison, which the manager's devices draw in.
var defaultColdStartTrial = func() *coldStartTrial {
	settings := defaultColdStartTrialSettings()
	return newColdStartTrial(
		prometheus.DefaultRegisterer,
		settings,
		newProxyTrialShare(settings.Share, time.Now()).percent,
		rand.IntN,
		time.Now,
	)
}()

func (self *coldStartTrial) windowIndexNow() int64 {
	return self.now().UnixNano() / int64(self.settings.PayersWindow)
}

// How a device that opens now starts, and its record in the comparison; both nil
// for one that starts as before. A nil comparison, as a device a test builds by
// hand has, draws nothing. Called once, by the device's construction.
func (self *coldStartTrial) open(proxyDeviceConfig *model.ProxyDeviceConfig, networkId server.Id) (*coldStartArm, *coldStartTrialDevice) {
	if self == nil {
		return nil, nil
	}
	now := self.now()
	percent := self.percent(now)
	if percent <= 0 ||
		proxyDeviceConfig.UniqueExit || windowIdentityPinnedExitClientId(proxyDeviceConfig) != nil ||
		!slices.Contains(self.settings.Opens, proxyDeviceOpenKind(proxyDeviceConfig.ProxyId, now)) {
		return nil, nil
	}
	arm := self.drawArm(percent)
	if arm == nil {
		return nil, nil
	}
	payers := "others"
	if self.countNetworkDevice(networkId) {
		payers = "largest"
	}
	return arm, &coldStartTrialDevice{
		trial:  self,
		arm:    arm,
		payers: payers,
	}
}

// Half of the percentage to each way, the hold on top of it; nil for the rest.
func (self *coldStartTrial) drawArm(percent int) *coldStartArm {
	drawn := self.draw(200)
	for _, arm := range self.arms {
		if drawn < percent {
			return arm
		}
		drawn -= percent
	}
	return nil
}

// Counts the network's device in the open window, and reports whether the
// network opened the most in the last one. Two networks that tie are the
// smaller id, so the answer never depends on the map's order.
func (self *coldStartTrial) countNetworkDevice(networkId server.Id) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if windowIndex := self.windowIndexNow(); windowIndex != self.windowIndex {
		self.largestNetworkId = nil
		if windowIndex == self.windowIndex+1 {
			largestCount := 0
			for countedNetworkId, count := range self.networkDeviceCounts {
				if largestCount < count || largestCount == count && countedNetworkId.Less(*self.largestNetworkId) {
					largestCount = count
					self.largestNetworkId = &countedNetworkId
				}
			}
		}
		self.windowIndex = windowIndex
		self.networkDeviceCounts = map[server.Id]int{}
	}
	if _, ok := self.networkDeviceCounts[networkId]; ok || len(self.networkDeviceCounts) < self.settings.PayersMaxCount {
		self.networkDeviceCounts[networkId] += 1
	}
	return self.largestNetworkId != nil && *self.largestNetworkId == networkId
}

// One device's way and what it counted. Every call on nil is a no-op, for a
// device that drew none. Safe for concurrent use.
type coldStartTrialDevice struct {
	trial  *coldStartTrial
	arm    *coldStartArm
	payers string
	// how the device was opened, set before it is published
	open string

	// when the first request began
	requestTime atomic.Pointer[time.Time]
	dialed      atomic.Bool
	served      atomic.Bool
	live        atomic.Bool
}

func (self *coldStartTrialDevice) labels() prometheus.Labels {
	return prometheus.Labels{
		"first_exit": self.arm.firstExit,
		"open":       self.open,
		"payers":     self.payers,
	}
}

// The construction ended and the device is about to be published.
func (self *coldStartTrialDevice) built(open string) {
	if self == nil {
		return
	}
	self.open = open
	self.trial.devices.With(self.labels()).Inc()
	if self.live.CompareAndSwap(false, true) {
		self.trial.live.WithLabelValues(self.arm.firstExit).Inc()
	}
}

// The device closes. One that was never published counts nothing.
func (self *coldStartTrialDevice) closed() {
	if self != nil && self.live.CompareAndSwap(true, false) {
		self.trial.live.WithLabelValues(self.arm.firstExit).Dec()
	}
}

// The control the device creates its contracts through, which counts them.
func (self *coldStartTrialDevice) countContracts(control connect.NetworkClientControl) connect.NetworkClientControl {
	if self == nil {
		return control
	}
	return &coldStartContractCounter{
		control:   control,
		contracts: self.trial.contracts.WithLabelValues(self.arm.firstExit, self.payers),
	}
}

type coldStartContractCounter struct {
	control   connect.NetworkClientControl
	contracts prometheus.Counter
}

func (self *coldStartContractCounter) ConnectControl(ctx context.Context, token string, args *connect.ConnectControlArgs) (*connect.ConnectControlResult, error) {
	result, err := self.control.ConnectControl(ctx, token, args)
	if err == nil && result != nil {
		self.contracts.Add(float64(contractCount(result.Pack)))
	}
	return result, err
}

// The contracts a control result gives. A pack that does not decode gives none;
// the device reports it.
func contractCount(encodedPack string) int {
	packBytes, err := base64.StdEncoding.DecodeString(encodedPack)
	if err != nil {
		return 0
	}
	pack := &protocol.Pack{}
	if err := proto.Unmarshal(packBytes, pack); err != nil {
		return 0
	}
	count := 0
	for _, frame := range pack.Frames {
		if frame.GetMessageType() != protocol.MessageType_TransferCreateContractResult {
			continue
		}
		result := &protocol.CreateContractResult{}
		if err := proto.Unmarshal(frame.MessageBytes, result); err == nil && result.Contract != nil {
			count += 1
		}
	}
	return count
}

// A request that began at requestTime reached the device: its first counts.
func (self *coldStartTrialDevice) noteRequest(requestTime time.Time) {
	if self == nil || self.requestTime.Load() != nil || !self.requestTime.CompareAndSwap(nil, &requestTime) {
		return
	}
	self.trial.requested.With(self.labels()).Inc()
}

// A dial through the device ended: its first counts.
func (self *coldStartTrialDevice) noteDial(err error) {
	if self == nil || self.dialed.Load() || !self.dialed.CompareAndSwap(false, true) {
		return
	}
	outcome := "ok"
	if errors.Is(err, context.DeadlineExceeded) {
		outcome = "timeout"
	} else if err != nil {
		outcome = "error"
	}
	labels := self.labels()
	labels["outcome"] = outcome
	self.trial.firstDial.With(labels).Inc()
}

// A destination returned a byte over a connection of the device: the first
// counts. Later calls cost one atomic load.
func (self *coldStartTrialDevice) noteFirstByte() {
	if self == nil || self.served.Load() || !self.served.CompareAndSwap(false, true) {
		return
	}
	if requestTime := self.requestTime.Load(); requestTime != nil {
		self.trial.firstByte.With(self.labels()).Observe(self.trial.now().Sub(*requestTime).Seconds())
	}
}
