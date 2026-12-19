package work

// The way back's schedule (extender_probe_recovery.go) as root-cause tests
// that need no database, no network and no real clock: the pass runs against
// the churn tests' in-memory store and fake clock
// (extender_probe_churn_test.go). The extenders probed for their return have
// ids that are the same in every run, so the offsets hashed from them are too.

import (
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

var testRecoveryTcpCarriers = []string{connect.ExtenderCarrierTcp}

var testRecoveryWebRtcCarriers = []string{connect.ExtenderCarrierWebRtc, connect.ExtenderCarrierQuic}

// An extender id that is the same in every run.
func testRecoveryExtenderId(index int) server.Id {
	extenderId := server.Id{}
	copy(extenderId[:], fmt.Sprintf("recovery-%07d", index))
	return extenderId
}

// Adds one active extender of the network under testRecoveryExtenderId(index),
// with an IPv4 address that lists carriers, activated at the start of the
// fake clock.
func addTestRecoveryExtender(store *testChurnStore, networkId server.Id, index int, carriers []string) server.Id {
	store.stateLock.Lock()
	defer store.stateLock.Unlock()
	extenderId := testRecoveryExtenderId(index)
	store.order = append(store.order, extenderId)
	store.extenders[extenderId] = &testChurnExtender{
		extenderId: extenderId,
		networkId:  networkId,
		publicKey:  []byte(fmt.Sprintf("extender-public-key-recovery-%06d", index)),
		active:     true,
		addresses: map[int]*testChurnAddress{
			4: {
				ipVersion:    4,
				ip:           netip.AddrFrom4([4]byte{203, 0, 113, byte(1 + index%250)}),
				activateTime: testExtenderChurnStart,
				active:       true,
			},
		},
		carriers: slices.Clone(carriers),
	}
	return extenderId
}

// Adds four operators of two extenders each that answer every probe, so the
// verdict judges another operator's outage as that operator's own.
func addTestRecoveryBystanders(store *testChurnStore) {
	for range 4 {
		networkId := server.NewId()
		for range 2 {
			store.addExtender(networkId, testExtenderChurnStart, 4)
		}
	}
}

// The fake clock's time.
func (self *testChurnWorld) clock() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.now
}

// Moves the fake clock on with no pass, as a prober that is down for downTime.
func (self *testChurnWorld) skip(downTime time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.now = self.now.Add(downTime)
}

// Root cause: a probe for an address's return came due RecoveryInterval after
// the pass that last probed it, so the addresses one pass probed came due
// together in every pass after, for as long as they stayed dead, and nothing
// set them apart again. The first pass after a restart probes every address
// that came due while the prober was down, so from then on they all came due
// in one pass of every half hour: on 2026-12-13 the taskworker restarts
// gathered the addresses on webrtc alone into one pass in four, which carried
// about 6.7 thousand webrtc probes of the 8,192 its probe window holds. With
// each wait moved by an offset hashed from the address and its last probe, the
// addresses of that pass come due again over many passes.
func TestExtenderProbeRecoveryARestartDoesNotBunchTheReturns(t *testing.T) {
	world := newTestChurnWorld(t)
	addTestRecoveryBystanders(world.store)

	// one operator's 240 extenders, half on tcp and half on webrtc alone, that
	// go down 40 at a time, a pass apart
	const groupCount = 6
	const groupSize = 40
	const kindCount = groupCount * groupSize / 2
	networkId := server.NewId()
	groups := [][]server.Id{}
	for g := range groupCount {
		group := []server.Id{}
		for i := range groupSize {
			carriers := testRecoveryTcpCarriers
			if i%2 == 1 {
				carriers = testRecoveryWebRtcCarriers
			}
			group = append(group, addTestRecoveryExtender(world.store, networkId, g*groupSize+i, carriers))
		}
		groups = append(groups, group)
	}
	stateLock := sync.Mutex{}
	downExtenderIds := map[server.Id]bool{}
	world.setAnswer(func(target *model.NetworkExtenderProbeTarget) error {
		stateLock.Lock()
		defer stateLock.Unlock()
		if downExtenderIds[target.ExtenderId] {
			return errTestChurnExtenderDown
		}
		return nil
	})
	world.pass()
	for _, group := range groups {
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			for _, extenderId := range group {
				downExtenderIds[extenderId] = true
			}
		}()
		world.pass()
	}
	// past every address's every-pass window
	settings := DefaultExtenderProbeSettings()
	for world.clock().Before(testExtenderChurnStart.Add(settings.RecoveryEveryPassWindow + time.Hour)) {
		world.pass()
	}
	connect.AssertEqual(t, world.store.deactivatedCount(), 2*kindCount)

	// the most addresses of each kind one pass probed for their return, over
	// the passes of the span. None on webrtc alone is active, so every one of
	// them a pass probed was a probe for its return.
	busiestPasses := func(span time.Duration) (int, int) {
		tcpMax := 0
		webRtcMax := 0
		end := world.clock().Add(span)
		for world.clock().Before(end) {
			result := world.pass()
			webRtcMax = max(webRtcMax, result.WebRtcOnlyProbed)
			tcpMax = max(tcpMax, result.RecoveryProbed-result.WebRtcOnlyProbed)
		}
		return tcpMax, webRtcMax
	}

	// before the restart, the extenders that went down a pass apart come due
	// in passes apart
	tcpMax, webRtcMax := busiestPasses(time.Hour)
	t.Logf("before the restart, the busiest passes probed %d on tcp and %d on webrtc alone for their return", tcpMax, webRtcMax)
	if kindCount/2 < tcpMax || kindCount/2 < webRtcMax {
		t.Fatalf("before a restart, one pass probed %d of the %d addresses on tcp for their return, and one %d of the %d on webrtc alone",
			tcpMax, kindCount, webRtcMax, kindCount)
	}

	// the prober is down for 45 minutes, and its first pass back probes every
	// address that came due meanwhile, every one on tcp among them
	world.skip(45 * time.Minute)
	catchUp := world.pass()
	connect.AssertEqual(t, catchUp.RecoveryProbed-catchUp.WebRtcOnlyProbed, kindCount)

	// from then on they come due spread over the passes again
	tcpMax, webRtcMax = busiestPasses(5 * time.Hour)
	t.Logf("after the restart, the busiest passes probed %d on tcp and %d on webrtc alone for their return", tcpMax, webRtcMax)
	if kindCount/2 < tcpMax || kindCount/2 < webRtcMax {
		t.Fatalf("after a restart, one pass probed %d of the %d addresses on tcp for their return, and one %d of the %d on webrtc alone; no more than half of either should come due in one pass",
			tcpMax, kindCount, webRtcMax, kindCount)
	}
}

// Root cause: an address on webrtc alone that stayed dead was probed for its
// return every half hour for the three days of the recovery window, and each
// of those probes held a webrtc worker for its whole budget: the long-dead
// were most of a big pass's webrtc probes for a return. Past the every-pass
// window each failed probe for its return now doubles its wait, up to
// WebRtcRecoveryMaxInterval and no further, so an extender that comes back is
// still found within it. One probe that answers restores the address, and
// when it dies again its probes start over from every pass, then the
// interval. An address on tcp keeps the interval.
func TestExtenderProbeRecoveryBacksOffALongDeadWebRtcOnlyAddress(t *testing.T) {
	settings := DefaultExtenderProbeSettings()
	world := newTestChurnWorld(t)
	addTestRecoveryBystanders(world.store)
	networkId := server.NewId()
	webRtcId := addTestRecoveryExtender(world.store, networkId, 0, testRecoveryWebRtcCarriers)
	tcpId := addTestRecoveryExtender(world.store, networkId, 1, testRecoveryTcpCarriers)

	stateLock := sync.Mutex{}
	aliveExtenderIds := map[server.Id]bool{webRtcId: true, tcpId: true}
	extenderIdProbeTimes := map[server.Id][]time.Time{}
	world.setAnswer(func(target *model.NetworkExtenderProbeTarget) error {
		stateLock.Lock()
		defer stateLock.Unlock()
		if target.ExtenderId != webRtcId && target.ExtenderId != tcpId {
			return nil
		}
		extenderIdProbeTimes[target.ExtenderId] = append(extenderIdProbeTimes[target.ExtenderId], extenderProbeNow())
		if aliveExtenderIds[target.ExtenderId] {
			return nil
		}
		return errTestChurnExtenderDown
	})
	setAlive := func(extenderId server.Id, alive bool) {
		stateLock.Lock()
		defer stateLock.Unlock()
		aliveExtenderIds[extenderId] = alive
	}
	probeTimes := func(extenderId server.Id) []time.Time {
		stateLock.Lock()
		defer stateLock.Unlock()
		return slices.Clone(extenderIdProbeTimes[extenderId])
	}
	// the waits between an extender's probes that ended at or after since and
	// before until
	waitsBetween := func(extenderId server.Id, since time.Time, until time.Time) []time.Duration {
		times := probeTimes(extenderId)
		waits := []time.Duration{}
		for i := 1; i < len(times); i++ {
			if !times[i].Before(since) && times[i].Before(until) {
				waits = append(waits, times[i].Sub(times[i-1]))
			}
		}
		return waits
	}
	waitsSince := func(extenderId server.Id, since time.Time) []time.Duration {
		return waitsBetween(extenderId, since, world.clock())
	}
	// a probe for a return is due within the cap, and the first pass after
	// runs it
	foundWithin := settings.WebRtcRecoveryMaxInterval + ExtenderProbeTimeout
	intervalWithin := settings.RecoveryInterval + settings.RecoveryJitter + ExtenderProbeTimeout

	// both last work at the first pass, then stay dead for 30 hours
	world.pass()
	lastWorkTime := testExtenderChurnStart
	setAlive(webRtcId, false)
	setAlive(tcpId, false)
	for world.clock().Before(lastWorkTime.Add(30 * time.Hour)) {
		world.pass()
	}
	connect.AssertEqual(t, world.store.deactivatedCount(), 2)

	everyPassEnd := lastWorkTime.Add(settings.RecoveryEveryPassWindow)
	webRtcWaits := waitsSince(webRtcId, everyPassEnd)
	t.Logf("an address on webrtc alone, past its every-pass window, waited %v", webRtcWaits)
	if len(webRtcWaits) == 0 || intervalWithin <= webRtcWaits[0] {
		t.Fatalf("the first wait past the every-pass window of an address on webrtc alone was not the interval: %v", webRtcWaits)
	}
	if longest := slices.Max(webRtcWaits); foundWithin < longest {
		t.Fatalf("an address on webrtc alone waited %s between probes for its return, past the cap of %s", longest, settings.WebRtcRecoveryMaxInterval)
	}
	// ten hours past the window the back-off has long reached the cap: every
	// wait is the cap less the jitter, moved by an offset within the jitter
	plateauWaits := waitsSince(webRtcId, everyPassEnd.Add(10*time.Hour))
	plateauMin := settings.WebRtcRecoveryMaxInterval - 2*settings.RecoveryJitter
	if len(plateauWaits) == 0 {
		t.Fatal("an address on webrtc alone was not probed for its return from 10 to 28 hours past its every-pass window")
	}
	if slices.Min(plateauWaits) < plateauMin {
		t.Fatalf("an address on webrtc alone, dead from 10 to 28 hours past its every-pass window, was probed for its return %d times there, its waits %s to %s; want each to have grown to at least %s, the cap of %s less its jitter either way",
			len(plateauWaits), slices.Min(plateauWaits), slices.Max(plateauWaits), plateauMin, settings.WebRtcRecoveryMaxInterval)
	}
	for _, wait := range waitsSince(tcpId, everyPassEnd) {
		if wait < settings.RecoveryInterval-settings.RecoveryJitter || intervalWithin <= wait {
			t.Fatalf("an address on tcp waited %s between probes for its return; it keeps the interval of %s within %s either way",
				wait, settings.RecoveryInterval, settings.RecoveryJitter)
		}
	}

	// the extender comes back, and the next probe for its return, within the
	// cap, finds it
	lastFailedProbeTime := slices.MaxFunc(probeTimes(webRtcId), time.Time.Compare)
	setAlive(webRtcId, true)
	for !world.store.extender(webRtcId).active && world.clock().Before(lastFailedProbeTime.Add(foundWithin)) {
		world.pass()
	}
	returned := world.store.extender(webRtcId)
	if !returned.active || !returned.addresses[4].active {
		t.Fatalf("an extender on webrtc alone that came back was not found within %s of its last probe", foundWithin)
	}
	restoreTime := slices.MaxFunc(probeTimes(webRtcId), time.Time.Compare)

	// it goes down again: six failures deactivate it, and its probes for a
	// return start over, every pass for the every-pass window counted from the
	// probe that restored it, then the interval
	setAlive(webRtcId, false)
	for world.clock().Before(restoreTime.Add(settings.RecoveryEveryPassWindow + 2*time.Hour)) {
		world.pass()
	}
	connect.AssertEqual(t, world.store.extender(webRtcId).addresses[4].active, false)
	newEveryPassEnd := restoreTime.Add(settings.RecoveryEveryPassWindow)
	everyPassWaits := waitsBetween(webRtcId, restoreTime.Add(ExtenderProbeTimeout), newEveryPassEnd)
	if len(everyPassWaits) == 0 || slices.Max(everyPassWaits) != ExtenderProbeTimeout {
		t.Fatalf("an address on webrtc alone deactivated again was not probed every pass in its every-pass window: %v", everyPassWaits)
	}
	// the first wait is the interval again, and the second at most twice it,
	// both far short of the cap a continued back-off would wait
	restartedWaits := waitsSince(webRtcId, newEveryPassEnd)
	if len(restartedWaits) < 2 || intervalWithin <= restartedWaits[0] || settings.RecoveryInterval+intervalWithin <= restartedWaits[1] {
		t.Fatalf("the back-off of an address on webrtc alone did not start over after it answered: its waits past the new every-pass window were %v", restartedWaits)
	}
}
