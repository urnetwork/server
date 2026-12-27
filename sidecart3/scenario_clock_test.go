package sidecart3

import (
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A device whose settings name a clock runs on it, so a test that moves that device's calendar moves the device. The
// scenario's clock is for the others, and real time for a scenario with none.
func TestT3DeviceKeepsItsOwnClock(t *testing.T) {
	own, scenario := sidecartest.NewFakeClock(time.Now()), sidecartest.NewFakeClock(time.Now())
	settings := DefaultT3SidecarSettings()
	plain, named := sidecar.DefaultSidecarSettings(), sidecar.DefaultSidecarSettings()
	named.Clock = own
	if _, ok := settings.clockFor(plain).(sidecar.RealClock); !ok {
		t.Error("a device of a scenario with no clock is off real time")
	}
	if settings.clockFor(named) != sidecar.Clock(own) {
		t.Error("a device lost its own clock to real time")
	}
	settings.DeviceClock = scenario
	if settings.clockFor(plain) != sidecar.Clock(scenario) {
		t.Error("a device with no clock of its own is off the scenario's")
	}
	if settings.clockFor(named) != sidecar.Clock(own) {
		t.Error("a device lost its own clock to the scenario's")
	}
}
