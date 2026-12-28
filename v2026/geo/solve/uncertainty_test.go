package solve

import (
	"math"
	"testing"
)

// The post-solve uncertainty (NodeResult.UncertaintyKm) against its closed
// form. A node with a 100 km genesis radius pings a peer 111 km east and,
// in the second case, a peer 111 km north as well, with round trips exact for
// the geometry, so nothing moves and every linearization is the unit vector
// toward its peer. The information is then w·I plus v along each peer's
// direction, w = 1/r² and v = n/d̂² (one reputation round, q = 1): pings to the
// east alone narrow the east and leave the north at the genesis radius, so
// the uncertainty stays 100 km; pings both ways give 1/√(w + v) along each.
func TestUncertaintyKmIsTheLeastInformedDirection(t *testing.T) {
	settings := symmetricSettings()
	settings.ReputationRounds = 1
	settings.LambdaRegion = 0
	settings.LambdaCountry = 0
	origin := LatLon{Latitude: 0, Longitude: 0}
	east := LatLon{Latitude: 0, Longitude: 1}
	north := LatLon{Latitude: 1, Longitude: 0}
	samples := 4
	rttMs := func(to LatLon) float64 {
		return DistanceKm(origin, to)/settings.KmPerMs + settings.OverheadMs
	}
	nodes := []Node{
		{Id: "a", Genesis: origin, RadiusKm: 100},
		{Id: "east", Genesis: east, RadiusKm: 5},
		{Id: "north", Genesis: north, RadiusKm: 5},
	}
	genesisWeight := 1.0 / (100 * 100)
	pingWeight := func(to LatLon) float64 {
		impliedKm := DistanceKm(origin, to)
		return float64(samples) / (impliedKm * impliedKm)
	}

	eastOnly := Solve(nodes, []Term{
		{Source: "a", Target: "east", RttMs: rttMs(east), Samples: samples},
	}, nil, nil, settings)
	a := eastOnly.Node("a")
	if 1e-6 < DistanceKm(a.Position, origin) {
		t.Fatalf("the node moved %g km on exact pings", DistanceKm(a.Position, origin))
	}
	if 1e-3*100 < math.Abs(a.UncertaintyKm-100) {
		t.Fatalf("pings to the east alone left an uncertainty of %.4f km, want the genesis radius of 100 km", a.UncertaintyKm)
	}

	both := Solve(nodes, []Term{
		{Source: "a", Target: "east", RttMs: rttMs(east), Samples: samples},
		{Source: "a", Target: "north", RttMs: rttMs(north), Samples: samples},
	}, nil, nil, settings)
	a = both.Node("a")
	want := 1 / math.Sqrt(genesisWeight+min(pingWeight(east), pingWeight(north)))
	t.Logf("east only %.2f km; east and north %.2f km, want %.2f km", eastOnly.Node("a").UncertaintyKm, a.UncertaintyKm, want)
	if 1e-3*want < math.Abs(a.UncertaintyKm-want) {
		t.Fatalf("pings both ways left an uncertainty of %.4f km, want %.4f km", a.UncertaintyKm, want)
	}

	// a node with no weighed pings has its genesis radius, floored at
	// GenesisMinRadiusKm
	lone := Solve([]Node{{Id: "lone", Genesis: origin, RadiusKm: 1}}, nil, nil, nil, settings)
	if 1e-9 < math.Abs(lone.Node("lone").UncertaintyKm-settings.GenesisMinRadiusKm) {
		t.Fatalf("a node without pings has an uncertainty of %g km, want %g km", lone.Node("lone").UncertaintyKm, settings.GenesisMinRadiusKm)
	}
}
