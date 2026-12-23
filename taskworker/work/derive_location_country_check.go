package work

import (
	"cmp"
	"iter"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/geo"
	"github.com/urnetwork/server/geo/solve"
	"github.com/urnetwork/server/model"
)

// The country check: whether a provider's pings agree with the country it is
// listed in, by one rule for every provider (owner 2026-12-23). This version
// only counts. It moves no provider, drops none and changes no listing.
//
// A round trip is the way to the extender and back plus what the provider's
// own line adds: a slow access line, or the way to the exit of a tunnel its
// traffic leaves through. That addition is common to all of its pings, so a
// single round trip cannot contradict a country by being long, and the
// light-speed check (derive_location_light_bound.go) sees nothing behind a
// long tunnel. The differences between a provider's round trips do not hold
// it. For a place y the check takes the largest common delay the round trips
// allow, a(y) = min_i (rtt_i - d_i/c) at the speed of fiber c, and calls what
// is left of a ping its detour, rtt_i - a(y) - d_i/c. Where a provider really
// stands, the extenders beside it need little detour.
//
// The verdicts:
//   - not measured: too few proven extenders near the listed country. The
//     provider stays as it is.
//   - agrees: some place of the listed country explains the pings.
//   - disagrees: every place of the listed country needs a detour of at least
//     MinDetourMs to most of the extenders near it while a place elsewhere
//     needs at most MaxOtherDetourMs, or two extenders of two networks rule
//     out every place of it by the speed of fiber. The verdict is moved, with
//     the country, when the quickest extenders agree on one country and it
//     explains the pings, else dropped: the listed country is wrong and no
//     other is certain.
//
// Neighboring countries explain each other's pings, so a provider listed next
// door agrees.
//
// Extenders are listed by the same address lookups as providers and are wrong
// as often, so an extender judges only once it is proven: enough nodes of
// other networks reach it in about the time their places and its place give,
// and they are of more networks than those that reach it faster than fiber
// could. Networks count there and not nodes, or a large fleet listed in the
// wrong country would disprove the very extenders that show it.
//
// A verdict counts as confirmed once two runs in a row, a period of the job
// apart, found the same (owner 2026-12-23). A run in which many providers
// newly disagree is held: it confirms nothing (continueCountryVerdicts).
//
// A provider that delays its answers to chosen extenders can imitate another
// place. It cannot answer faster than its distance allows.

// The settings of the country check.
type DeriveCountryCheckSettings struct {
	// The distance fiber covers per ms of round trip, there and back.
	FiberKmPerMs float64
	// How far an extender may be from a place, or from a node that proves it,
	// and still be near. Paths longer than this take detours of their own.
	NearKm float64
	// Extenders closer to each other than this count as one place, by the
	// quickest of them.
	IndependentKm float64
	// The extender places near a country, and the networks of all of a
	// provider's extenders, a verdict takes.
	MinExtenders int
	MinNetworks  int
	// The widest genesis radius an extender judges with.
	MaxExtenderRadiusKm float64
	// How much farther than fiber reaches in a round trip a place must be to
	// be ruled out, past both ends' genesis radii.
	TooFastSlackKm float64

	// The median detour from which the listed country does not explain the
	// pings, and up to which another place does. Between them the pings say
	// nothing: at 40 ms the check was wrong for some providers whose country
	// is known, at 60 ms for none.
	MinDetourMs      float64
	MaxOtherDetourMs float64
	// How much sooner than any extender of another country the quickest
	// answers when a provider is moved.
	MinLeadMs float64

	// What proves an extender: at least ProofMinNodes nodes near it, of
	// ProofMinNetworks networks other than its own, reach it within
	// ProofMaxDetourMs of fiber's time, and fewer networks reach it faster
	// than fiber could. From far away the same allowance would prove an
	// extender on another continent.
	ProofMinNodes    int
	ProofMinNetworks int
	ProofMaxDetourMs float64

	// The places tried are one city per country and grid cell of this many
	// degrees.
	CellDegrees float64

	// A verdict is confirmed once it stood in ConfirmRuns runs in a row, the
	// first at least ConfirmTimeout ago: just under the job's 8 h, so that a
	// run repeated by hand soon after the last confirms nothing. Two runs in
	// a row still share 16 of their 24 h of pings. Runs more than MaxRunGap
	// apart are not in a row.
	ConfirmRuns    int
	ConfirmTimeout time.Duration
	MaxRunGap      time.Duration
	// A run is held when more providers newly disagree than HoldMinNew and
	// than HoldShare of those it measured.
	HoldMinNew int
	HoldShare  float64

	// The (listed, measured) pairs a run names, the rest added into
	// other/other.
	MaxLabelPairs int
	// The providers judged at once. Non-positive uses every core.
	Workers int
}

func DefaultDeriveCountryCheckSettings() *DeriveCountryCheckSettings {
	return &DeriveCountryCheckSettings{
		FiberKmPerMs:        100,
		NearKm:              2500,
		IndependentKm:       50,
		MinExtenders:        3,
		MinNetworks:         2,
		MaxExtenderRadiusKm: 100,
		TooFastSlackKm:      300,
		MinDetourMs:         60,
		MaxOtherDetourMs:    20,
		MinLeadMs:           5,
		ProofMinNodes:       3,
		ProofMinNetworks:    2,
		ProofMaxDetourMs:    40,
		CellDegrees:         0.5,
		ConfirmRuns:         2,
		ConfirmTimeout:      7 * time.Hour,
		MaxRunGap:           13 * time.Hour,
		HoldMinNew:          20,
		HoldShare:           0.01,
		MaxLabelPairs:       20,
		Workers:             0,
	}
}

// A place a provider could stand at.
type deriveCountryCell struct {
	countryCode string
	position    solve.LatLon
}

// The places the check tries: the first city of each country in each grid
// cell, in the order given.
func deriveCountryCells(places iter.Seq[*geo.Place], cellDegrees float64) []deriveCountryCell {
	type cellKey struct {
		countryCode string
		row         int
		column      int
	}
	cells := []deriveCountryCell{}
	seenCells := map[cellKey]bool{}
	for place := range places {
		key := cellKey{
			countryCode: place.CountryCode,
			row:         int(math.Floor(place.Latitude / cellDegrees)),
			column:      int(math.Floor(place.Longitude / cellDegrees)),
		}
		if seenCells[key] {
			continue
		}
		seenCells[key] = true
		cells = append(cells, deriveCountryCell{
			countryCode: place.CountryCode,
			position:    solve.LatLon{Latitude: place.Latitude, Longitude: place.Longitude},
		})
	}
	return cells
}

// A provider whose pings disagree with the country it is listed in.
type deriveCountryDisagreement struct {
	nodeId string
	// lower case
	listedCountryCode string
	// the country its pings place it in, or "" when they only rule out the
	// listed one
	measuredCountryCode string
}

// What one check found.
type deriveCountryCheck struct {
	// the providers with a listed country and a ping, those of them with a
	// verdict, and those whose listed country explains their pings
	tested   int
	measured int
	agreed   int
	// the extenders with a genesis that were pinged, and those proven
	extenders       int
	provenExtenders int
	// ordered by node id
	disagreements []*deriveCountryDisagreement
}

// One proven extender as a provider's ping reaches it.
type deriveCountryAnchor struct {
	nodeId      string
	networkId   server.Id
	countryCode string
	position    solve.LatLon
	radiusKm    float64
	rttMs       float64
}

// Checks every provider's listed country against its pings (see above). Pure:
// the result does not depend on the order of the terms.
func checkCountries(
	terms []solve.Term,
	nodeKeys map[string]deriveNodeKey,
	geneses map[string]*deriveGenesis,
	networkIds map[string]server.Id,
	cells []deriveCountryCell,
	settings *DeriveCountryCheckSettings,
) *deriveCountryCheck {
	countryCells := map[string][]deriveCountryCell{}
	for _, cell := range cells {
		countryCells[cell.countryCode] = append(countryCells[cell.countryCode], cell)
	}
	extenders, proven := proveExtenders(terms, nodeKeys, geneses, networkIds, countryCells, settings)
	check := &deriveCountryCheck{
		extenders:       extenders,
		provenExtenders: len(proven),
	}

	providerAnchors := map[string][]deriveCountryAnchor{}
	listedCountryCodes := map[string]string{}
	for _, term := range terms {
		providerGenesis, ok := geneses[term.Source]
		if !ok || nodeKeys[term.Source].nodeKind != model.DerivedLocationNodeKindProvider {
			continue
		}
		listedCountryCode, _, ok := providerGenesis.listingCountryCode(model.DerivedLocationNodeKindProvider)
		if !ok || listedCountryCode == "" {
			continue
		}
		listedCountryCodes[term.Source] = listedCountryCode
		// one of the provider's own network judges too: others proved its
		// place, and MinNetworks takes another network's beside it
		if !proven[term.Target] {
			continue
		}
		extenderGenesis := geneses[term.Target]
		providerAnchors[term.Source] = append(providerAnchors[term.Source], deriveCountryAnchor{
			nodeId:      term.Target,
			networkId:   networkIds[term.Target],
			countryCode: extenderGenesis.countryCode,
			position:    extenderGenesis.position,
			radiusKm:    extenderGenesis.radiusKm,
			rttMs:       term.RttMs,
		})
	}
	check.tested = len(listedCountryCodes)

	providerNodeIds := make([]string, 0, len(providerAnchors))
	for nodeId := range providerAnchors {
		providerNodeIds = append(providerNodeIds, nodeId)
	}
	slices.Sort(providerNodeIds)

	// each provider is judged alone, its result kept at its own index
	type providerVerdict struct {
		measured     bool
		disagreement *deriveCountryDisagreement
	}
	verdicts := make([]providerVerdict, len(providerNodeIds))
	workers := settings.Workers
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	var nextIndex atomic.Int64
	var wait sync.WaitGroup
	for range min(workers, len(providerNodeIds)) {
		wait.Go(func() {
			for {
				i := int(nextIndex.Add(1)) - 1
				if len(providerNodeIds) <= i {
					return
				}
				nodeId := providerNodeIds[i]
				measured, disagreement := judgeCountry(
					independentAnchors(providerAnchors[nodeId], settings),
					listedCountryCodes[nodeId],
					countryCells,
					cells,
					settings,
				)
				if disagreement != nil {
					disagreement.nodeId = nodeId
				}
				verdicts[i] = providerVerdict{measured: measured, disagreement: disagreement}
			}
		})
	}
	wait.Wait()

	for _, verdict := range verdicts {
		if !verdict.measured {
			continue
		}
		check.measured += 1
		if verdict.disagreement == nil {
			check.agreed += 1
			continue
		}
		check.disagreements = append(check.disagreements, verdict.disagreement)
	}
	return check
}

// The extenders whose place others prove, and how many were tried. Every ping
// that reaches an extender counts, a provider's and another extender's, and
// both ends of a ping between extenders. The way from an extender starts at
// its own place, from a provider at the closest city of the country it is
// listed in, which is all its listing claims. A node of the extender's own
// network proves nothing.
func proveExtenders(
	terms []solve.Term,
	nodeKeys map[string]deriveNodeKey,
	geneses map[string]*deriveGenesis,
	networkIds map[string]server.Id,
	countryCells map[string][]deriveCountryCell,
	settings *DeriveCountryCheckSettings,
) (extenders int, proven map[string]bool) {
	type extenderCountry struct {
		extenderNodeId string
		countryCode    string
	}
	// many providers of a country ping the same extender
	extenderCountryDistancesKm := map[extenderCountry]float64{}
	countryDistanceKm := func(extenderNodeId string, countryCode string) float64 {
		key := extenderCountry{extenderNodeId: extenderNodeId, countryCode: countryCode}
		distanceKm, ok := extenderCountryDistancesKm[key]
		if !ok {
			distanceKm = math.Inf(1)
			for _, cell := range countryCells[countryCode] {
				distanceKm = min(distanceKm, solve.DistanceKm(geneses[extenderNodeId].position, cell.position))
			}
			extenderCountryDistancesKm[key] = distanceKm
		}
		return distanceKm
	}
	type evidence struct {
		// by distinct node, so a pair measured from both ends counts once
		proofNodeIds      map[string]bool
		proofNetworkIds   map[server.Id]bool
		tooFastNetworkIds map[server.Id]bool
	}
	extenderEvidence := map[string]*evidence{}
	add := func(extenderNodeId string, witnessNodeId string, rttMs float64) {
		if nodeKeys[extenderNodeId].nodeKind != model.DerivedLocationNodeKindExtender {
			return
		}
		extenderGenesis, ok := geneses[extenderNodeId]
		if !ok || settings.MaxExtenderRadiusKm < extenderGenesis.radiusKm {
			return
		}
		witnessGenesis, ok := geneses[witnessNodeId]
		if !ok {
			return
		}
		extenderNetworkId, extenderOk := networkIds[extenderNodeId]
		witnessNetworkId, witnessOk := networkIds[witnessNodeId]
		if !extenderOk || !witnessOk || extenderNetworkId == witnessNetworkId {
			return
		}
		// how far apart the two are listed, at least
		distanceKm := 0.0
		if witnessNodeKind := nodeKeys[witnessNodeId].nodeKind; witnessNodeKind == model.DerivedLocationNodeKindExtender {
			if settings.MaxExtenderRadiusKm < witnessGenesis.radiusKm {
				return
			}
			distanceKm = solve.DistanceKm(extenderGenesis.position, witnessGenesis.position) - witnessGenesis.radiusKm
		} else {
			listedCountryCode, _, ok := witnessGenesis.listingCountryCode(witnessNodeKind)
			if !ok || len(countryCells[listedCountryCode]) == 0 {
				return
			}
			distanceKm = countryDistanceKm(extenderNodeId, listedCountryCode)
		}
		distanceKm = max(0, distanceKm-extenderGenesis.radiusKm)
		e, ok := extenderEvidence[extenderNodeId]
		if !ok {
			e = &evidence{
				proofNodeIds:      map[string]bool{},
				proofNetworkIds:   map[server.Id]bool{},
				tooFastNetworkIds: map[server.Id]bool{},
			}
			extenderEvidence[extenderNodeId] = e
		}
		if settings.FiberKmPerMs*rttMs+settings.TooFastSlackKm < distanceKm {
			e.tooFastNetworkIds[witnessNetworkId] = true
			return
		}
		if distanceKm <= settings.NearKm && rttMs-distanceKm/settings.FiberKmPerMs <= settings.ProofMaxDetourMs {
			e.proofNodeIds[witnessNodeId] = true
			e.proofNetworkIds[witnessNetworkId] = true
		}
	}
	for _, term := range terms {
		add(term.Target, term.Source, term.RttMs)
		add(term.Source, term.Target, term.RttMs)
	}
	proven = map[string]bool{}
	for extenderNodeId, e := range extenderEvidence {
		if settings.ProofMinNodes <= len(e.proofNodeIds) &&
			settings.ProofMinNetworks <= len(e.proofNetworkIds) &&
			len(e.tooFastNetworkIds) < len(e.proofNetworkIds) {
			proven[extenderNodeId] = true
		}
	}
	return len(extenderEvidence), proven
}

// The anchors that count as places of their own, quickest first: of those
// within IndependentKm of each other only the quickest.
func independentAnchors(anchors []deriveCountryAnchor, settings *DeriveCountryCheckSettings) []deriveCountryAnchor {
	slices.SortFunc(anchors, func(a deriveCountryAnchor, b deriveCountryAnchor) int {
		if c := cmp.Compare(a.rttMs, b.rttMs); c != 0 {
			return c
		}
		return cmp.Compare(a.nodeId, b.nodeId)
	})
	independent := []deriveCountryAnchor{}
	for _, anchor := range anchors {
		if !slices.ContainsFunc(independent, func(other deriveCountryAnchor) bool {
			return solve.DistanceKm(anchor.position, other.position) < settings.IndependentKm
		}) {
			independent = append(independent, anchor)
		}
	}
	return independent
}

// One provider's verdict from its independent anchors, quickest first: not
// measured, or measured and either agreeing (nil) or not.
func judgeCountry(
	anchors []deriveCountryAnchor,
	listedCountryCode string,
	countryCells map[string][]deriveCountryCell,
	cells []deriveCountryCell,
	settings *DeriveCountryCheckSettings,
) (measured bool, disagreement *deriveCountryDisagreement) {
	networkCount := func(anchors []deriveCountryAnchor) int {
		anchorNetworkIds := map[server.Id]bool{}
		for _, anchor := range anchors {
			anchorNetworkIds[anchor.networkId] = true
		}
		return len(anchorNetworkIds)
	}
	listedCells := countryCells[listedCountryCode]
	if len(listedCells) == 0 || len(anchors) < settings.MinExtenders || networkCount(anchors) < settings.MinNetworks {
		return false, nil
	}

	distancesKm := make([]float64, len(anchors))
	detoursMs := make([]float64, 0, len(anchors))
	// The median detour a place needs to the anchors near it, infinite when a
	// ping is too fast for the place; false with too few anchors near.
	placeDetourMs := func(position solve.LatLon) (float64, bool) {
		commonMs := math.Inf(1)
		for i, anchor := range anchors {
			distancesKm[i] = solve.DistanceKm(anchor.position, position)
			commonMs = min(commonMs, anchor.rttMs-distancesKm[i]/settings.FiberKmPerMs)
		}
		detoursMs = detoursMs[:0]
		for i, anchor := range anchors {
			if distancesKm[i] <= settings.NearKm {
				detoursMs = append(detoursMs, anchor.rttMs-commonMs-distancesKm[i]/settings.FiberKmPerMs)
			}
		}
		if len(detoursMs) < settings.MinExtenders {
			return 0, false
		}
		if commonMs < -settings.TooFastSlackKm/settings.FiberKmPerMs {
			return math.Inf(1), true
		}
		slices.Sort(detoursMs)
		return detoursMs[len(detoursMs)/2], true
	}
	// Whether two anchors of two networks answered faster than fiber could
	// from a place.
	tooFast := func(position solve.LatLon) bool {
		tooFastAnchors := []deriveCountryAnchor{}
		for _, anchor := range anchors {
			reachKm := settings.FiberKmPerMs*anchor.rttMs + anchor.radiusKm + settings.TooFastSlackKm
			if reachKm < solve.DistanceKm(anchor.position, position) {
				tooFastAnchors = append(tooFastAnchors, anchor)
			}
		}
		return settings.MinNetworks <= len(tooFastAnchors) && settings.MinNetworks <= networkCount(tooFastAnchors)
	}

	ruledOut := !slices.ContainsFunc(listedCells, func(cell deriveCountryCell) bool {
		return !tooFast(cell.position)
	})
	if !ruledOut {
		for _, cell := range listedCells {
			detourMs, ok := placeDetourMs(cell.position)
			if !ok {
				continue
			}
			measured = true
			if detourMs < settings.MinDetourMs {
				return true, nil
			}
		}
		if !measured {
			return false, nil
		}
	}

	// Only now, for the few whose listed country fails, every other place.
	explainingCountryCodes := map[string]bool{}
	for _, cell := range cells {
		if cell.countryCode == listedCountryCode || explainingCountryCodes[cell.countryCode] {
			continue
		}
		if detourMs, ok := placeDetourMs(cell.position); ok && detourMs <= settings.MaxOtherDetourMs {
			explainingCountryCodes[cell.countryCode] = true
		}
	}
	if !ruledOut && len(explainingCountryCodes) == 0 {
		// no place explains the pings, so they say nothing about this one
		return true, nil
	}

	disagreement = &deriveCountryDisagreement{listedCountryCode: listedCountryCode}
	quickest := anchors[:settings.MinExtenders]
	quickestCountryCode := quickest[0].countryCode
	if quickestCountryCode == "" || quickestCountryCode == listedCountryCode || !explainingCountryCodes[quickestCountryCode] || networkCount(quickest) < settings.MinNetworks {
		return true, disagreement
	}
	for _, anchor := range anchors {
		if anchor.countryCode != quickestCountryCode {
			if anchor.rttMs-quickest[0].rttMs < settings.MinLeadMs {
				return true, disagreement
			}
			break
		}
	}
	if slices.ContainsFunc(quickest, func(anchor deriveCountryAnchor) bool {
		return anchor.countryCode != quickestCountryCode
	}) {
		return true, disagreement
	}
	disagreement.measuredCountryCode = quickestCountryCode
	return true, disagreement
}

// Carries the verdicts over from the last run. A provider that disagreed in
// the last run with the same listed and measured country keeps its first time
// and counts one more run; any other starts over, and so does every provider
// after a gap of more than MaxRunGap. A held run confirms nothing new and
// keeps what was confirmed. Pure.
func continueCountryVerdicts(
	check *deriveCountryCheck,
	previousRunTime time.Time,
	previousVerdicts []*model.DeriveCountryVerdict,
	runTime time.Time,
	settings *DeriveCountryCheckSettings,
) (verdicts []*model.DeriveCountryVerdict, held bool) {
	clientIdPreviousVerdicts := map[server.Id]*model.DeriveCountryVerdict{}
	if runTime.Sub(previousRunTime) <= settings.MaxRunGap {
		for _, verdict := range previousVerdicts {
			clientIdPreviousVerdicts[verdict.ClientId] = verdict
		}
	}
	newCount := 0
	verdicts = []*model.DeriveCountryVerdict{}
	for _, disagreement := range check.disagreements {
		key, ok := deriveNodeKeyOf(disagreement.nodeId)
		if !ok {
			continue
		}
		verdict := &model.DeriveCountryVerdict{
			ClientId:  key.id,
			Listed:    disagreement.listedCountryCode,
			Measured:  disagreement.measuredCountryCode,
			FirstTime: runTime.UTC(),
			Runs:      1,
		}
		previous, ok := clientIdPreviousVerdicts[key.id]
		if !ok {
			newCount += 1
		} else if previous.Listed == verdict.Listed && previous.Measured == verdict.Measured {
			verdict.FirstTime = previous.FirstTime
			verdict.Runs = previous.Runs + 1
			verdict.Confirmed = previous.Confirmed
		}
		verdicts = append(verdicts, verdict)
	}
	held = settings.HoldMinNew < newCount && settings.HoldShare*float64(check.measured) < float64(newCount)
	if held {
		return verdicts, true
	}
	for _, verdict := range verdicts {
		if settings.ConfirmRuns <= verdict.Runs && settings.ConfirmTimeout <= runTime.Sub(verdict.FirstTime) {
			verdict.Confirmed = true
		}
	}
	return verdicts, false
}

// The disagreements by listed and measured country, most first, at most
// maxPairs pairs and the rest as other/other. Pure.
func countCountryVerdicts(verdicts []*model.DeriveCountryVerdict, maxPairs int) []model.DeriveCountryCount {
	countKeys := map[[2]string]int{}
	for _, verdict := range verdicts {
		measured := verdict.Measured
		if measured == "" {
			measured = model.DeriveCountryNoneLabel
		}
		countKeys[[2]string{verdict.Listed, measured}] += 1
	}
	counts := []model.DeriveCountryCount{}
	for key, count := range countKeys {
		counts = append(counts, model.DeriveCountryCount{Listed: key[0], Measured: key[1], Count: count})
	}
	slices.SortFunc(counts, func(a model.DeriveCountryCount, b model.DeriveCountryCount) int {
		if c := cmp.Compare(b.Count, a.Count); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Listed, b.Listed); c != 0 {
			return c
		}
		return cmp.Compare(a.Measured, b.Measured)
	})
	if maxPairs = max(0, maxPairs); maxPairs < len(counts) {
		other := model.DeriveCountryCount{Listed: model.DeriveLightBoundOtherLabel, Measured: model.DeriveLightBoundOtherLabel}
		for _, count := range counts[maxPairs:] {
			other.Count += count.Count
		}
		counts = append(counts[:maxPairs], other)
	}
	return counts
}
