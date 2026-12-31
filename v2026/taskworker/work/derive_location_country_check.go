package work

import (
	"cmp"
	"fmt"
	"iter"
	"math"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/geo"
	"github.com/urnetwork/server/v2026/geo/solve"
	"github.com/urnetwork/server/v2026/model"
)

// The country check: whether a provider's pings agree with the country it is
// listed in, by one rule for every provider (owner 2026-12-23). It only judges:
// a confirmed verdict acts by derive_location_country_action.go (owner
// 2026-12-30), and no verdict changes where a connection is listed, which the
// next check starts from.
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
//   - unexplained: no place of the listed country explains the pings, and no
//     place elsewhere does. They say nothing about the country: one extender
//     proven at a wrong place is enough. Counted apart, or such pings would
//     pass for agreement.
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
// apart, found the same (owner 2026-12-23). When many providers newly
// disagree in one run, that run confirms nothing and their verdicts are held:
// they are confirmed only after days, which leaves the time to look at what
// happened (continueCountryVerdicts).
//
// A move needs the reachable distance of two networks' extenders, not detours
// alone: it has to rule out every place of the listed country, and every place
// farther than MaxMoveReachKm from the named one. Where it rules out only the
// listed country, the provider is dropped. Where it does not, the named country
// is unproven: it is counted, never confirmed, and moves nobody.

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
	// How far from the country a provider is moved to it may still be, by the
	// reachable distance of its extenders. Neighboring countries stay within it.
	MaxMoveReachKm float64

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
	// Verdicts are held when more providers newly disagree in one run than
	// HoldMinNew and than HoldShare of those it measured. Held ones are
	// confirmed once the first is HeldConfirmTimeout ago.
	HoldMinNew         int
	HoldShare          float64
	HeldConfirmTimeout time.Duration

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
		MaxMoveReachKm:      1500,
		ProofMinNodes:       3,
		ProofMinNetworks:    2,
		ProofMaxDetourMs:    40,
		CellDegrees:         0.5,
		ConfirmRuns:         2,
		ConfirmTimeout:      7 * time.Hour,
		MaxRunGap:           13 * time.Hour,
		HoldMinNew:          20,
		HoldShare:           0.01,
		HeldConfirmTimeout:  3 * 24 * time.Hour,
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
	// two networks' extenders answered too quickly for any place of the listed
	// country
	ruledOut bool
	// the country the detours name, "" when they name none, and how far from it the
	// provider may still be, by the reachable distance
	namedCountryCode string
	reachKm          float64
	// a fresh egress probe saw the exit in the listed country
	probed bool
}

// Whether the detours alone name the measured country.
func (self *deriveCountryDisagreement) unproven() bool {
	return self.measuredCountryCode != "" && !self.ruledOut
}

// What one check found.
type deriveCountryCheck struct {
	// the providers with a listed country and a ping, those of them with
	// enough proven extenders near it, and of these the ones whose listed
	// country explains their pings and the ones whose pings no place explains
	tested      int
	measured    int
	agreed      int
	unexplained int
	// the extenders with a genesis that were pinged, and those proven
	extenders       int
	provenExtenders int
	// the providers of agreed
	agreedNodeIds []string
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
	cells []deriveCountryCell,
	settings *DeriveCountryCheckSettings,
) *deriveCountryCheck {
	countryCells := map[string][]deriveCountryCell{}
	for _, cell := range cells {
		countryCells[cell.countryCode] = append(countryCells[cell.countryCode], cell)
	}
	extenders, proven := proveExtenders(terms, nodeKeys, geneses, countryCells, settings)
	check := &deriveCountryCheck{
		extenders:       extenders,
		provenExtenders: len(proven),
	}

	providerAnchors := map[string][]deriveCountryAnchor{}
	listedCountryCodes := map[string]string{}
	probedNodeIds := map[string]bool{}
	for _, term := range terms {
		providerGenesis, ok := geneses[term.Source]
		if !ok || nodeKeys[term.Source].nodeKind != model.DerivedLocationNodeKindProvider {
			continue
		}
		listedCountryCode, probed, ok := providerGenesis.listingCountryCode(model.DerivedLocationNodeKindProvider)
		if !ok || listedCountryCode == "" {
			continue
		}
		listedCountryCodes[term.Source] = listedCountryCode
		probedNodeIds[term.Source] = probed
		// one of the provider's own network judges too: others proved its
		// place, and MinNetworks takes another network's beside it
		if !proven[term.Target] {
			continue
		}
		extenderGenesis := geneses[term.Target]
		providerAnchors[term.Source] = append(providerAnchors[term.Source], deriveCountryAnchor{
			nodeId:      term.Target,
			networkId:   *extenderGenesis.networkId,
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
		unexplained  bool
		disagreement *deriveCountryDisagreement
	}
	verdicts := make([]providerVerdict, len(providerNodeIds))
	workers := settings.Workers
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	var nextIndex atomic.Int64
	// A panic in a goroutine ends the process wherever its caller recovers, so
	// the first one is raised again in the caller's.
	var panicOnce sync.Once
	var panicValue any
	var wait sync.WaitGroup
	for range min(workers, len(providerNodeIds)) {
		wait.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					panicOnce.Do(func() {
						glog.Infof("[derive]country check failed: %s\n", server.ErrorJson(r, debug.Stack()))
						panicValue = r
					})
				}
			}()
			for {
				i := int(nextIndex.Add(1)) - 1
				if len(providerNodeIds) <= i {
					return
				}
				nodeId := providerNodeIds[i]
				measured, unexplained, disagreement := judgeCountry(
					independentAnchors(providerAnchors[nodeId], settings),
					listedCountryCodes[nodeId],
					countryCells,
					cells,
					settings,
				)
				if disagreement != nil {
					disagreement.nodeId = nodeId
					disagreement.probed = probedNodeIds[nodeId]
				}
				verdicts[i] = providerVerdict{measured: measured, unexplained: unexplained, disagreement: disagreement}
			}
		})
	}
	wait.Wait()
	if panicValue != nil {
		panic(panicValue)
	}

	for i, verdict := range verdicts {
		if !verdict.measured {
			continue
		}
		check.measured += 1
		if verdict.disagreement != nil {
			check.disagreements = append(check.disagreements, verdict.disagreement)
		} else if verdict.unexplained {
			check.unexplained += 1
		} else {
			check.agreed += 1
			check.agreedNodeIds = append(check.agreedNodeIds, providerNodeIds[i])
		}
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
		if extenderGenesis.networkId == nil || witnessGenesis.networkId == nil || *extenderGenesis.networkId == *witnessGenesis.networkId {
			return
		}
		witnessNetworkId := *witnessGenesis.networkId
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
// measured, or measured and either unexplained, disagreeing or, with neither,
// agreeing.
func judgeCountry(
	anchors []deriveCountryAnchor,
	listedCountryCode string,
	countryCells map[string][]deriveCountryCell,
	cells []deriveCountryCell,
	settings *DeriveCountryCheckSettings,
) (measured bool, unexplained bool, disagreement *deriveCountryDisagreement) {
	networkCount := func(anchors []deriveCountryAnchor) int {
		anchorNetworkIds := map[server.Id]bool{}
		for _, anchor := range anchors {
			anchorNetworkIds[anchor.networkId] = true
		}
		return len(anchorNetworkIds)
	}
	listedCells := countryCells[listedCountryCode]
	if len(listedCells) == 0 || len(anchors) < settings.MinExtenders || networkCount(anchors) < settings.MinNetworks {
		return false, false, nil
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

	// How far from a country the provider may still be: the distance from its
	// nearest place to the farthest place that is not too fast.
	reachKm := func(countryCode string) float64 {
		farthestKm := 0.0
		for _, cell := range cells {
			if tooFast(cell.position) {
				continue
			}
			nearestKm := math.Inf(1)
			for _, countryCell := range countryCells[countryCode] {
				nearestKm = min(nearestKm, solve.DistanceKm(cell.position, countryCell.position))
				if nearestKm <= farthestKm {
					break
				}
			}
			farthestKm = max(farthestKm, nearestKm)
		}
		return farthestKm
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
				return true, false, nil
			}
		}
		if !measured {
			return false, false, nil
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
		return true, true, nil
	}

	disagreement = &deriveCountryDisagreement{listedCountryCode: listedCountryCode, ruledOut: ruledOut}
	quickest := anchors[:settings.MinExtenders]
	quickestCountryCode := quickest[0].countryCode
	if quickestCountryCode == "" || quickestCountryCode == listedCountryCode || !explainingCountryCodes[quickestCountryCode] || networkCount(quickest) < settings.MinNetworks {
		return true, false, disagreement
	}
	for _, anchor := range anchors {
		if anchor.countryCode != quickestCountryCode {
			if anchor.rttMs-quickest[0].rttMs < settings.MinLeadMs {
				return true, false, disagreement
			}
			break
		}
	}
	if slices.ContainsFunc(quickest, func(anchor deriveCountryAnchor) bool {
		return anchor.countryCode != quickestCountryCode
	}) {
		return true, false, disagreement
	}
	disagreement.namedCountryCode = quickestCountryCode
	disagreement.reachKm = reachKm(quickestCountryCode)
	if !ruledOut || disagreement.reachKm <= settings.MaxMoveReachKm {
		disagreement.measuredCountryCode = quickestCountryCode
	}
	return true, false, disagreement
}

// Carries the verdicts over from the last run. A provider that disagreed in
// the last run with the same listed and measured country, proven alike, keeps
// its first time and counts one more run; any other starts over, and so does
// every provider after a gap of more than MaxRunGap. An unproven one is never
// confirmed.
//
// When many providers newly disagree, or change their country, in one run, it
// confirms nothing new and keeps what was confirmed, and those verdicts are
// held: each stays held, whatever its country becomes, until it has stood for
// HeldConfirmTimeout. The last run tells who is new after a gap too, since
// what stops the job for hours can also change many round trips. Without a
// last run nobody counts as new. `held` tells whether any verdict is.
//
// `record` is what the next run takes as the last one's: the verdicts, and the
// held ones of providers that do not disagree in this run, for as long as a
// held verdict waits, so that one that comes back is held still. Pure.
func continueCountryVerdicts(
	check *deriveCountryCheck,
	previousRunTime time.Time,
	previousRecord []*model.DeriveCountryVerdict,
	runTime time.Time,
	settings *DeriveCountryCheckSettings,
) (verdicts []*model.DeriveCountryVerdict, record []*model.DeriveCountryVerdict, held bool) {
	clientIdPreviousVerdicts := map[server.Id]*model.DeriveCountryVerdict{}
	for _, verdict := range previousRecord {
		clientIdPreviousVerdicts[verdict.ClientId] = verdict
	}
	inARow := runTime.Sub(previousRunTime) <= settings.MaxRunGap
	verdicts = []*model.DeriveCountryVerdict{}
	newVerdicts := []*model.DeriveCountryVerdict{}
	for _, disagreement := range check.disagreements {
		key, ok := deriveNodeKeyOf(disagreement.nodeId)
		if !ok {
			continue
		}
		verdict := &model.DeriveCountryVerdict{
			ClientId:  key.id,
			Listed:    disagreement.listedCountryCode,
			Measured:  disagreement.measuredCountryCode,
			Unproven:  disagreement.unproven(),
			FirstTime: runTime.UTC(),
			Runs:      1,
			LastTime:  runTime.UTC(),
		}
		verdicts = append(verdicts, verdict)
		previous, ok := clientIdPreviousVerdicts[key.id]
		if !ok {
			newVerdicts = append(newVerdicts, verdict)
			continue
		}
		delete(clientIdPreviousVerdicts, key.id)
		verdict.Held = previous.Held
		if previous.Listed != verdict.Listed || previous.Measured != verdict.Measured || previous.Unproven != verdict.Unproven {
			newVerdicts = append(newVerdicts, verdict)
		} else if inARow && previous.LastTime.Equal(previousRunTime) {
			verdict.FirstTime = previous.FirstTime
			verdict.Runs = previous.Runs + 1
			verdict.Confirmed = previous.Confirmed
		}
	}
	if !previousRunTime.IsZero() && settings.HoldMinNew < len(newVerdicts) && settings.HoldShare*float64(check.measured) < float64(len(newVerdicts)) {
		for _, verdict := range newVerdicts {
			verdict.Held = true
		}
	} else {
		for _, verdict := range verdicts {
			confirmTimeout := settings.ConfirmTimeout
			if verdict.Held {
				confirmTimeout = settings.HeldConfirmTimeout
			}
			if !verdict.Unproven && settings.ConfirmRuns <= verdict.Runs && confirmTimeout <= runTime.Sub(verdict.FirstTime) {
				verdict.Confirmed = true
				verdict.Held = false
			}
		}
	}

	record = slices.Clone(verdicts)
	for _, previous := range previousRecord {
		// those left did not disagree in this run
		if _, ok := clientIdPreviousVerdicts[previous.ClientId]; ok && previous.Held && runTime.Sub(previous.LastTime) < settings.HeldConfirmTimeout {
			record = append(record, previous)
		}
	}
	held = slices.ContainsFunc(verdicts, func(verdict *model.DeriveCountryVerdict) bool {
		return verdict.Held
	})
	return verdicts, record, held
}

// The totals of the disagreements that lasted ConfirmRuns runs, by what they come
// from, each with those of them that a fresh egress probe saw in the listed country;
// and of the ones whose listed country is out of reach while the detours name
// another, how many may be how far from it, which is what MaxMoveReachKm bounds.
func summarizeCountryVerdicts(
	check *deriveCountryCheck,
	verdicts []*model.DeriveCountryVerdict,
	settings *DeriveCountryCheckSettings,
) string {
	lastingClientIds := map[server.Id]bool{}
	for _, verdict := range verdicts {
		if settings.ConfirmRuns <= verdict.Runs {
			lastingClientIds[verdict.ClientId] = true
		}
	}
	const moved, dropped, droppedByDetours, unproven = 0, 1, 2, 3
	counts, probedCounts := [4]int{}, [4]int{}
	reachesKm := []float64{1000, 1500, 2000, 3000, math.Inf(1)}
	reachCounts := make([]int, len(reachesKm))
	for _, disagreement := range check.disagreements {
		key, ok := deriveNodeKeyOf(disagreement.nodeId)
		if !ok || !lastingClientIds[key.id] {
			continue
		}
		group := moved
		switch {
		case disagreement.unproven():
			group = unproven
		case disagreement.measuredCountryCode == "" && disagreement.ruledOut:
			group = dropped
		case disagreement.measuredCountryCode == "":
			group = droppedByDetours
		}
		counts[group] += 1
		if disagreement.probed {
			probedCounts[group] += 1
		}
		if disagreement.ruledOut && disagreement.namedCountryCode != "" {
			reachCounts[slices.IndexFunc(reachesKm, func(reachKm float64) bool {
				return disagreement.reachKm <= reachKm
			})] += 1
		}
	}
	return fmt.Sprintf(
		"moved %d (%d probed in the listed country), dropped %d (%d) with the listed country out of reach and %d (%d) by detours, unproven %d (%d); reach of a named country up to 1000 km %d, 1500 km %d, 2000 km %d, 3000 km %d, farther %d",
		counts[moved], probedCounts[moved],
		counts[dropped], probedCounts[dropped],
		counts[droppedByDetours], probedCounts[droppedByDetours],
		counts[unproven], probedCounts[unproven],
		reachCounts[0], reachCounts[1], reachCounts[2], reachCounts[3], reachCounts[4],
	)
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
