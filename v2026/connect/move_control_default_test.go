// What the connect service does with no Redis move control, a lost one and an
// unreadable one. The control holds switches of several parts, so one part's
// code default must not depend on, or change, another's: the mover starts only
// by an operator's word, and everything else runs without the control.
package connect

import (
	"errors"
	"testing"

	"github.com/urnetwork/server/v2026/edgeplacement"
	"github.com/urnetwork/server/v2026/model"
)

// The connect service's settings of every reader of the control, in one
// ceiling.
func moveControlDefaultTestCeiling() model.ConnectMoveControlCeiling {
	settings := exchangeSettingsForRun(RunOptions{Port: 443})
	handlerSettings := DefaultConnectHandlerSettings()
	placementSettings := edgeplacement.DefaultEdgePlacementSettings()
	ceiling := moveControlCeiling(settings)
	ceiling.EnablePlacement = placementSettings.EnablePlacement
	ceiling.EnableLocalPlacement = placementSettings.EnableLocalPlacement
	ceiling.EnableTransportDelay = handlerSettings.EnableTransportDelay
	ceiling.EnableLocalTransport = settings.EnableLocalTransport
	ceiling.LocalTransportDefault = settings.LocalTransportDefault
	ceiling.EnableLocalForward = settings.EnableLocalForward
	ceiling.LocalForwardDefault = settings.LocalForwardDefault
	ceiling.KeyExchangeMinVersion = handlerSettings.KeyExchangeMinVersion
	return ceiling
}

// A control that was never set, that is empty, that lost its mover field, or
// that sets only what another part reads: the mover is off, and drain moves,
// placement, the local preference, in-process delivery and the key exchange
// minimum are on.
func TestWithoutAControlOnlyTheMoverIsOff(t *testing.T) {
	for _, c := range []struct {
		name   string
		fields map[string]string
	}{
		{name: "absent"},
		{name: "empty", fields: map[string]string{}},
		{name: "the fields of other parts", fields: map[string]string{
			model.ConnectMoveControlFieldLocalTransport:        "all",
			model.ConnectMoveControlFieldLocalForward:          "all",
			model.ConnectMoveControlFieldKeyExchangeMinVersion: DefaultKeyExchangeMinVersion,
		}},
		{name: "a mode that is none", fields: map[string]string{model.ConnectMoveControlFieldMode: ""}},
	} {
		control := model.NarrowConnectMoveControl(c.fields, moveControlDefaultTestCeiling())
		if control.Mode != model.ConnectMoveModeOff {
			t.Errorf("%s: the mover is %v", c.name, control.Mode)
		}
		if !control.DrainMoves || !control.Placement || !control.LocalPlacement || !control.TransportDelay {
			t.Errorf("%s: drain moves=%t placement=%t local placement=%t delay=%t, want all on",
				c.name, control.DrainMoves, control.Placement, control.LocalPlacement, control.TransportDelay)
		}
		for _, block := range []string{"beta", "g1", "g2", "g3", "g4"} {
			if !control.LocalTransportAllows(block) || !control.LocalForwardAllows(block) {
				t.Errorf("%s: block %s does not deliver in process", c.name, block)
			}
		}
		if control.KeyExchangeMinVersion != DefaultKeyExchangeMinVersion {
			t.Errorf("%s: key exchange minimum %q", c.name, control.KeyExchangeMinVersion)
		}
	}
}

// A running mover stops when its control is lost or cannot be read, sends
// nothing from then on, and the process keeps publishing its load.
func TestALostControlStopsTheMover(t *testing.T) {
	fixture := newMoveTestFixture(t, 1000, 200)
	fixture.addIdleCandidates(40)
	if fixture.settings.MoveDefaultMode != "off" {
		t.Fatalf("the default mode is %q", fixture.settings.MoveDefaultMode)
	}
	fixture.store.setControl(map[string]string{model.ConnectMoveControlFieldMode: "on"})
	if outcome := fixture.mover.tick(); outcome != moverTickMoved {
		t.Fatalf("outcome = %s", outcome)
	}
	sentCount := len(fixture.executor.sentRequests())
	fixture.store.setControl(nil)
	if outcome := fixture.mover.tick(); outcome != moverTickOff {
		t.Errorf("lost control outcome = %s", outcome)
	}
	fixture.store.setControl(map[string]string{model.ConnectMoveControlFieldMode: "on"})
	fixture.store.controlErr = errors.New("redis: connection refused")
	if outcome := fixture.mover.tick(); outcome != moverTickStoreError {
		t.Errorf("unreadable control outcome = %s", outcome)
	}
	if count := len(fixture.executor.sentRequests()); count != sentCount {
		t.Errorf("%d moves without a control", count-sentCount)
	}
	// the load reports need the code switch and an interval, no control
	if settings := exchangeSettingsForRun(RunOptions{Port: 443}); !settings.EnableMove || settings.MoveLoadPublishInterval <= 0 {
		t.Errorf("enable move=%t, load interval %s: no load reports", settings.EnableMove, settings.MoveLoadPublishInterval)
	}
}
