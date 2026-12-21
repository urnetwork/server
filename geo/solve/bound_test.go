// The default model's tests (2026-12-21 recalibration): each ping an upper
// bound on its pair's distance, each source's access delay taken off its
// round trips, each pair aggregated by its least round trip, and a bound past
// half the earth dropped.

package solve

import (
	"fmt"
	"math"
	mathrand "math/rand/v2"
	"testing"
)

// The countries of the bound tests: bands of longitude this many degrees wide
// over the synthetic continent's box, so a country is about 380 km across at
// its middle latitude.
const boundCountryWidthDegrees = 5.0

// The country a point is in: its band of longitude, west to east.
func boundCountryKey(p LatLon) string {
	return fmt.Sprintf("band-%d", int(math.Floor((p.Longitude-syntheticWest)/boundCountryWidthDegrees)))
}

// Containment by the bands of boundCountryKey: a point's country hinge is how
// far it is, along its parallel, from the band of the key, and 0 inside it. No
// regions.
type boundBandContainment struct {
}

// Implements Containment.
func (self *boundBandContainment) RegionHinge(_ LatLon, _ string) float64 {
	return 0
}

// Implements Containment.
func (self *boundBandContainment) CountryHinge(p LatLon, countryKey string) float64 {
	var band int
	if _, err := fmt.Sscanf(countryKey, "band-%d", &band); err != nil {
		return 0
	}
	west := syntheticWest + float64(band)*boundCountryWidthDegrees
	east := west + boundCountryWidthDegrees
	outsideDegrees := max(0, west-p.Longitude, p.Longitude-east)
	return outsideDegrees * equatorKmPerDegree * math.Cos(p.Latitude*math.Pi/180)
}

// The genesis radii the derive job anchors with, which the bound continent's
// nodes take in turn: an extender on a known host, a city lookup, a region
// lookup, a country lookup.
var boundRadiiKm = []float64{5, 25, 100, 1000}

// The continent of the bound tests: boundNodeCount nodes spread over the
// synthetic continent's box, each with its genesis at the truth and a radius
// of boundRadiiKm in turn, in the band country it is in.
const boundNodeCount = 24

// The bound continent's truths and nodes, from a fixed seed.
func newBoundContinent(seed int64) ([]LatLon, []Node, *mathrand.Rand) {
	random := mathrand.New(mathrand.NewPCG(uint64(seed), 1))
	truth := []LatLon{}
	nodes := []Node{}
	for i := 0; i < boundNodeCount; i += 1 {
		p := LatLon{
			Latitude:  syntheticSouth + random.Float64()*(syntheticNorth-syntheticSouth),
			Longitude: syntheticWest + random.Float64()*(syntheticEast-syntheticWest),
		}
		truth = append(truth, p)
		nodes = append(nodes, Node{
			Id:         syntheticNodeId(i),
			Genesis:    p,
			RadiusKm:   boundRadiiKm[i%len(boundRadiiKm)],
			CountryKey: boundCountryKey(p),
		})
	}
	return truth, nodes, random
}

// Every source's pings toward every peer: `samples` round trips each, of the
// propagation the truth implies (d/k + o), the source's access delay, and a
// queueing delay that is never negative (exponential, mean queueMeanMs).
func boundPings(
	settings *Settings,
	truth []LatLon,
	random *mathrand.Rand,
	samples int,
	queueMeanMs float64,
	accessDelayMs func(source int) float64,
) []Term {
	aggregator := NewAggregator(settings)
	for source := range truth {
		for target := range truth {
			if source == target {
				continue
			}
			propagationMs := DistanceKm(truth[source], truth[target])/settings.KmPerMs + settings.OverheadMs
			for j := 0; j < samples; j += 1 {
				queueMs := queueMeanMs * random.ExpFloat64()
				aggregator.Add(syntheticNodeId(source), syntheticNodeId(target), propagationMs+accessDelayMs(source)+queueMs)
			}
		}
	}
	return aggregator.Terms()
}

// The root cause of the fleet's 35 000-54 000 km residual (2026-12-21): the
// solver read each round trip as the distance itself, so a source's access
// delay -- a median 140 ms over the geometry, 14 000 km at KmPerMs -- became
// distance, and pushed every node away from its peers, into border towns and
// across borders. On a continent where every source has 140 ms of access delay
// and every genesis is the truth, the default settings move no node beyond its
// genesis radius, and publish no node in a country other than its genesis's:
// every ping is an upper bound its genesis already meets.
func TestAccessDelayIsNotDistance(t *testing.T) {
	for _, seed := range []int64{1, 2, 3} {
		settings := DefaultSettings()
		truth, nodes, random := newBoundContinent(seed)
		terms := boundPings(settings, truth, random, 16, 5, func(int) float64 {
			return 140
		})
		result := Solve(nodes, terms, nil, &boundBandContainment{}, settings)

		largestMoveKm := 0.0
		crossings := []string{}
		for i := range nodes {
			node := result.Node(nodes[i].Id)
			moveKm := DistanceKm(node.Position, node.Genesis)
			largestMoveKm = max(largestMoveKm, moveKm)
			if nodes[i].RadiusKm < moveKm {
				t.Errorf("seed %d: %s moved %.1f km, beyond its genesis radius of %.0f km", seed, node.Id, moveKm, nodes[i].RadiusKm)
			}
			if Publishable(node, settings) && boundCountryKey(node.Position) != nodes[i].CountryKey {
				crossings = append(crossings, fmt.Sprintf("%s %s->%s", node.Id, nodes[i].CountryKey, boundCountryKey(node.Position)))
			}
		}
		t.Logf("seed %d: largest move %.3g km; fleet residual %.3g km, at genesis %.3g km; published crossings %v", seed, largestMoveKm, result.ResidualKm, result.GenesisResidualKm, crossings)
		if 0 < len(crossings) {
			t.Fatalf("seed %d: published %d crossings: %v", seed, len(crossings), crossings)
		}
		if t.Failed() {
			t.FailNow()
		}
	}
}

// A source's access delay is no evidence against it: sources with access
// delays from 0 to 300 ms, every genesis the truth, keep full weight and none
// is excluded. Read as distance, the delays were a spread of residuals that
// marked the slowest first-hop links down as unlike the mean.
func TestAccessDelayIsNoEvidenceAgainstASource(t *testing.T) {
	settings := DefaultSettings()
	truth, nodes, random := newBoundContinent(4)
	terms := boundPings(settings, truth, random, 16, 5, func(source int) float64 {
		return 300 * float64(source) / float64(boundNodeCount-1)
	})
	result := Solve(nodes, terms, nil, &boundBandContainment{}, settings)
	if 0 < len(result.Excluded) {
		t.Fatalf("excluded %v", result.Excluded)
	}
	for _, node := range result.Nodes {
		if node.Q != 1 {
			t.Fatalf("%s: q %v (scatter %.3g km z %.3g, bias %.3g km z %.3g)", node.Id, node.Q, node.ScatterKm, node.ScatterZ, node.BiasKm, node.BiasZ)
		}
	}
}

// Each source's access delay comes off its round trips, and never by more
// than its round trips all share: with every genesis the truth, a source with
// d ms of access delay gets an offset no more than d plus the least queueing
// of its pairs, and no less than d less what its and its peers' radii allow
// (r_s + r_t)/k; and every bound is then still at least the true distance.
func TestAccessOffsetIsTheSharedDelay(t *testing.T) {
	settings := DefaultSettings()
	truth, nodes, random := newBoundContinent(5)
	delayMs := func(source int) float64 {
		return 20 + 10*float64(source)
	}
	terms := boundPings(settings, truth, random, 16, 5, delayMs)
	problem := newProblem(nodes, terms, nil, nil, settings)
	for i := range problem.nodes {
		source := -1
		for j := range nodes {
			if nodes[j].Id == problem.nodes[i].Id {
				source = j
			}
		}
		offsetMs := problem.accessOffsetsMs[i]
		leastQueueMs := math.Inf(1)
		widestReachMs := 0.0
		for k := problem.sourceStarts[i]; k < problem.sourceStarts[i+1]; k += 1 {
			term := &problem.terms[k]
			target := int(term.target)
			trueKm := DistanceKm(truth[source], problem.nodes[target].Genesis)
			// the bound, with the offset taken off, is still an upper bound
			if impliedKm := problem.impliedKm(term); impliedKm < trueKm {
				t.Fatalf("%s->%s: bound %.3f km under the true %.3f km", problem.nodes[i].Id, problem.nodes[target].Id, impliedKm, trueKm)
			}
			measuredMs := term.rttMsOrImpliedKm/settings.KmPerMs + settings.OverheadMs + offsetMs
			leastQueueMs = min(leastQueueMs, measuredMs-settings.OverheadMs-trueKm/settings.KmPerMs-delayMs(source))
			widestReachMs = max(widestReachMs, (problem.radiiKm[i]+problem.radiiKm[target])/settings.KmPerMs)
		}
		if !(offsetMs <= delayMs(source)+leastQueueMs+1e-9) || !(delayMs(source)-widestReachMs-1e-9 <= offsetMs) {
			t.Fatalf("%s: offset %.4f ms, delay %.1f ms, least queueing %.4f ms, widest reach %.2f ms", problem.nodes[i].Id, offsetMs, delayMs(source), leastQueueMs, widestReachMs)
		}
	}
}

// The bounds still move a genesis they rule out: one node whose genesis is
// 600 km from its truth, with a country-wide radius and no access delay of
// its own (a host on a data centre network), among sources with 140 ms of
// access delay, is moved back to within the slack its least round trips leave,
// improves its residual and is publishable, and no other node moves beyond its
// radius. Its genesis allows no access delay, so its offset is 0.
func TestBoundMovesAnImpossibleGenesis(t *testing.T) {
	settings := DefaultSettings()
	truth, nodes, random := newBoundContinent(6)
	// the node nearest the middle of the box, so peers surround it
	middle := LatLon{Latitude: (syntheticSouth + syntheticNorth) / 2, Longitude: (syntheticWest + syntheticEast) / 2}
	moved := 0
	for i := range truth {
		if DistanceKm(truth[i], middle) < DistanceKm(truth[moved], middle) {
			moved = i
		}
	}
	nodes[moved].RadiusKm = 1000
	nodes[moved].Genesis = Move(truth[moved], Offset{NorthKm: 360, EastKm: 480})
	terms := boundPings(settings, truth, random, 16, 5, func(source int) float64 {
		if source == moved {
			return 0
		}
		return 140
	})
	result := Solve(nodes, terms, nil, nil, settings)
	node := result.Node(nodes[moved].Id)
	errorKm := DistanceKm(node.Position, truth[moved])
	t.Logf("genesis %.0f km off, derived %.1f km off; offset %.3f ms; residual %.3f km, at genesis %.3f km; fleet %.3f km, at genesis %.3f km", DistanceKm(node.Genesis, truth[moved]), errorKm, node.AccessOffsetMs, node.ResidualKm, node.GenesisResidualKm, result.ResidualKm, result.GenesisResidualKm)
	if node.AccessOffsetMs != 0 {
		t.Fatalf("the misplaced node's offset is %v ms", node.AccessOffsetMs)
	}
	if !(errorKm < 100) {
		t.Fatalf("the misplaced node is %.1f km from its truth", errorKm)
	}
	if !Publishable(node, settings) || !(node.ResidualKm < node.GenesisResidualKm) {
		t.Fatalf("the misplaced node is not published: %+v", node)
	}
	if !(result.ResidualKm < result.GenesisResidualKm) {
		t.Fatalf("fleet residual %.3f km, at genesis %.3f km", result.ResidualKm, result.GenesisResidualKm)
	}
	for i := range nodes {
		if i == moved {
			continue
		}
		other := result.Node(nodes[i].Id)
		if moveKm := DistanceKm(other.Position, other.Genesis); nodes[i].RadiusKm < moveKm {
			t.Fatalf("%s moved %.1f km, beyond its radius of %.0f km", other.Id, moveKm, nodes[i].RadiusKm)
		}
	}
}

// A bound over half the earth's circumference is met by every two points, so
// it says nothing and is dropped, counted apart from the other drops. A
// source's access delay comes off first, so only a round trip that runs long
// past what its source's tightest pair leaves is dropped: here a's and d's
// tightest pairs leave no delay (each measures a peer nearer than its genesis
// distance), and c, whose only terms are dropped, stays at its genesis with no
// pings.
func TestBoundsPastHalfTheEarthAreDropped(t *testing.T) {
	settings := DefaultSettings()
	nodes := []Node{
		{Id: "a", Genesis: onEquator(0), RadiusKm: 25},
		{Id: "b", Genesis: onEquator(1000), RadiusKm: 25},
		{Id: "c", Genesis: onEquator(2000), RadiusKm: 25},
		{Id: "d", Genesis: onEquator(3000), RadiusKm: 25},
	}
	farRttMs := halfCircumferenceKm/settings.KmPerMs + settings.OverheadMs + 1
	terms := []Term{
		{Source: "d", Target: "a", RttMs: rttFor(settings, 2900), Samples: 4},
		{Source: "d", Target: "b", RttMs: farRttMs, Samples: 4},
		{Source: "d", Target: "c", RttMs: farRttMs + 1000, Samples: 4},
		{Source: "a", Target: "b", RttMs: rttFor(settings, 900), Samples: 4},
		{Source: "a", Target: "c", RttMs: farRttMs, Samples: 4},
	}
	result := Solve(nodes, terms, nil, nil, settings)
	if result.DroppedFarTermCount != 3 || result.DroppedTermCount != 3 || result.TermCount != 2 {
		t.Fatalf("terms %d, dropped %d, of which far %d", result.TermCount, result.DroppedTermCount, result.DroppedFarTermCount)
	}
	for _, id := range []string{"a", "d"} {
		if node := result.Node(id); node.AccessOffsetMs != 0 {
			t.Fatalf("%s: offset %v ms", id, node.AccessOffsetMs)
		}
	}
	c := result.Node("c")
	if c.Correction != (Offset{}) || c.PingCount != 0 || c.PeerCount != 0 || Publishable(c, settings) {
		t.Fatalf("c: %+v", c)
	}
	if d := result.Node("d"); d.PeerCount != 1 {
		t.Fatalf("d: %+v", d)
	}
}

// The minimum a pair aggregates to is the least of all its samples, however
// many it saw: a reservoir of PairSampleReservoir samples would forget the
// least as soon as it replaced it.
func TestAggregatorMinimumIsExact(t *testing.T) {
	settings := DefaultSettings()
	settings.EdgeAggregate = EdgeAggregateMin
	aggregator := NewAggregator(settings)
	random := mathrand.New(mathrand.NewPCG(9, 0))
	const pairCount = 50
	const seenCount = 1000
	for p := 0; p < pairCount; p += 1 {
		source := fmt.Sprintf("source-%02d", p)
		// the least sample first, which a reservoir keeps with chance
		// PairSampleReservoir/seenCount
		aggregator.Add(source, "target", 10)
		for j := 1; j < seenCount; j += 1 {
			aggregator.Add(source, "target", 11+100*random.Float64())
		}
	}
	for _, term := range aggregator.Terms() {
		if term.RttMs != 10 || term.Samples != seenCount {
			t.Fatalf("%s->%s: rtt %v from %d samples, want 10 from %d", term.Source, term.Target, term.RttMs, term.Samples, seenCount)
		}
	}
}

// Under the upper-bound loss a node's uncertainty is the room its bounds
// leave it (boundRegionExtentKm), not the information of the bounds it
// breaks: a node at its genesis between four peers 500 km away, each bound
// 5 km long of its distance, has a few km of room; with only the eastern peer,
// it can be anywhere its genesis radius allows to the east, since a bound
// never says how near a node is.
func TestBoundUncertaintyIsTheRoomTheBoundsLeave(t *testing.T) {
	settings := DefaultSettings()
	settings.LambdaRegion = 0
	settings.LambdaCountry = 0
	const radiusKm = 1000.0
	const peerKm = 500.0
	const slackKm = 5.0
	peers := map[string]Offset{
		"north": {NorthKm: peerKm},
		"east":  {EastKm: peerKm},
		"south": {NorthKm: -peerKm},
		"west":  {EastKm: -peerKm},
	}
	solveWith := func(names ...string) *NodeResult {
		nodes := []Node{{Id: "node", Genesis: onEquator(0), RadiusKm: radiusKm}}
		terms := []Term{}
		for _, name := range names {
			nodes = append(nodes, Node{Id: name, Genesis: Move(onEquator(0), peers[name]), RadiusKm: 0})
			terms = append(terms, Term{Source: "node", Target: name, RttMs: rttFor(settings, peerKm+slackKm), Samples: 4})
		}
		node := Solve(nodes, terms, nil, nil, settings).Node("node")
		if node.Correction != (Offset{}) || node.AccessOffsetMs != 0 {
			t.Fatalf("%v: the node moved %+v, offset %v ms", names, node.Correction, node.AccessOffsetMs)
		}
		return node
	}
	surrounded := solveWith("north", "east", "south", "west")
	// along a diagonal the room is √2·s where (500 + s/√2)² + (s/√2)² = 505²,
	// about 7.0 km; along an axis, 5 km
	if !(slackKm <= surrounded.UncertaintyKm && surrounded.UncertaintyKm < 7.5) {
		t.Fatalf("surrounded: uncertainty %.3f km", surrounded.UncertaintyKm)
	}
	east := solveWith("east")
	if math.Abs(east.UncertaintyKm-radiusKm) > 1e-6 {
		t.Fatalf("east only: uncertainty %.3f km, want the genesis radius %.0f km", east.UncertaintyKm, radiusKm)
	}
	t.Logf("surrounded %.3f km; east only %.3f km", surrounded.UncertaintyKm, east.UncertaintyKm)
}
