package controller

import (
	"testing"

	"github.com/urfoundation/sn/v2026/ctf"

	"github.com/urnetwork/server/v2026/model"
)

// Capture the flag's census published every candidate's unit keyed with
// verify.yml's egress hash key, as the verify evidence keys the same prefix.
// A build now relabels every unit with a key of its own before it stores or
// encodes one: the census, its stored members and the draw's winners, whose
// awards record them, all carry the build's labels; the members of one unit
// share one, and another build labels them anew (owner decision, 2026-12-12:
// "Fresh key per build").
func TestCtfCensusPublishesItsBuildsUnitLabels(t *testing.T) {
	build := func(key []byte) (*ctfCensusDecision, *ctf.Census, map[[32]byte]bool) {
		f := newCtfCensusFixture()
		ids := ctfTestClientIds(5)
		// two providers in one unit, one in another, and an extender
		f.provider(ids[0], "is", "u0", "a0")
		f.present(model.CtfRoleProvider, ids[0], "is", 0, 672)
		f.provider(ids[1], "is", "u0", "a1")
		f.present(model.CtfRoleProvider, ids[1], "is", 0, 672)
		f.provider(ids[2], "de", "u2", "a2")
		f.present(model.CtfRoleProvider, ids[2], "de", 0, 672)
		f.extender(ids[3], "is", "x3", "e3")
		f.present(model.CtfRoleExtender, ids[3], "is", 0, 672)
		decision := decideCtfCensus(f.facts)
		staticUnits := map[[32]byte]bool{}
		for _, member := range decision.Members {
			if member.Unit != nil {
				staticUnits[*member.Unit] = true
			}
		}
		relabelCtfCensusUnits(decision, key)
		encoded, err := encodeCtfCensus(1, 8, &f.facts.Excused, decision, nil)
		if err != nil {
			t.Fatal(err)
		}
		census, err := ctf.DecodeCensus(encoded.Header, encoded.Objects)
		if err != nil {
			t.Fatal(err)
		}
		return decision, census, staticUnits
	}

	key := model.NewCensusUnitLabelKey()
	decision, census, staticUnits := build(key)
	if len(census.Candidates) != 4 {
		t.Fatalf("%d candidates, want 4", len(census.Candidates))
	}
	labels := map[[32]byte]bool{}
	for _, candidate := range census.Candidates {
		if staticUnits[candidate.Unit] {
			t.Fatalf("the census publishes candidate %x's unit keyed as the verify evidence keys it", candidate.ClientID)
		}
		if !ctfIsUnitLabel(candidate.Unit, key, "u0", "u2", "x3") {
			t.Fatalf("candidate %x's unit is not its unit's label in this build", candidate.ClientID)
		}
		labels[candidate.Unit] = true
	}
	// one label per unit
	if len(labels) != 3 {
		t.Fatalf("the census holds %d labels for its 3 units", len(labels))
	}
	for _, member := range decision.Members {
		if member.Unit != nil && !labels[*member.Unit] {
			t.Fatalf("stored member %s keeps a unit the census does not publish", member.ClientId)
		}
	}
	// the draw's winners, which the awards record, carry the census's labels
	draw := ctf.DrawCensus(census.Candidates, [32]byte{7}, nil)
	winners := 0
	for _, pot := range draw.Winners {
		for _, winner := range pot {
			winners++
			if !labels[winner.Unit] {
				t.Fatalf("a winner's unit %x is not a label of the census", winner.Unit)
			}
		}
	}
	if winners != 3 {
		t.Fatalf("%d winners, want one per unit and role, 3", winners)
	}

	// another build labels the same units anew
	_, again, _ := build(model.NewCensusUnitLabelKey())
	for _, candidate := range again.Candidates {
		if labels[candidate.Unit] {
			t.Fatal("two builds label a unit alike")
		}
	}
}

// Whether unit is the label under key of one of the fixture's unit labels.
func ctfIsUnitLabel(unit [32]byte, key []byte, unitLabels ...string) bool {
	for _, unitLabel := range unitLabels {
		if unit == model.CensusUnitLabelOfUnit(ctfTestHash(unitLabel), key) {
			return true
		}
	}
	return false
}
