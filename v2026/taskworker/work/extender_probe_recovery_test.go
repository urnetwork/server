package work

// The way back (extender_probe_recovery.go): which deactivated addresses a
// pass probes for their return, and what a restore publishes. The churn
// tests' in-memory store and clock stand in for the database
// (extender_probe_churn_test.go).

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Which deactivated addresses a pass probes for their return, at the
// defaults: every pass for two hours after an address last worked, then once
// its wait has passed since its last probe -- half an hour, moved by its
// offset within a quarter hour either way -- until three days after it last
// worked.
func TestExtenderProbeRecoverySchedule(t *testing.T) {
	settings := DefaultExtenderProbeSettings()
	now := testExtenderChurnStart
	at := func(ago time.Duration) *time.Time {
		at := now.Add(-ago)
		return &at
	}
	target := func(sinceWork time.Duration, sinceProbe *time.Time) *model.NetworkExtenderRecoveryProbeTarget {
		return &model.NetworkExtenderRecoveryProbeTarget{
			NetworkExtenderProbeTarget: model.NetworkExtenderProbeTarget{
				ExtenderId: testRecoveryExtenderId(0),
				IpVersion:  4,
				Carriers:   testRecoveryTcpCarriers,
			},
			LastWorkTime:  now.Add(-sinceWork),
			LastProbeTime: sinceProbe,
		}
	}
	shortestWait := settings.RecoveryInterval - settings.RecoveryJitter
	longestWait := settings.RecoveryInterval + settings.RecoveryJitter
	for _, test := range []struct {
		name   string
		target *model.NetworkExtenderRecoveryProbeTarget
		due    bool
	}{
		{"just deactivated", target(30*time.Minute, at(0)), true},
		{"probed for its return a pass ago", target(time.Hour, at(ExtenderProbeTimeout)), true},
		{"the end of the every-pass window", target(settings.RecoveryEveryPassWindow-time.Second, at(0)), true},
		{"past it, probed a pass ago", target(settings.RecoveryEveryPassWindow, at(ExtenderProbeTimeout)), false},
		{"past it, probed just short of the shortest wait ago", target(5*time.Hour, at(shortestWait-time.Second)), false},
		{"past it, probed the longest wait ago", target(5*time.Hour, at(longestWait)), true},
		{"past it, never probed", target(5*time.Hour, nil), true},
		{"the end of the window", target(settings.RecoveryWindow-time.Second, at(longestWait)), true},
		{"past the window", target(settings.RecoveryWindow, at(longestWait)), false},
	} {
		if due := settings.recoveryDue(test.target, now); due != test.due {
			t.Errorf("%s: due = %t, want %t", test.name, due, test.due)
		}
	}
	connect.AssertEqual(t, len(settings.dueRecoveryTargets([]*model.NetworkExtenderRecoveryProbeTarget{
		target(time.Hour, at(0)),
		target(settings.RecoveryWindow, nil),
		target(5*time.Hour, at(time.Minute)),
		target(5*time.Hour, nil),
	}, now)), 2)
}

// The offsets that move the waits: each within the jitter either way, spread
// evenly over it, and averaging out, so the mean wait stays the interval. An
// address keeps its offset until its next probe and draws a new one with it.
func TestExtenderProbeRecoveryOffsetsSpreadAndAverageOut(t *testing.T) {
	settings := DefaultExtenderProbeSettings()
	jitter := settings.RecoveryJitter
	lastProbeTime := testExtenderChurnStart
	target := func(index int, lastProbeTime time.Time) *model.NetworkExtenderRecoveryProbeTarget {
		return &model.NetworkExtenderRecoveryProbeTarget{
			NetworkExtenderProbeTarget: model.NetworkExtenderProbeTarget{
				ExtenderId: testRecoveryExtenderId(index),
				IpVersion:  4,
				Carriers:   testRecoveryTcpCarriers,
			},
			LastWorkTime:  lastProbeTime.Add(-5 * time.Hour),
			LastProbeTime: &lastProbeTime,
		}
	}

	// the 6,000 addresses one pass probed
	const addressCount = 6000
	const bucketCount = 6
	bucketCounts := make([]int, bucketCount)
	offsetSum := time.Duration(0)
	for i := range addressCount {
		offset := extenderProbeRecoveryOffset(target(i, lastProbeTime), jitter)
		if offset < -jitter || jitter <= offset {
			t.Fatalf("an offset of %s is not within %s either way", offset, jitter)
		}
		connect.AssertEqual(t, settings.recoveryWait(target(i, lastProbeTime)), settings.RecoveryInterval+offset)
		bucketCounts[int((offset+jitter)*bucketCount/(2*jitter))] += 1
		offsetSum += offset
	}
	// each sixth of the range holds a sixth of them, give or take a tenth
	for bucket, count := range bucketCounts {
		if count < addressCount/bucketCount*9/10 || addressCount/bucketCount*11/10 < count {
			t.Errorf("sixth %d of the offsets' range holds %d of %d addresses: %v", bucket, count, addressCount, bucketCounts)
		}
	}
	if mean := offsetSum / addressCount; mean < -settings.RecoveryInterval/100 || settings.RecoveryInterval/100 < mean {
		t.Errorf("the offsets average %s, so the mean wait is not the interval", mean)
	}

	// one address over twelve probes
	offsets := map[time.Duration]bool{}
	for k := range 12 {
		probeTime := lastProbeTime.Add(time.Duration(k) * settings.RecoveryInterval)
		offset := extenderProbeRecoveryOffset(target(0, probeTime), jitter)
		connect.AssertEqual(t, extenderProbeRecoveryOffset(target(0, probeTime), jitter), offset)
		offsets[offset] = true
	}
	connect.AssertEqual(t, len(offsets), 12)

	// no jitter moves no wait
	connect.AssertEqual(t, extenderProbeRecoveryOffset(target(0, lastProbeTime), 0), time.Duration(0))
	still := DefaultExtenderProbeSettings()
	still.RecoveryJitter = 0
	connect.AssertEqual(t, still.recoveryWait(target(0, lastProbeTime)), still.RecoveryInterval)
}

// The wait of an address on webrtc alone, before its offset: the interval
// while its back-off is younger than that, then as long as its back-off has
// run at its last probe, so each failed probe for its return doubles it, up to
// the cap less the jitter, which the offset can then not take to the cap. An
// address on tcp keeps the interval.
func TestExtenderProbeRecoveryWaitOfAWebRtcOnlyAddressDoubles(t *testing.T) {
	settings := DefaultExtenderProbeSettings()
	lastWorkTime := testExtenderChurnStart
	backOffStart := lastWorkTime.Add(settings.RecoveryEveryPassWindow)
	target := func(carriers []string, backedOff time.Duration) *model.NetworkExtenderRecoveryProbeTarget {
		lastProbeTime := backOffStart.Add(backedOff)
		return &model.NetworkExtenderRecoveryProbeTarget{
			NetworkExtenderProbeTarget: model.NetworkExtenderProbeTarget{
				ExtenderId: testRecoveryExtenderId(0),
				IpVersion:  4,
				Carriers:   carriers,
			},
			LastWorkTime:  lastWorkTime,
			LastProbeTime: &lastProbeTime,
		}
	}
	for _, c := range []struct {
		backedOff  time.Duration
		webRtcWait time.Duration
	}{
		// the last probe of the every-pass window
		{backedOff: -5 * time.Minute, webRtcWait: 30 * time.Minute},
		{backedOff: 0, webRtcWait: 30 * time.Minute},
		{backedOff: 30 * time.Minute, webRtcWait: 30 * time.Minute},
		{backedOff: time.Hour, webRtcWait: time.Hour},
		{backedOff: 2 * time.Hour, webRtcWait: 2 * time.Hour},
		{backedOff: 3*time.Hour + 45*time.Minute, webRtcWait: 3*time.Hour + 45*time.Minute},
		{backedOff: 4 * time.Hour, webRtcWait: 3*time.Hour + 45*time.Minute},
		{backedOff: 60 * time.Hour, webRtcWait: 3*time.Hour + 45*time.Minute},
	} {
		webRtcTarget := target(testRecoveryWebRtcCarriers, c.backedOff)
		offset := extenderProbeRecoveryOffset(webRtcTarget, settings.RecoveryJitter)
		if wait := settings.recoveryWait(webRtcTarget); wait != c.webRtcWait+offset || settings.WebRtcRecoveryMaxInterval <= wait {
			t.Errorf("an address on webrtc alone whose back-off had run %s at its last probe waits %s, want %s moved by its offset %s, under the cap of %s",
				c.backedOff, wait, c.webRtcWait, offset, settings.WebRtcRecoveryMaxInterval)
		}
		tcpTarget := target(testRecoveryTcpCarriers, c.backedOff)
		if wait := settings.recoveryWait(tcpTarget); wait != settings.RecoveryInterval+extenderProbeRecoveryOffset(tcpTarget, settings.RecoveryJitter) {
			t.Errorf("an address on tcp whose last probe was %s past the every-pass window waits %s", c.backedOff, wait)
		}
	}

	// a cap at or below the interval and the jitter backs nothing off
	low := DefaultExtenderProbeSettings()
	low.WebRtcRecoveryMaxInterval = low.RecoveryInterval + low.RecoveryJitter
	longDead := target(testRecoveryWebRtcCarriers, 10*time.Hour)
	connect.AssertEqual(t, low.recoveryWait(longDead), low.RecoveryInterval+extenderProbeRecoveryOffset(longDead, low.RecoveryJitter))
	// with no interval every pass probes it
	everyPass := DefaultExtenderProbeSettings()
	everyPass.RecoveryInterval = 0
	connect.AssertEqual(t, everyPass.recoveryWait(longDead), time.Duration(0))
	connect.AssertEqual(t, everyPass.recoveryDue(longDead, *longDead.LastProbeTime), true)
}

// Deactivates every address of the world's extenders with six counted
// failures of a down extender, then sets every probe to answer as told.
func (self *testChurnWorld) revokeAll() {
	self.t.Helper()
	self.setAnswer(testChurnAlwaysFail(errTestChurnExtenderDown))
	for range ExtenderMaxConsecutiveProbeFailures {
		self.pass()
	}
}

// Past the window, an extender is gone: it is never probed again and comes back
// only through an activation of its own. Before the window ends it is probed
// every pass at first, then once a wait: the interval, moved by its offset.
func TestExtenderProbeRecoveryEndsWithTheWindow(t *testing.T) {
	settings := DefaultExtenderProbeSettings()
	world := newTestChurnWorld(t)
	extenderId := addTestRecoveryExtender(world.store, server.NewId(), 0, testRecoveryTcpCarriers)
	world.pass()
	world.revokeAll()
	connect.AssertEqual(t, world.store.extender(extenderId).active, false)

	// one address, so one probe a pass at most
	probeTimes := []time.Time{}
	world.setAnswer(func(target *model.NetworkExtenderProbeTarget) error {
		probeTimes = append(probeTimes, extenderProbeNow())
		return errTestChurnExtenderDown
	})
	passesInWindow := int(settings.RecoveryWindow / ExtenderProbeTimeout)
	for range passesInWindow + 12 {
		world.pass()
	}
	// It last worked at the first pass, t0, and was deactivated at t0+30m.
	// Every pass probes it from t0+35m until two hours after t0, 17 passes,
	// then one pass a wait -- half an hour within a quarter hour either way --
	// to the end of the window, about 130 more. Every pass for the three days
	// would be 864.
	everyPassEnd := testExtenderChurnStart.Add(settings.RecoveryEveryPassWindow)
	windowEnd := testExtenderChurnStart.Add(settings.RecoveryWindow)
	everyPassCount := 0
	waits := []time.Duration{}
	for i, probeTime := range probeTimes {
		if probeTime.Before(everyPassEnd) {
			everyPassCount += 1
			continue
		}
		if !probeTime.Before(windowEnd) {
			t.Fatalf("probed for its return at %s, past the end of its window at %s", probeTime, windowEnd)
		}
		waits = append(waits, probeTime.Sub(probeTimes[i-1]))
	}
	connect.AssertEqual(t, everyPassCount, 17)
	waitSum := time.Duration(0)
	for _, wait := range waits {
		// on the passes' five-minute grid
		if wait < settings.RecoveryInterval-settings.RecoveryJitter || settings.RecoveryInterval+settings.RecoveryJitter < wait {
			t.Fatalf("waited %s between probes for its return, not half an hour within a quarter hour either way: %v", wait, waits)
		}
		waitSum += wait
	}
	// the offsets average out, and the pass that runs a due probe comes at
	// most a pass later
	if mean := waitSum / time.Duration(len(waits)); mean < settings.RecoveryInterval || settings.RecoveryInterval+ExtenderProbeTimeout < mean {
		t.Errorf("the mean wait between probes for its return was %s over %d waits", mean, len(waits))
	}
	if lastProbeTime := probeTimes[len(probeTimes)-1]; settings.RecoveryInterval+settings.RecoveryJitter < windowEnd.Sub(lastProbeTime) {
		t.Errorf("the last probe for its return was at %s, well before the window's end at %s", lastProbeTime, windowEnd)
	}

	// past the window nothing probes it, even when it would answer
	probes := len(probeTimes)
	world.setAnswer(func(target *model.NetworkExtenderProbeTarget) error {
		probes += 1
		return nil
	})
	before := probes
	result := world.pass()
	connect.AssertEqual(t, result.RecoveryProbed, 0)
	connect.AssertEqual(t, probes, before)
	connect.AssertEqual(t, world.store.extender(extenderId).active, false)
}

// One family of a dual-stack extender that came back is restored into the
// extender's record: the record queued names both families, so a client learns
// the address it had lost without waiting for the drip.
func TestExtenderProbeRecoveryRestoresAFamilyIntoTheRecord(t *testing.T) {
	world := newTestChurnWorld(t)
	extenderId := world.store.addExtender(server.NewId(), testExtenderChurnStart, 4, 6)
	world.pass()

	world.setAnswer(func(target *model.NetworkExtenderProbeTarget) error {
		if target.IpVersion == 4 {
			return errTestChurnExtenderDown
		}
		return nil
	})
	for range ExtenderMaxConsecutiveProbeFailures {
		world.pass()
	}
	extender := world.store.extender(extenderId)
	connect.AssertEqual(t, extender.active, true)
	connect.AssertEqual(t, extender.addresses[4].active, false)
	connect.AssertEqual(t, len(world.store.publishesOf(extenderId)), 0)

	world.setAnswer(func(target *model.NetworkExtenderProbeTarget) error {
		return nil
	})
	result := world.pass()
	connect.AssertEqual(t, result.Restored, 1)
	connect.AssertEqual(t, result.Unrevoked, 0)
	extender = world.store.extender(extenderId)
	connect.AssertEqual(t, extender.addresses[4].active, true)

	publishes := world.store.publishesOf(extenderId)
	connect.AssertEqual(t, len(publishes), 1)
	connect.AssertEqual(t, publishes[0].kind, model.NetworkExtenderPublishKindRecord)
	message := &protocol.ExtenderGossipMessage{}
	if err := proto.Unmarshal(publishes[0].message, message); err != nil {
		t.Fatal(err)
	}
	body, err := connect.NewExtenderRootKeySet(world.rootPublicKey).VerifyRecord(message.GetRecord())
	if err != nil {
		t.Fatal(err)
	}
	ipVersions := []uint32{}
	for _, address := range body.Addresses {
		ipVersions = append(ipVersions, address.IpVersion)
	}
	connect.AssertEqual(t, ipVersions, []uint32{4, 6})
}

// A probe for a return is no evidence about the prober: a directory of dead
// extenders waiting to come back does not make a healthy pass look like a
// prober fault, and the active addresses' failures still count.
func TestExtenderProbeRecoveryFailuresAreNotJudged(t *testing.T) {
	world := newTestChurnWorld(t)
	stubTestChurnControl(t, func(ipVersion int) string {
		return testChurnControlAbsent
	})

	// four operators with two extenders each, and twenty operators with one
	// each, whose extenders go down
	networkIds := []server.Id{}
	liveIds := []server.Id{}
	for range 4 {
		networkId := server.NewId()
		networkIds = append(networkIds, networkId)
		for range 2 {
			liveIds = append(liveIds, world.store.addExtender(networkId, testExtenderChurnStart, 4))
		}
	}
	dead := map[server.Id]bool{}
	for range 20 {
		dead[world.store.addExtender(server.NewId(), testExtenderChurnStart, 4)] = true
	}
	world.pass()
	world.setAnswer(func(target *model.NetworkExtenderProbeTarget) error {
		if dead[target.ExtenderId] {
			return errTestChurnExtenderDown
		}
		return nil
	})
	for range ExtenderMaxConsecutiveProbeFailures {
		world.pass()
	}
	connect.AssertEqual(t, world.store.revokedCount(), 20)

	// then one of the four operators goes down too. With the twenty probes for
	// a return counted, 22 of 28 addresses on 21 of 24 networks would read as
	// the prober's; the active addresses alone are 2 of 8
	world.setAnswer(func(target *model.NetworkExtenderProbeTarget) error {
		if dead[target.ExtenderId] || target.NetworkId == networkIds[0] {
			return errTestChurnExtenderDown
		}
		return nil
	})
	revoked := 0
	for range ExtenderMaxConsecutiveProbeFailures {
		result := world.pass()
		connect.AssertEqual(t, result.RecoveryProbed, 20)
		connect.AssertEqual(t, len(result.HeldFamilies), 0)
		revoked += result.Revoked
	}
	connect.AssertEqual(t, revoked, 2)
	for _, extenderId := range liveIds[:2] {
		connect.AssertEqual(t, world.store.extender(extenderId).active, false)
	}
	for _, extenderId := range liveIds[2:] {
		connect.AssertEqual(t, world.store.extender(extenderId).active, true)
	}
}

// In a held pass the probes for a return that fail are not stamped either, so
// a prober fault does not push the return of an extender out by an interval.
func TestExtenderProbeRecoveryFailuresInAHeldPassAreNotStamped(t *testing.T) {
	world := newTestChurnWorld(t)
	control := testChurnControlOk
	stubTestChurnControl(t, func(ipVersion int) string {
		return control
	})

	downId := world.store.addExtender(server.NewId(), testExtenderChurnStart, 4)
	upId := world.store.addExtender(server.NewId(), testExtenderChurnStart, 4)
	world.pass()
	world.setAnswer(func(target *model.NetworkExtenderProbeTarget) error {
		if target.ExtenderId == downId {
			return errTestChurnExtenderDown
		}
		return nil
	})
	for range ExtenderMaxConsecutiveProbeFailures {
		world.pass()
	}
	connect.AssertEqual(t, world.store.extender(downId).active, false)
	stampedAt := *world.store.extender(downId).addresses[4].lastProbeTime

	// the prober loses its route, its control with it
	control = testChurnControlFailed
	world.setAnswer(testChurnAlwaysFail(errTestChurnProberUnreachable))
	result := world.pass()
	connect.AssertEqual(t, result.HeldFamilies, []string{"ipv4 " + extenderProbeVerdictControlFailed})
	connect.AssertEqual(t, result.RecoveryProbed, 1)
	connect.AssertEqual(t, world.store.extender(upId).addresses[4].failures, 0)
	connect.AssertEqual(t, *world.store.extender(downId).addresses[4].lastProbeTime, stampedAt)
}
