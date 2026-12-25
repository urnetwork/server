package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Pure: with no control the pass is off at the default age, the floor.
func TestContractOriginUnlinkControlDefaultsOff(t *testing.T) {
	settings := DefaultContractOriginUnlinkSettings()
	control := NarrowContractOriginUnlinkControl(map[string]string{}, settings)
	if control.Mode != ContractHorizonModeOff {
		t.Fatalf("mode = %s, want off", control.Mode)
	}
	if control.Age != ContractOriginUnlinkFloor {
		t.Fatalf("age = %s, want the floor %s", control.Age, ContractOriginUnlinkFloor)
	}
}

// Pure: the age never goes below the floor or past the code's longest, and a
// field that does not parse narrows: mode off, rate zero, the longest age.
func TestContractOriginUnlinkControlNarrows(t *testing.T) {
	settings := DefaultContractOriginUnlinkSettings()
	settings.Age = time.Hour
	if age := NarrowContractOriginUnlinkControl(map[string]string{}, settings).Age; age != ContractOriginUnlinkFloor {
		t.Fatalf("a code age below the floor = %s, want the floor", age)
	}
	settings = DefaultContractOriginUnlinkSettings()
	cases := []struct {
		fields map[string]string
		mode   ContractHorizonMode
		age    time.Duration
	}{
		{fields: map[string]string{"mode": "on"}, mode: ContractHorizonModeOn, age: ContractOriginUnlinkFloor},
		{fields: map[string]string{"mode": "dry_run", "ageDays": "30"}, mode: ContractHorizonModeDryRun, age: 30 * 24 * time.Hour},
		{fields: map[string]string{"mode": "on", "ageDays": "3"}, mode: ContractHorizonModeOn, age: ContractOriginUnlinkFloor},
		{fields: map[string]string{"mode": "on", "ageDays": "100000000000"}, mode: ContractHorizonModeOn, age: settings.MaxAge},
		{fields: map[string]string{"mode": "on", "ageDays": "soon"}, mode: ContractHorizonModeOn, age: settings.MaxAge},
		{fields: map[string]string{"mode": "maybe"}, mode: ContractHorizonModeOff, age: ContractOriginUnlinkFloor},
		{fields: map[string]string{"mode": "on", "maxRowsPerSecond": "fast"}, mode: ContractHorizonModeOff, age: ContractOriginUnlinkFloor},
		{fields: map[string]string{"mode": "on", "maxRowsPerSecond": "0"}, mode: ContractHorizonModeOff, age: ContractOriginUnlinkFloor},
	}
	for _, c := range cases {
		control := NarrowContractOriginUnlinkControl(c.fields, settings)
		if control.Mode != c.mode || control.Age != c.age {
			t.Errorf("%v: mode %s age %s, want %s %s", c.fields, control.Mode, control.Age, c.mode, c.age)
		}
	}
	if rate := NarrowContractOriginUnlinkControl(map[string]string{"maxRowsPerSecond": "1e9"}, settings).MaxRowsPerSecond; rate != settings.MaxRowsPerSecond {
		t.Errorf("rate = %v, want the code's ceiling %v", rate, settings.MaxRowsPerSecond)
	}
	settings.Enable = false
	if mode := NarrowContractOriginUnlinkControl(map[string]string{"mode": "on"}, settings).Mode; mode != ContractHorizonModeOff {
		t.Errorf("disabled mode = %s, want off", mode)
	}
}

// Pure: the window is the earlier of the age and the SN floor, so an epoch
// recorded late holds the unlink back, and an unplaceable epoch (the zero
// time, from -infinity) holds everything.
func TestContractOriginUnlinkWindowFollowsTheSnFloor(t *testing.T) {
	now := time.Date(2026, time.December, 16, 12, 0, 0, 0, time.UTC)
	age := ContractOriginUnlinkFloor
	if window := contractOriginUnlinkWindowTime(now, age, nil); !window.Equal(now.Add(-age)) {
		t.Fatalf("window without epochs = %s, want %s", window, now.Add(-age))
	}
	late := now.Add(-30 * 24 * time.Hour)
	if window := contractOriginUnlinkWindowTime(now, age, &late); !window.Equal(late) {
		t.Fatalf("window behind a late epoch = %s, want the floor %s", window, late)
	}
	ahead := now.Add(-24 * time.Hour)
	if window := contractOriginUnlinkWindowTime(now, age, &ahead); !window.Equal(now.Add(-age)) {
		t.Fatalf("window with the floor ahead of the age = %s, want the age %s", window, now.Add(-age))
	}
	unplaced := time.Time{}
	unlinker := &contractOriginUnlinker{settings: DefaultContractOriginUnlinkSettings(), now: now, snFloor: &unplaced}
	unlinker.setAge(age)
	if unlinker.windowId != (server.Id{}) {
		t.Fatalf("window id with an unplaced epoch = %s, want the zero id, which reads nothing", unlinker.windowId)
	}
}

// Pure: an epoch build that meets a contract the unlink reached refuses the
// epoch instead of classifying its shares by the zero id.
func TestStEpochRefusesAnUnlinkedOrigin(t *testing.T) {
	origin := server.NewId()
	payer := server.NewId()
	zero := server.Id{}
	if err := stEpochUnlinkedOriginError(&stEpochUsageRow{contractId: server.NewId(), originNetworkId: &origin, payerNetworkId: &payer}); err != nil {
		t.Fatalf("a linked row: %v", err)
	}
	if err := stEpochUnlinkedOriginError(&stEpochUsageRow{contractId: server.NewId(), originNetworkId: &origin}); err != nil {
		t.Fatalf("an unfunded row: %v", err)
	}
	if err := stEpochUnlinkedOriginError(&stEpochUsageRow{contractId: server.NewId(), originNetworkId: &zero, payerNetworkId: &payer}); err == nil {
		t.Fatalf("an unlinked origin was accepted")
	}
	if err := stEpochUnlinkedOriginError(&stEpochUsageRow{contractId: server.NewId(), originNetworkId: &origin, payerNetworkId: &zero}); err == nil {
		t.Fatalf("an unlinked payer was accepted")
	}
}
