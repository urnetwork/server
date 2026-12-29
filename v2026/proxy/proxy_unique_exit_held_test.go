package proxy

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The held exits a device can be pinned to
func testHeldProxyExit(provider server.Id, replaceMode string) *model.ProxyExitForDevice {
	return &model.ProxyExitForDevice{
		AssignmentId:     server.NewId(),
		ProviderClientId: provider,
		State:            "replacing",
		FailingReason:    model.ProxyExitReasonUnreachable,
		ReplaceMode:      replaceMode,
	}
}

// The cause, pinned: the device of an auto proxy whose exit is held stays
// pinned to it, and did not check it, so an exit that answered again after a
// minute stayed held until the sweep found another one, for hours when supply
// is short. The device checks it every HeldConfirmInterval, not at every poll,
// and moves nowhere. A check that fails is not reported: the exit is held.
func TestUniqueExitDeviceChecksAHeldAutoExit(t *testing.T) {
	defer model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{9}, 32))()
	provider := server.NewId()
	exit := testHeldProxyExit(provider, model.UniqueExitReplaceAuto)
	device := newTestUniqueExitDevice(&provider, exit)
	device.source.outcome = model.ProxyExitConfirmStale
	ctx := context.Background()

	device.loop.step(ctx)
	connect.AssertEqual(t, device.source.confirmed, []server.Id{exit.AssignmentId})
	connect.AssertEqual(t, bytes.Equal(device.source.confirms[0], model.UniqueExitEgressKey(device.echoIp)), true)
	// four polls of 15 s make one interval
	for range 3 {
		device.clock.Advance(15 * time.Second)
		device.loop.step(ctx)
		connect.AssertEqual(t, len(device.source.confirms), 1)
	}
	device.clock.Advance(15 * time.Second)
	device.loop.step(ctx)
	connect.AssertEqual(t, len(device.source.confirms), 2)

	device.echoErr = errors.New("no route")
	for range 5 {
		device.clock.Advance(time.Minute)
		device.loop.step(ctx)
	}
	connect.AssertEqual(t, len(device.source.confirms), 2)
	connect.AssertEqual(t, len(device.source.failings), 0)
	connect.AssertEqual(t, len(device.locations), 0)
}

// An exit back with its proxy is confirmed at once when something other than
// the device's own check gave it back (the held lane, from a probe), since only
// the device can say that it reaches the exit. A device whose own check gave it
// back has just confirmed it.
func TestUniqueExitDeviceConfirmsAReturnedExitAtOnce(t *testing.T) {
	defer model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{9}, 32))()
	ctx := context.Background()
	for _, c := range []struct {
		outcome string
		// the confirms after the step that finds the exit active again
		confirms int
	}{
		{model.ProxyExitConfirmStale, 3},
		{model.ProxyExitConfirmMatch, 2},
		{model.ProxyExitConfirmChangedUnique, 2},
	} {
		provider := server.NewId()
		exit := testHeldProxyExit(provider, model.UniqueExitReplaceAuto)
		exit.State = "active"
		device := newTestUniqueExitDevice(&provider, exit)
		device.loop.step(ctx)
		connect.AssertEqual(t, len(device.source.confirms), 1)

		exit.State = "replacing"
		device.source.outcome = c.outcome
		device.clock.Advance(15 * time.Second)
		device.loop.step(ctx)
		connect.AssertEqual(t, len(device.source.confirms), 2)

		exit.State = "active"
		device.source.outcome = ""
		device.clock.Advance(15 * time.Second)
		device.loop.step(ctx)
		if got := len(device.source.confirms); got != c.confirms {
			t.Errorf("held check answered %s: %d confirms, want %d", c.outcome, got, c.confirms)
		}
		connect.AssertEqual(t, len(device.locations), 0)
	}
}

// A manual proxy's exit is held until its owner rotates it, so its device does
// not check it.
func TestUniqueExitDeviceDoesNotCheckAHeldManualExit(t *testing.T) {
	defer model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{9}, 32))()
	provider := server.NewId()
	device := newTestUniqueExitDevice(&provider, testHeldProxyExit(provider, model.UniqueExitReplaceManual))
	for range 5 {
		device.loop.step(context.Background())
		device.clock.Advance(time.Minute)
	}
	connect.AssertEqual(t, len(device.source.confirms), 0)
}
