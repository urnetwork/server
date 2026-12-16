package sidecart3

// The sidecar tier's routes of a network's log into api's place (sidecar_tier.go's RouteConfigLog), which need no
// store: server's sequencer goes in api's place for the routed network and the world's comes back when the last route
// ends; a second network routed to the same sequencer shares it; one routed to another sequencer, or to a log that is
// not server's sequencer, is refused with api's sequencer unchanged; and the tier's close puts the world's back.

import (
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/model"
)

// An admission api that is not server's sequencer, as T2's FakeApi is.
type tierRouteOtherApi struct {
	sidecartest.AdmissionApi
}

// The sequencer api's process holds now, nil for none.
func tierRouteCurrent() *model.ConfigLogSequencer {
	sequencer, _ := model.CurrentConfigLogSequencer()
	return sequencer
}

func TestSidecarTierRoutesOneLogInApisPlace(t *testing.T) {
	worldSequencer := &model.ConfigLogSequencer{}
	model.SetConfigLogSequencer(worldSequencer)
	defer model.SetConfigLogSequencer(nil)
	tier := &sidecarTier{networks: map[sidecar.Id]*T3Network{}, routes: map[sidecar.Id]bool{}}
	routed := &configLogApi{sequencer: &model.ConfigLogSequencer{}}
	other := &configLogApi{sequencer: &model.ConfigLogSequencer{}}
	first, second, third := sidecar.NewId(), sidecar.NewId(), sidecar.NewId()

	if err := tier.RouteConfigLog(first, routed); err != nil {
		t.Fatal(err)
	}
	if tierRouteCurrent() != routed.sequencer {
		t.Fatal("the routed network's sequencer is not in api's place")
	}
	if err := tier.RouteConfigLog(second, routed); err != nil {
		t.Fatalf("a second network on the same sequencer: %v", err)
	}
	if err := tier.RouteConfigLog(third, other); err == nil {
		t.Error("a network routed to another sequencer while one is routed was taken")
	}
	if err := tier.RouteConfigLog(third, &tierRouteOtherApi{}); err == nil {
		t.Error("a log that is not server's sequencer was taken")
	}
	if tierRouteCurrent() != routed.sequencer {
		t.Error("a refused route moved api's sequencer")
	}
	if err := tier.RouteConfigLog(first, nil); err != nil {
		t.Fatal(err)
	}
	if tierRouteCurrent() != routed.sequencer {
		t.Error("ending one of two routes took the other's sequencer out")
	}
	if err := tier.RouteConfigLog(second, nil); err != nil {
		t.Fatal(err)
	}
	if tierRouteCurrent() != worldSequencer {
		t.Fatal("ending the last route did not put the world's sequencer back")
	}
	// ending a route that is not there changes nothing
	if err := tier.RouteConfigLog(third, nil); err != nil || tierRouteCurrent() != worldSequencer {
		t.Errorf("ending no route: %v", err)
	}
	// with the last route gone, another sequencer may take api's place
	if err := tier.RouteConfigLog(third, other); err != nil || tierRouteCurrent() != other.sequencer {
		t.Fatalf("a route after the last ended: %v", err)
	}

	// the tier's close puts the world's sequencer back, as its world's own close then takes it out, and takes no route
	// after
	if !tier.closeRoutes() {
		t.Fatal("an open tier's close ended nothing")
	}
	if tierRouteCurrent() != worldSequencer {
		t.Error("closing left the routed sequencer in api's place")
	}
	if tier.closeRoutes() {
		t.Error("a second close ended routes again")
	}
	if err := tier.RouteConfigLog(first, routed); err == nil {
		t.Error("a closed tier took a route")
	}
	if err := tier.RouteConfigLog(first, nil); err != nil {
		t.Errorf("ending a route on a closed tier: %v", err)
	}
}
