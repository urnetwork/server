// The solver's settings: every number of connect/GEOMAP.md §5, with the
// defaults the acceptance tests of §5.6 hold to, and the genesis radii the
// derive job builds its nodes with.

package solve

// How one source's samples toward one target become the round trip of their
// term (§5.1).
type EdgeAggregate int

const (
	// The median of the samples: unbiased under symmetric noise, and it still
	// shrugs off the odd queued sample. The aggregate of the symmetric model
	// (D17), which the acceptance tests of §5.6 run with zero-mean noise.
	EdgeAggregateMedian EdgeAggregate = 0
	// The minimum, the classic propagation floor: queueing only ever adds
	// delay, so the least sample is nearest the wire, and it is the tightest
	// upper bound on the distance a pair's samples give. The default since
	// the 2026-12-21 recalibration (GEOMAP §5.1): the fleet's round trips are
	// queue- and access-dominated (a median excess of about 140 ms over the
	// geometry), not symmetric about it. It is biased low under symmetric
	// noise, which the acceptance tests of §5.6 measure.
	EdgeAggregateMin EdgeAggregate = 1
)

// The most precise level a genesis location was placed at.
type GenesisLevel int

const (
	GenesisLevelCountry GenesisLevel = 1
	GenesisLevelRegion  GenesisLevel = 2
	GenesisLevelCity    GenesisLevel = 3
)

// Every number of connect/GEOMAP.md §5. The derive job calibrates KmPerMs,
// OverheadMs and the two containment weights in one pass (§5.4); the rest are
// the defaults the acceptance tests of §5.6 hold to.
type Settings struct {
	// Implied distance d̂ = KmPerMs · max(0, rtt − OverheadMs − a_s) (§5.1),
	// with a_s the source's access delay (NodeResult.AccessOffsetMs). 100 km
	// per ms of round trip is about two thirds of c one way, the speed of
	// light in fibre, where c in vacuum would overstate what a path can do;
	// a fibre path can only be longer than the great circle, so d̂ is an upper
	// bound on the distance. A term whose d̂ is over half the earth's
	// circumference bounds nothing -- every two points are nearer -- and is
	// dropped (Result.DroppedFarTermCount).
	KmPerMs float64
	// fixed handling time inside every round trip
	OverheadMs    float64
	EdgeAggregate EdgeAggregate

	// Genesis accuracy radii (§5.1) for the genesis sources that carry none of
	// their own: a fresh egress probe, whose location is either city confident
	// or not, and a lookup row written before the radius was recorded, by the
	// level it was placed at.
	ProbedCityRadiusKm  float64
	ProbedOtherRadiusKm float64
	CityRadiusKm        float64
	RegionRadiusKm      float64
	CountryRadiusKm     float64

	// The objective (§5.2). The genesis weight is 1/max(r, GenesisMinRadiusKm)²
	// and a ping's is q·n/max(d̂, DistanceFloorKm)²: a squared relative error,
	// with the floor keeping a very short path from outweighing everything.
	GenesisMinRadiusKm float64
	DistanceFloorKm    float64
	// weights of the squared region and country hinges, per km²
	LambdaRegion  float64
	LambdaCountry float64
	// Huber loss on the ping terms (D9): beyond a relative residual
	// |d − d̂|/max(d̂, DistanceFloorKm) of HuberRelative a ping costs linearly,
	// so one wildly inflated ping cannot drag a node.
	Huber         bool
	HuberRelative float64
	// Asymmetric ping terms (D9): a round trip can overstate a distance
	// (detours, queues, the access delay a_s does not cover) but not
	// understate it, so a ping whose round trip is longer than the geometry
	// needs (d < d̂) weighs AsymmetricSlackWeight of one that is shorter than
	// the geometry allows. On since the 2026-12-21 recalibration with a slack
	// weight of 0: each ping is an upper bound on its pair's distance, the
	// objective is zero wherever every bound holds, and a node moves only as
	// far as its genesis breaks a bound. Every residual the solve reports and
	// scores is the residual this loss sees (the slack side scaled by
	// √AsymmetricSlackWeight), so a ping that only overstates is no error.
	Asymmetric            bool
	AsymmetricSlackWeight float64

	// The solver (§5.3): block Gauss–Newton with Levenberg–Marquardt damping.
	// MaxIterations caps the sweeps of one solve, and a solve stops early once
	// no node's step is as long as MinStepKm, or once the objective has fallen
	// by no more than StagnationRelativeImprovement of itself over the last
	// StagnationSweeps sweeps: past that the sweeps are only sliding weakly
	// determined nodes along directions the objective hardly sees, which the
	// publish gate's PublishMaxLastStepKm then refuses. StagnationSweeps 0
	// turns the stagnation stop off.
	MaxIterations                 int
	MinStepKm                     float64
	StagnationSweeps              int
	StagnationRelativeImprovement float64
	// Each node's damping μ starts at InitialDamping, multiplies by
	// DampingDecrease after a step that lowers the objective and by
	// DampingIncrease after one that does not.
	InitialDamping  float64
	DampingIncrease float64
	DampingDecrease float64
	// the step of the central differences that give each residual's partial
	// derivatives with respect to a node's north and east offsets
	DerivativeStepKm float64
	// The goroutines a solve runs on; 0 is as many as the Go scheduler runs at
	// once. ParallelChunk is the nodes (or terms) one of them takes at a time.
	// The chunks, not the workers, fix the order every partial sum is combined
	// in, so a solve gives the same answer bit for bit on any number of
	// workers; a different chunk size is a different order, and may differ in
	// the last bits.
	Workers       int
	ParallelChunk int

	// The samples of one ordered pair the aggregator keeps for its median: the
	// first this many, then a uniform sample of them all (reservoir sampling),
	// so its memory is bounded by the pairs, not the pings.
	PairSampleReservoir int

	// Publishing (§5.4, D11): a correction is published only with at least
	// MinDerivePings co-signed pings to at least MinDerivePeers distinct peers,
	// and only for a node that moved no more than PublishMaxLastStepKm in the
	// solve's last sweep -- one still moving when the solve stopped has not
	// arrived anywhere yet. Two peers fix a position only up to the line
	// through them, where either of two mirror points explains the pings
	// equally; a third peer off that line breaks the tie. The derive job and
	// the monitor's thin-evidence share read the peer gate from here.
	MinDerivePings       int
	MinDerivePeers       int
	PublishMaxLastStepKm float64
	// A node whose genesis placed it only in a region or a country is
	// published at a city only when its post-solve uncertainty
	// (NodeResult.UncertaintyKm) is under this many km, a city's width: a
	// city is a claim the lookup could not make, and a correction that the
	// pings fix no better than a region or a country would list the node in
	// whatever city its point happened to land nearest. Otherwise the node
	// keeps its genesis region or country. Non-positive publishes no city for
	// such a node. Read by the derive job.
	PublishCoarseMaxUncertaintyKm float64

	// Source reputation (§5.5): ReputationRounds solves, each weighted by the
	// scores of the one before. A source's weight is
	// clamp(1/(1 + z_max²), MinQ, 1). Scatter, bias and refusal as pinger can
	// exclude; coverage only lowers weight. Refusal as target is diagnostic
	// only and contributes neither to weight nor to exclusion.
	ReputationRounds int
	MinQ             float64
	ExcludeZ         float64
	// The least population spread each z-score divides by. A population
	// tighter than this has no spread worth standardizing: without a floor,
	// one refusal among sources that were never refused, or rounding among
	// residuals that are all zero, would be many sigma out.
	ScatterFloorKm float64
	BiasFloorKm    float64
	CoverageFloor  float64
	RefusalFloor   float64
}

// The settings of connect/GEOMAP.md §5.
func DefaultSettings() *Settings {
	return &Settings{
		KmPerMs:    100,
		OverheadMs: 2,
		// the propagation floor of each pair, the tightest bound its samples
		// give (2026-12-21)
		EdgeAggregate: EdgeAggregateMin,

		ProbedCityRadiusKm:  25,
		ProbedOtherRadiusKm: 100,
		CityRadiusKm:        25,
		RegionRadiusKm:      100,
		CountryRadiusKm:     500,

		GenesisMinRadiusKm: 5,
		DistanceFloorKm:    20,
		// 10 km over a region line costs 1, what any node pays for moving
		// one accuracy radius from its genesis; the same 1 buys only 2 km
		// over a country line, because GeoLite2's country is far more
		// reliable than its city
		LambdaRegion:  1.0 / (10 * 10),
		LambdaCountry: 1.0 / (2 * 2),
		Huber:         false,
		HuberRelative: 0.5,
		// A ping is an upper bound on its pair's distance (2026-12-21): with
		// the symmetric square, a source's access delay -- a median 140 ms,
		// 14 000 km at KmPerMs -- read as distance and pushed every node
		// outward, a fleet residual of 35 000-54 000 km
		Asymmetric:            true,
		AsymmetricSlackWeight: 0,

		MaxIterations: 100,
		MinStepKm:     0.01,
		// Measured on generated fleets of 10k and 100k nodes: over 20 sweeps a
		// fall of 0.1% stops a run at about half the sweeps the cap allows,
		// with the RMS error unchanged to 0.01% and 2% of the nodes refused
		// as still moving, whom the next run's warm start carries on.
		StagnationSweeps:              20,
		StagnationRelativeImprovement: 1e-3,
		InitialDamping:                1e-3,
		DampingIncrease:               10,
		DampingDecrease:               0.1,
		DerivativeStepKm:              1e-3,
		Workers:                       0,
		ParallelChunk:                 4096,

		PairSampleReservoir: 16,

		MinDerivePings: 3,
		// three, not two (GEOMAP D11, 2026-09-24): at two a node can settle
		// on the mirror of where it is
		MinDerivePeers:       3,
		PublishMaxLastStepKm: 0.01,
		// the radius a city-level lookup is anchored with when it carries none
		// (CityRadiusKm)
		PublishCoarseMaxUncertaintyKm: 25,

		ReputationRounds: 3,
		MinQ:             0.05,
		ExcludeZ:         4,
		ScatterFloorKm:   10,
		BiasFloorKm:      10,
		CoverageFloor:    0.05,
		RefusalFloor:     0.05,
	}
}

// The accuracy radius of a looked-up genesis: the radius GeoLite2 gave with
// the location when its row recorded one (accuracyKm), else the radius for the
// level the location was placed at, for rows written before the radius was
// recorded. accuracyKm is 0 when the row has none.
func (self *Settings) GenesisRadiusKm(accuracyKm float64, level GenesisLevel) float64 {
	// NaN fails the comparison and falls back with a missing radius
	if 0 < accuracyKm {
		return accuracyKm
	}
	switch level {
	case GenesisLevelCity:
		return self.CityRadiusKm
	case GenesisLevelRegion:
		return self.RegionRadiusKm
	default:
		return self.CountryRadiusKm
	}
}

// The accuracy radius of a genesis from a fresh egress probe, which carries no
// radius of its own.
func (self *Settings) ProbedGenesisRadiusKm(cityConfident bool) float64 {
	if cityConfident {
		return self.ProbedCityRadiusKm
	}
	return self.ProbedOtherRadiusKm
}
