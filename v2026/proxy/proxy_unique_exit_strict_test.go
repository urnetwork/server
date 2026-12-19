package proxy

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A strict device's traffic surface, as the device sees it: whether a new
// connection opens, whether an open one still reads and writes, and whether a
// WireGuard packet passes.
type testStrictSurface struct {
	device *ProxyDevice
	dials  int
	conn   *uniqueExitShareConn
}

func newTestStrictSurface(gate *uniqueExitGate, share *uniqueExitShare) *testStrictSurface {
	surface := &testStrictSurface{}
	surface.device = &ProxyDevice{
		ctx:             context.Background(),
		uniqueExitShare: share,
		uniqueExitGate:  gate,
		dialForTest: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			surface.dials += 1
			client, _ := net.Pipe()
			return client, nil
		},
	}
	surface.conn = &uniqueExitShareConn{Conn: &testCountingConn{}, ctx: context.Background(), share: share, gate: gate}
	return surface
}

// whether new connections open, open ones write, and packets pass
func (self *testStrictSurface) carries(t testing.TB) bool {
	conn, dialErr := self.device.DialContext(context.Background(), "tcp", "198.51.100.1:443")
	if conn != nil {
		conn.Close()
	}
	_, writeErr := self.conn.Write([]byte("x"))
	packet, reason := self.device.policeUniqueExitPacket("client_to_destination", 1)
	if (dialErr == nil) != (writeErr == nil) || (dialErr == nil) != packet {
		t.Fatalf("the surface disagrees: dial %v, write %v, packet %v", dialErr, writeErr, packet)
	}
	if !packet && reason != wireGuardDropStrictGate {
		t.Fatalf("a packet the gate stopped was dropped as %s", wireGuardDropReasonNames[reason])
	}
	if dialErr != nil && !errors.Is(dialErr, errUniqueExitGateClosed) {
		t.Fatalf("dial refused with %v, want the gate's refusal", dialErr)
	}
	return dialErr == nil
}

// The customer's ask, pinned: "keep the same IP for the whole session, and
// fail if that exit goes offline". A strict device carries nothing until its
// first confirm matches the pinned address; it closes the moment its exit is
// marked failing (offline here) or a confirm sees another address, so no
// request leaves through a different IP; while closed it confirms at every
// step, and the pinned address answering again reopens it. A device that is
// not strict has no gate and is never closed.
func TestStrictUniqueExitDeviceFailsClosedUntilItsPinnedAddressConfirms(t *testing.T) {
	defer model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{9}, 32))()
	ctx := context.Background()
	provider := server.NewId()
	device := newTestUniqueExitDevice(&provider, &model.ProxyExitForDevice{
		AssignmentId:     server.NewId(),
		ProviderClientId: provider,
		State:            "pending",
		ReplaceMode:      model.UniqueExitReplaceStrict,
	})
	gate := newUniqueExitGate()
	device.loop.gate = gate
	surface := newTestStrictSurface(gate, device.loop.share)

	// created closed: nothing leaves before the pinned address is confirmed
	connect.AssertEqual(t, surface.carries(t), false)
	connect.AssertEqual(t, surface.dials, 0)

	device.loop.step(ctx)
	connect.AssertEqual(t, len(device.source.confirms), 1)
	connect.AssertEqual(t, surface.carries(t), true)

	// the sweeper marks the exit offline: the gate closes at the next step,
	// before any confirm, and a failed echo keeps it closed
	device.source.exit.State = "active"
	device.source.exit.FailingReason = model.ProxyExitReasonOffline
	device.echoErr = errors.New("no route")
	device.loop.step(ctx)
	connect.AssertEqual(t, surface.carries(t), false)
	// closed, it confirms at every step without waiting out the interval
	confirmsBefore := len(device.source.confirms)
	device.echoErr = nil
	device.loop.step(ctx)
	connect.AssertEqual(t, len(device.source.confirms), confirmsBefore+1)
	// the provider is back with the pinned address: the confirm matches
	connect.AssertEqual(t, surface.carries(t), true)
	device.source.exit.FailingReason = ""

	// a confirm sees another address: closed, and stays closed while the
	// confirms keep seeing it
	device.clock.Advance(device.loop.settings.StrictConfirmInterval)
	device.source.outcome = model.ProxyExitConfirmChangedHeld
	device.loop.step(ctx)
	connect.AssertEqual(t, surface.carries(t), false)
	device.source.exit.State = "replacing"
	device.source.exit.FailingReason = model.ProxyExitReasonIpChanged
	device.source.outcome = model.ProxyExitConfirmStale
	device.loop.step(ctx)
	connect.AssertEqual(t, surface.carries(t), false)
	// the pinned address answers again and the model reactivates the exit
	device.source.outcome = ""
	device.loop.step(ctx)
	connect.AssertEqual(t, surface.carries(t), true)

	// a new exit (a rotate) carries nothing until it is confirmed
	device.source.outcome = model.ProxyExitConfirmStale
	second := server.NewId()
	device.source.exit = &model.ProxyExitForDevice{
		AssignmentId:     server.NewId(),
		ProviderClientId: second,
		State:            "pending",
		ReplaceMode:      model.UniqueExitReplaceStrict,
	}
	device.loop.step(ctx)
	connect.AssertEqual(t, surface.carries(t), false)
	device.source.outcome = ""
	device.loop.step(ctx)
	connect.AssertEqual(t, surface.carries(t), true)

	// a device that is not strict has no gate: a failing exit still carries
	// whatever its one window client can
	plain := newTestStrictSurface(nil, newUniqueExitShare(device.clock.Now))
	connect.AssertEqual(t, plain.carries(t), true)
}

// A strict device in use, on the loop's own clock: the test says when user
// traffic moved, and the loop asks it as it asks the device.
type testStrictDevice struct {
	*testUniqueExitDevice
	surface     *testStrictSurface
	lastTraffic time.Time
}

// newTestStrictDevice is an open strict device whose first confirm matched.
func newTestStrictDevice(t testing.TB) *testStrictDevice {
	provider := server.NewId()
	strict := &testStrictDevice{
		testUniqueExitDevice: newTestUniqueExitDevice(&provider, &model.ProxyExitForDevice{
			AssignmentId:     server.NewId(),
			ProviderClientId: provider,
			State:            "active",
			ReplaceMode:      model.UniqueExitReplaceStrict,
		}),
	}
	gate := newUniqueExitGate()
	strict.loop.gate = gate
	strict.loop.userActivitySince = func(since time.Time) bool {
		return !strict.lastTraffic.Before(since)
	}
	strict.surface = newTestStrictSurface(gate, strict.loop.share)
	strict.loop.step(context.Background())
	connect.AssertEqual(t, len(strict.source.confirms), 1)
	connect.AssertEqual(t, strict.surface.carries(t), true)
	return strict
}

func (self *testStrictDevice) traffic() {
	self.lastTraffic = self.clock.Now()
}

// The longest wait between two polls of the loop.
func testLongestPoll(settings *model.UniqueExitSettings) time.Duration {
	return settings.AssignmentPollInterval + uniqueExitPollJitter(settings)
}

// How long a changed address carries traffic, pinned: a strict proxy in use
// whose exit changes address right after a confirm is closed at its next poll,
// under 19 s later. The check ran once a minute and a poll only looked whether
// one was due, so the fourth poll closed it, up to 75 s later.
func TestStrictUniqueExitDeviceInUseClosesAtThePollAfterItsAddressChanges(t *testing.T) {
	defer model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{9}, 32))()
	for _, longest := range []bool{false, true} {
		device := newTestStrictDevice(t)
		poll := device.loop.settings.AssignmentPollInterval
		if longest {
			poll = testLongestPoll(device.loop.settings)
		}
		device.source.outcome = model.ProxyExitConfirmChangedHeld
		carried := time.Duration(0)
		for device.surface.carries(t) && carried < time.Hour {
			device.traffic()
			device.clock.Advance(poll)
			carried += poll
			device.loop.step(context.Background())
		}
		if testLongestPoll(device.loop.settings) < carried {
			t.Fatalf("a changed address carried traffic for %s, want one poll, at most %s", carried, testLongestPoll(device.loop.settings))
		}
		connect.AssertEqual(t, len(device.source.confirms), 2)
	}
}

// A strict proxy in use is checked at every poll, through pauses in its
// traffic: with one request a minute, every poll still checks, so a pause does
// not hide a change until the next request. Once it had no traffic for the
// in-use window it is checked once a minute, and the first traffic after that
// is followed by a check at the next poll. A check that fails closes it, and
// from then on every poll checks, in use or not.
func TestStrictUniqueExitDeviceIsCheckedAtEveryPollUntilItIsQuiet(t *testing.T) {
	defer model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{9}, 32))()
	ctx := context.Background()
	device := newTestStrictDevice(t)
	settings := device.loop.settings
	// one poll, and whether it checked the exit
	poll := func() bool {
		before := len(device.source.confirms)
		device.clock.Advance(settings.AssignmentPollInterval)
		device.loop.step(ctx)
		return before < len(device.source.confirms)
	}

	// never used: 15, 30 and 45 s after the first check nothing is due
	for range 3 {
		connect.AssertEqual(t, poll(), false)
	}
	connect.AssertEqual(t, poll(), true)

	// one request a minute, and a check at every poll
	for range 5 {
		device.traffic()
		for range 4 {
			connect.AssertEqual(t, poll(), true)
		}
	}

	// the last request was a minute ago: every poll checks until the in-use
	// window has passed, then one poll in four
	for device.clock.Now().Add(settings.AssignmentPollInterval).Sub(device.lastTraffic) <= settings.StrictInUseWindow {
		connect.AssertEqual(t, poll(), true)
	}
	for range 2 {
		for range 3 {
			connect.AssertEqual(t, poll(), false)
		}
		connect.AssertEqual(t, poll(), true)
	}

	// traffic between two polls of a quiet proxy: the second one checks
	connect.AssertEqual(t, poll(), false)
	device.clock.Advance(time.Second)
	device.traffic()
	connect.AssertEqual(t, poll(), true)

	// a failed check closes the proxy and every poll checks, also once quiet
	device.echoErr = errors.New("no route")
	connect.AssertEqual(t, poll(), false)
	connect.AssertEqual(t, device.surface.carries(t), false)
	device.clock.Advance(2 * settings.StrictInUseWindow)
	device.loop.step(ctx)
	device.echoErr = nil
	connect.AssertEqual(t, poll(), true)
	connect.AssertEqual(t, device.surface.carries(t), true)
}

// However short the in-use window is set, a check follows any traffic at the
// next poll: also traffic during a check, which is after the check's time.
func TestStrictUniqueExitDeviceAlwaysChecksAfterTraffic(t *testing.T) {
	defer model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{9}, 32))()
	ctx := context.Background()
	device := newTestStrictDevice(t)
	device.loop.settings.StrictInUseWindow = 0
	poll := func() int {
		device.clock.Advance(device.loop.settings.AssignmentPollInterval)
		device.loop.step(ctx)
		return len(device.source.confirms)
	}
	device.traffic()
	connect.AssertEqual(t, poll(), 2)
	connect.AssertEqual(t, poll(), 2)
	device.echoHook = device.traffic
	device.traffic()
	connect.AssertEqual(t, poll(), 3)
	device.echoHook = nil
	connect.AssertEqual(t, poll(), 4)
	connect.AssertEqual(t, poll(), 4)
}

// The short check is a strict proxy's alone: an auto or manual proxy in use is
// confirmed once every ConfirmInterval, as before.
func TestUniqueExitDeviceThatIsNotStrictIsNotCheckedMoreOften(t *testing.T) {
	defer model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{9}, 32))()
	ctx := context.Background()
	provider := server.NewId()
	device := newTestUniqueExitDevice(&provider, &model.ProxyExitForDevice{
		AssignmentId:     server.NewId(),
		ProviderClientId: provider,
		State:            "active",
		ReplaceMode:      model.UniqueExitReplaceAuto,
	})
	device.loop.userActivitySince = func(since time.Time) bool { return true }
	settings := device.loop.settings
	device.loop.step(ctx)
	connect.AssertEqual(t, len(device.source.confirms), 1)
	waited := time.Duration(0)
	for ; waited+settings.AssignmentPollInterval < settings.ConfirmInterval; waited += settings.AssignmentPollInterval {
		device.clock.Advance(settings.AssignmentPollInterval)
		device.loop.step(ctx)
	}
	connect.AssertEqual(t, len(device.source.confirms), 1)
	device.clock.Advance(settings.ConfirmInterval - waited)
	device.loop.step(ctx)
	connect.AssertEqual(t, len(device.source.confirms), 2)
}

// The device's loop reads the device's own record of user traffic, and a check
// is due within one poll of any traffic at the default settings.
func TestStrictUniqueExitLoopReadsItsDevicesTraffic(t *testing.T) {
	settings := model.DefaultUniqueExitSettings()
	connect.AssertEqual(t, settings.StrictConfirmInterval, 15*time.Second)
	connect.AssertEqual(t, settings.StrictQuietConfirmInterval, time.Minute)
	connect.AssertEqual(t, settings.StrictInUseWindow, 10*time.Minute)
	if settings.AssignmentPollInterval < settings.StrictConfirmInterval {
		t.Fatalf("a check every %s is not due at the first poll, %s after traffic", settings.StrictConfirmInterval, settings.AssignmentPollInterval)
	}

	device := &ProxyDevice{ctx: context.Background(), clientId: server.NewId()}
	loop := device.newUniqueExitLoop("https://api.example", nil, true)
	connect.AssertEqual(t, device.uniqueExitGate != nil, true)
	before := server.NowUtc()
	connect.AssertEqual(t, loop.userActivitySince(before), false)
	device.UpdateActivity()
	connect.AssertEqual(t, loop.userActivitySince(before), true)
	connect.AssertEqual(t, loop.userActivitySince(server.NowUtc().Add(time.Hour)), false)

	// under 19 s, the bound the settings and the design document state
	if 19*time.Second <= testLongestPoll(settings) {
		t.Fatalf("two polls can be %s apart, want under 19 s", testLongestPoll(settings))
	}
}
