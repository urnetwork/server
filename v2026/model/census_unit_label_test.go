package model

import (
	"bytes"
	"net/netip"
	"testing"
)

// A published census labeled its units with verify.yml's egress hash key, the
// key every signed trail hop and pin keys the same prefixes with, so a unit
// joined a census to every other census and to the verify evidence. Each build
// now labels them with a fresh key of its own: one unit has one label in a
// build, and its label in another build, or its verify hash, is another value
// (owner decision, 2026-12-12: "Fresh key per build").
func TestCensusUnitLabelsJoinNoOtherBuild(t *testing.T) {
	settings := DefaultVerifySettings()
	settings.EgressHashKey = bytes.Repeat([]byte{0x31}, 32)
	first, second := NewCensusUnitLabelKey(), NewCensusUnitLabelKey()
	if len(first) != CensusUnitLabelKeySize || bytes.Equal(first, second) || bytes.Equal(first, make([]byte, CensusUnitLabelKeySize)) {
		t.Fatal("a build's label key is not a fresh random key")
	}
	address, neighbor, other := netip.MustParseAddr("198.51.100.9"), netip.MustParseAddr("198.51.100.14"), netip.MustParseAddr("198.51.100.17")
	label := CensusUnitLabel(address, first, settings)
	if CensusUnitLabel(neighbor, first, settings) != label {
		t.Fatal("two addresses of one /29 have two labels in one build")
	}
	if CensusUnitLabel(other, first, settings) == label {
		t.Fatal("two /29s have one label")
	}
	if CensusUnitLabel(address, second, settings) == label {
		t.Fatal("a unit has one label in two builds")
	}
	if label == VerifyEgressIpHashWithSettings(address, settings) {
		t.Fatal("a unit's label is its verify hash")
	}
	v6, v6Neighbor := netip.MustParseAddr("2001:db8:1:2::1"), netip.MustParseAddr("2001:db8:1:ffff::1")
	if CensusUnitLabel(v6, first, settings) != CensusUnitLabel(v6Neighbor, first, settings) {
		t.Fatal("two addresses of one /48 have two labels in one build")
	}

	unit := VerifyEgressIpHashWithSettings(address, settings)
	unitLabel := CensusUnitLabelOfUnit(unit, first)
	if CensusUnitLabelOfUnit(unit, first) != unitLabel || CensusUnitLabelOfUnit(unit, second) == unitLabel || unitLabel == unit {
		t.Fatal("a keyed unit's label is not one value per build, or is the unit itself")
	}
}
