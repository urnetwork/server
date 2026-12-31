package work

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/geo"
	"github.com/urnetwork/server/v2026/geo/solve"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The derive phase (connect/GEOMAP.md §5): every DeriveInterval of the
// ingest's settings (controller.ExtenderPingReportSettings) the day of
// co-signed pings the sweep leaves is solved for where every provider
// and extender that took part in one is, by the least squares of §5.2 with the
// source reputation of §5.5 (server/geo/solve), and every node whose derived
// point explains its pings better than its genesis did (§5.4) is published to
// `derived_location`, mapped to the nearest city of the place list (§6) --
// unless its genesis placed it only in a region or a country and the pings do
// not fix it to a city's width, or, for a provider, the place is outside the
// country it is listed in; and a node that stayed within its genesis radius
// keeps its genesis city. The rest keep their genesis: a derivation is a whole
// answer, so the table after a run holds exactly the nodes that run published,
// and the live listings of every provider whose row the run withdrew or moved
// follow it (controller.RelistConnectionsAfterDerivation).
//
// The window is the ingest's Retention, the pings' own life (§5.7): the job
// bounds its read by create_time over that span, and the sweep keeps every
// row at least that long (it drops whole days, only past the ingest's keep
// span), so the two can never drift apart.
//
// Each node is solved from its genesis (§5.1): an extender's latest
// activation; a provider's egress probe while it is fresh, else the location
// its connection's own address lookup resolved to. A genesis is anchored with
// the lookup's accuracy radius, a probe's fixed radius, or for a row without a
// radius the width of the level it was placed at (solve.Settings). A location
// placed only in a region or a country carries no coordinates, so it stands at
// its region's or country's representative city and is anchored at least as
// wide as that region's or country's cities spread (geo.Representatives).
//
// How the job reads the day and projects its own cost is in
// derive_location_scale.go.

// The derive job's own settings, beside the solver's (solve.Settings): the
// task's cap, how the day is read, the sample sizes a node's coverage is
// measured against, the budget the planner's projection is judged against,
// and how much the log names.
type DeriveLocationsSettings struct {
	// The longest one derivation may run, the task's cap. A day of pings over
	// a few thousand nodes solves in seconds to a minute (§5.3), and the scale
	// target in minutes (§5.3, "Scale"); the rest is headroom for creating the
	// location rows of the places the nodes map to.
	MaxTime time.Duration

	// The concurrent cursors the day's co-signed pings are read over, one
	// pinger-id hash range each and each its own database connection, so the
	// taskworker's pool must hold them beside its other work.
	DeriveReadCursors int

	// The pingers' sample sizes (D26), which a node's coverage is measured
	// against: an extender pings up to ExtenderPeerSampleSize of the other
	// extenders, a provider probes up to ProviderProbeSampleSize extenders.
	// A provider's probe pass (connect's ExtenderNetworkClientSettings) stops
	// once ProbeWindowCount (4) candidates measure close enough, and reaches
	// ProbeMaxCandidateCount (16) only in a badly connected region, so a
	// well-connected provider measures four to six distinct extenders by
	// design: four distinct targets is the designed coverage, and more is not
	// better. An expectation of sixteen would read that as a quarter coverage
	// and mark every well-connected provider down.
	ExtenderPeerSampleSize  int
	ProviderProbeSampleSize int

	// The solve's budget on this host, which the projection of the next run
	// is judged against: the task's wall time and the process's memory.
	MaxSolveSeconds float64
	MaxSolveBytes   int64
	// the margin on the projected seconds for a run that takes longer than
	// the last, up to the sweep cap
	SweepSafetyFactor float64

	// The costs a projection assumes before any run has measured them: a
	// sweep's time per term and per node on one core, and the heap per term
	// and per node. A measured run splits its time and heap in the same
	// proportion between terms and nodes, so these also fix that proportion.
	SecondsPerTermSweep float64
	SecondsPerNodeSweep float64
	BytesPerTerm        float64
	BytesPerNode        float64
	// the sweeps a projection assumes before any run has taken some: about
	// twelve in each of three reputation rounds
	DefaultSweeps int

	// how often the heap is sampled for the run's peak
	MemorySampleInterval time.Duration

	// the most excluded sources, the most country refusals, and the most
	// light-speed flags one run names in its log; the counts are always
	// complete
	LoggedExcludedSourcesMax int
	LoggedCountryRefusalsMax int
	LoggedLightBoundFlagsMax int

	// The light-speed check of where providers are listed
	// (derive_location_light_bound.go; GEOMAP §5.9): the distance light
	// covers per ms of round trip, there and back (c in vacuum); the slack
	// past an extender's genesis radius, for a provider away from its
	// country's nearest city; the independent extenders a flag takes, and how
	// far apart their geneses must be to count as two; when an extender is
	// suspect itself; and how many (listed, closest) pairs the run names,
	// the rest added into other/other.
	LightBoundKmPerMs             float64
	LightBoundSlackKm             float64
	LightBoundMinExtenders        int
	LightBoundIndependentKm       float64
	LightBoundSuspectMinProviders int
	LightBoundSuspectShare        float64
	LightBoundMaxLabelPairs       int

	// the country check (derive_location_country_check.go)
	CountryCheck *DeriveCountryCheckSettings
}

// The defaults: sixteen cursors, the pingers' designed samples (D26), and the
// budget GEOMAP §5.3 sizes the solve to on the taskworker host.
func DefaultDeriveLocationsSettings() *DeriveLocationsSettings {
	return &DeriveLocationsSettings{
		MaxTime:                  30 * time.Minute,
		DeriveReadCursors:        16,
		ExtenderPeerSampleSize:   64,
		ProviderProbeSampleSize:  4,
		MaxSolveSeconds:          600,
		MaxSolveBytes:            8 * 1024 * 1024 * 1024,
		SweepSafetyFactor:        3,
		SecondsPerTermSweep:      0.5e-6,
		SecondsPerNodeSweep:      3e-6,
		BytesPerTerm:             100,
		BytesPerNode:             2 * 1024,
		DefaultSweeps:            36,
		MemorySampleInterval:     250 * time.Millisecond,
		LoggedExcludedSourcesMax: 20,
		LoggedCountryRefusalsMax: 20,
		LoggedLightBoundFlagsMax: 20,
		// 299 792 km/s, there and back
		LightBoundKmPerMs: 149.896229,
		// the slack and the suspect threshold the 2026-12-21 read of the
		// fleet used (21 robust flags of 4 814 pingers, one extender
		// misplaced past a hundred of its pingers' countries)
		LightBoundSlackKm:             300,
		LightBoundMinExtenders:        2,
		LightBoundIndependentKm:       50,
		LightBoundSuspectMinProviders: 10,
		LightBoundSuspectShare:        0.2,
		// a bounded label set on the gauge
		LightBoundMaxLabelPairs: 20,
		CountryCheck:            DefaultDeriveCountryCheckSettings(),
	}
}

// The task's arguments: none, since a derivation reads the whole window.
type DeriveLocationsArgs struct {
}

// What one derivation did. The same numbers are logged, and the ones the
// dashboard shows are recorded for the stats collector
// (model.DeriveLocationsRun).
type DeriveLocationsResult struct {
	// why nothing was derived, empty for a derivation that ran
	Refused string `json:"refused,omitempty"`

	// the window's co-signed direct pings, and those that could not be a
	// sample (an unknown pinger kind, a node's ping to itself)
	CosignedPings int `json:"cosigned_pings"`
	DroppedPings  int `json:"dropped_pings"`
	// the refusals counted against a target's refusal rate, and against the
	// pinger's too unless the target accepted the claim (a refusal with no
	// reason); and those that are evidence against no one (§5.5)
	Refusals        int `json:"refusals"`
	IgnoredRefusals int `json:"ignored_refusals"`

	// the parties of the co-signed pings; those solved, by kind; those with no
	// genesis to solve from; and those anchored at a region's or country's
	// representative
	NodesSeen           int `json:"nodes_seen"`
	Nodes               int `json:"nodes"`
	ProviderNodes       int `json:"provider_nodes"`
	ExtenderNodes       int `json:"extender_nodes"`
	NodesWithoutGenesis int `json:"nodes_without_genesis"`
	StandInGeneses      int `json:"stand_in_geneses"`
	// of those solved, the ones their live rows no longer place, placed by a
	// fallback (model/derive_location_genesis_fallback.go, B9): a departed
	// provider by the lookup its ping report recorded, or by the country its
	// reliability row keeps; an extender by its latest activation that
	// placed it
	RecordedLookupGeneses    int `json:"recorded_lookup_geneses"`
	LastCountryGeneses       int `json:"last_country_geneses"`
	ActivationHistoryGeneses int `json:"activation_history_geneses"`

	// the terms solved on, and those the solver dropped (a term toward a node
	// without a genesis)
	Terms        int `json:"terms"`
	DroppedTerms int `json:"dropped_terms"`
	// the sources the final solve left out on reputation
	ExcludedSources int `json:"excluded_sources"`

	// the rows published; those of them with exactly MinDerivePeers peers;
	// those whose mapped place is outside the genesis region or country; the
	// publishable nodes no place or location row could be found for; and the
	// rows of the previous derivation removed
	Published           int `json:"published"`
	PublishedAtMinPeers int `json:"published_at_min_peers"`
	CrossedRegion       int `json:"crossed_region"`
	CrossedCountry      int `json:"crossed_country"`
	Unmapped            int `json:"unmapped"`
	Removed             int `json:"removed"`
	// the publishable providers whose mapped country contradicts the country a
	// fresh egress probe observed their exit in, which keep their genesis
	// (§5.4 as amended by §10.3)
	RefusedProbeCountry int `json:"refused_probe_country"`
	// the publishable providers without a fresh probe whose mapped country
	// contradicts their lookup's, which the listing would refuse, and which
	// keep their genesis
	RefusedLookupCountry int `json:"refused_lookup_country"`
	// the publishable nodes whose genesis placed them at no city of their own
	// and whose post-solve uncertainty is not under
	// PublishCoarseMaxUncertaintyKm, which keep their genesis region or
	// country
	RefusedCoarseUncertain int `json:"refused_coarse_uncertain"`
	// of the rows published, those at their genesis city, since the derived
	// point lies within the genesis radius of it
	KeptGenesisPlace int `json:"kept_genesis_place"`
	// the live provider connections listed at a derived place this run
	// withdrew or moved, listed again by the precedence of §6
	// (controller.RelistConnectionsAfterDerivation)
	Relisted int `json:"relisted"`
	// the solved nodes the publish gates of §5.4 refused, by the first gate
	// each failed: too few pings, too few peers, still moving when the solve
	// stopped (PublishMaxLastStepKm), or no better than genesis
	PublishRefusals solve.PublishRefusals `json:"publish_refusals"`
	// of the dropped terms, those whose bound, the source's access delay
	// taken off, is past half the earth (solve.Result.DroppedFarTermCount)
	DroppedFarTerms int `json:"dropped_far_terms"`

	// the light-speed check (derive_location_light_bound.go): the providers
	// it tested, the extenders it left out as suspect, and the providers it
	// flagged as listed in a country light speed rules out; it moves and
	// excludes nothing
	LightBoundTested           int `json:"light_bound_tested"`
	LightBoundSuspectExtenders int `json:"light_bound_suspect_extenders"`
	LightBoundFlagged          int `json:"light_bound_flagged"`

	// the RMS ping residual over the final solve's terms at the derived
	// positions and at genesis, in km
	ResidualKm        float64 `json:"residual_km"`
	GenesisResidualKm float64 `json:"genesis_residual_km"`
	// the sweeps of each reputation round, whether the last one stopped
	// before the sweep cap, and whether that stop was the objective's
	// stagnation rather than the step tolerance
	Sweeps    []int `json:"sweeps"`
	Converged bool  `json:"converged"`
	Stagnated bool  `json:"stagnated"`
	// the wall time of reading the day over the cursors, and of solving and
	// mapping
	IngestSeconds float64 `json:"ingest_seconds"`
	SolveSeconds  float64 `json:"solve_seconds"`
}

// Schedules the next derivation a DeriveInterval from now. The chain is one
// pending task (RunOnce), re-armed by every run's Post.
func ScheduleDeriveLocations(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		DeriveLocations,
		&DeriveLocationsArgs{},
		clientSession,
		task.RunOnce("derive_locations"),
		task.RunAt(server.NowUtc().Add(controller.DefaultExtenderPingReportSettings().DeriveInterval)),
		task.MaxTime(DefaultDeriveLocationsSettings().MaxTime),
	)
}

// Runs one derivation over the window ending now, with the default settings.
// Without the place list nothing can be mapped, and nothing is derived.
func DeriveLocations(
	_ *DeriveLocationsArgs,
	clientSession *session.ClientSession,
) (*DeriveLocationsResult, error) {
	places := model.CurrentPlaces()
	if places == nil {
		// Nothing can be mapped without the place list, and no retry brings one
		// until a deploy does; the chain keeps its cadence, and the dashboard's
		// time since the last derivation shows the gap.
		glog.Errorf("[derive]no place list; nothing is derived until one is deployed\n")
		return &DeriveLocationsResult{
			Refused: "no place list",
		}, nil
	}
	return deriveLocations(clientSession.Ctx, places, solve.DefaultSettings(), DefaultDeriveLocationsSettings(), server.NowUtc())
}

// Re-arms the chain.
func DeriveLocationsPost(
	_ *DeriveLocationsArgs,
	_ *DeriveLocationsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleDeriveLocations(clientSession, tx)
	return nil
}

// One derivation over the window ending at `now`: the plan of its cost, the
// day's pings read over the cursors, the geneses, the solve and the mapping,
// the publication, and the record of the run.
func deriveLocations(
	ctx context.Context,
	places *geo.Places,
	settings *solve.Settings,
	jobSettings *DeriveLocationsSettings,
	now time.Time,
) (*DeriveLocationsResult, error) {
	minCreateTime := now.Add(-controller.DefaultExtenderPingReportSettings().Retention)
	// the cores the solve sweeps on: every one the process may use, unless
	// the solver's settings fix fewer workers
	cores := runtime.GOMAXPROCS(0)
	if 0 < settings.Workers {
		cores = min(cores, settings.Workers)
	}

	// the planning step: this run, projected from the last (GEOMAP §5.3,
	// "Scale"); a projection over budget is the capacity alert of SIGNALS.md
	// §2.19c, not a reason to run differently
	projection := planDeriveRun(jobSettings, model.GetDeriveLocationsRuns(ctx, 1), cores, func() (int64, int64) {
		return model.CountNetworkPingTermsAndNodes(ctx, minCreateTime)
	})
	logDeriveProjection("plan", jobSettings, projection, cores)

	memoryPeak := startDeriveMemoryPeak(ctx, jobSettings.MemorySampleInterval)
	defer memoryPeak.finish()

	ingestStart := time.Now()
	inputs := ingestDeriveInputs(ctx, settings, jobSettings, minCreateTime)
	ingestSeconds := time.Since(ingestStart).Seconds()
	extenderPeers, providerPeers := inputs.setExpectedPeers(jobSettings)
	glog.Infof(
		"[derive]read %d co-signed pings into %d terms over %d cursors in %.1fs; expected peers: %d per extender (of %d extenders, ExtenderPeerSampleSize=%d), %d per provider (ProviderProbeSampleSize=%d)\n",
		inputs.cosignedPings,
		len(inputs.terms),
		jobSettings.DeriveReadCursors,
		ingestSeconds,
		extenderPeers,
		inputs.extenderNodes(),
		jobSettings.ExtenderPeerSampleSize,
		providerPeers,
		jobSettings.ProviderProbeSampleSize,
	)

	geneses := loadDeriveGeneses(ctx, inputs.nodeKeys, places, settings, now)

	previousDerivedLocations := map[string]*model.DerivedLocation{}
	for _, derivedLocation := range model.GetDerivedLocations(ctx) {
		previousDerivedLocations[deriveNodeId(derivedLocation.NodeKind, derivedLocation.NodeId)] = derivedLocation
	}

	solveStart := time.Now()
	plan := planDerivation(inputs, geneses, previousDerivedLocations, places, settings)
	solveSeconds := time.Since(solveStart).Seconds()
	peakBytes := memoryPeak.finish()

	// Per node, why a publishable provider was not published: its derived
	// place is in a country other than the one a fresh egress probe watched
	// its exit leave from, or without a probe the one its lookup placed it
	// in. A rising count is a solver or genesis fault to look at, not a
	// provider fault -- the provider is reachable and exits where it was
	// probed or looked up.
	logCountryRefusals := func() {
		refusals := plan.countryRefusals
		loggedMax := max(0, jobSettings.LoggedCountryRefusalsMax)
		for _, refusal := range refusals[:min(len(refusals), loggedMax)] {
			source := "its address lookup placed it"
			if refusal.probed {
				source = "a fresh egress probe observed its exit"
			}
			glog.Infof(
				"[derive]%s not published: it maps to %s, %s, %s, but %s in %s; it keeps its genesis\n",
				refusal.nodeId,
				refusal.place.City,
				refusal.place.Region,
				refusal.place.CountryCode,
				source,
				refusal.listingCountryCode,
			)
		}
		if loggedMax < len(refusals) {
			glog.Infof("[derive]and %d more nodes not published against the country they are listed in\n", len(refusals)-loggedMax)
		}
	}
	logCountryRefusals()

	// The light-speed check of where the providers are listed: flags and
	// counts only, nothing moved or excluded (derive_location_light_bound.go).
	lightBound := checkLightBound(inputs.terms, inputs.nodeKeys, geneses, geo.NewPlaceContainment(places).CountryDistanceKm, jobSettings)
	logLightBound := func() {
		loggedMax := max(0, jobSettings.LoggedLightBoundFlagsMax)
		for _, flag := range lightBound.flags[:min(len(lightBound.flags), loggedMax)] {
			glog.Infof(
				"[derive]%s is listed in %s, which %d independent extenders rule out by light speed (least round trip %.0f ms, closest extender in %s); flagged only\n",
				flag.nodeId,
				flag.listedCountryCode,
				flag.extenders,
				flag.leastRttMs,
				flag.closestCountryCode,
			)
		}
		if loggedMax < len(lightBound.flags) {
			glog.Infof("[derive]and %d more providers flagged by light speed\n", len(lightBound.flags)-loggedMax)
		}
		glog.Infof(
			"[derive]light speed: %d providers tested, %d flagged, %d extenders left out as suspect\n",
			lightBound.tested,
			len(lightBound.flags),
			len(lightBound.suspectExtenders),
		)
	}
	logLightBound()

	sweeps := 0
	for _, roundSweeps := range plan.result.Sweeps {
		sweeps += roundSweeps
	}
	costs := measureDeriveRunCosts(jobSettings, plan.result.TermCount, len(plan.result.Nodes), sweeps, cores, solveSeconds, peakBytes)
	next := projectDeriveRun(jobSettings, costs, cores)
	logDeriveProjection("next run", jobSettings, next, cores)

	// The location row of each mapped place, created once per city per
	// derivation, since many nodes map to one city: created as a lookup of the
	// city would create it, or nil when it cannot be -- a country the location
	// table cannot name, or a city that would not resolve to a full city row. A
	// published row always names a city with its region and country, so the
	// read path is one lookup (§6).
	cityLocations := map[uint32]*model.Location{}
	cityLocation := func(place *geo.Place) *model.Location {
		if location, ok := cityLocations[place.GeonameId]; ok {
			return location
		}
		location := &model.Location{
			LocationType:    model.LocationTypeCity,
			City:            place.City,
			Region:          place.Region,
			CountryCode:     place.CountryCode,
			Latitude:        place.Latitude,
			Longitude:       place.Longitude,
			Timezone:        place.TimeZone,
			CityGeonameId:   place.GeonameId,
			RegionGeonameId: place.RegionGeonameId,
		}
		if country := places.Country(place.CountryCode); country != nil {
			location.Country = country.Name
			location.CountryGeonameId = country.GeonameId
		}
		var resolved *model.Location
		if r := server.HandleError(func() {
			model.CreateLocation(ctx, location)
		}); r == nil &&
			location.LocationType == model.LocationTypeCity &&
			location.CityLocationId != (server.Id{}) &&
			location.RegionLocationId != (server.Id{}) &&
			location.CountryLocationId != (server.Id{}) {
			resolved = location
		} else if r == nil {
			glog.Infof("[derive]%s, %s, %s resolved to no city row; its nodes keep their genesis\n", place.City, place.Region, place.CountryCode)
		}
		cityLocations[place.GeonameId] = resolved
		return resolved
	}
	derivedLocations := make([]*model.DerivedLocation, 0, len(plan.publications))
	unmapped := plan.unmapped
	keptGenesisPlace := 0
	for _, publication := range plan.publications {
		location := cityLocation(publication.mapping.place)
		if location == nil {
			unmapped += 1
			continue
		}
		if publication.mapping.keptGenesis {
			keptGenesisPlace += 1
		}
		derivedLocations = append(derivedLocations, publication.derivedLocation(location, now))
	}
	// a cancelled run publishes nothing: a partial row set would remove every
	// node the run did not reach
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	written, removed := model.ReplaceDerivedLocations(ctx, derivedLocations)

	// The listings follow the derivation (§6): every provider whose row this
	// run withdrew, or moved to another place, has its live connections listed
	// again where a connect would list them now. Every row is re-derived from
	// scratch each run, so this reaches a node the gates now refuse as well as
	// one they never published, and a withdrawn place stops answering for the
	// provider at this run rather than at its next connect. A provider the run
	// publishes for the first time is listed there at its next connect.
	relistClientIds := func() []server.Id {
		writtenLocationIds := map[server.Id]server.Id{}
		for _, derivedLocation := range derivedLocations {
			if derivedLocation.NodeKind == model.DerivedLocationNodeKindProvider {
				writtenLocationIds[derivedLocation.NodeId] = derivedLocation.LocationId
			}
		}
		clientIds := []server.Id{}
		for _, previous := range previousDerivedLocations {
			if previous.NodeKind != model.DerivedLocationNodeKindProvider {
				continue
			}
			if locationId, ok := writtenLocationIds[previous.NodeId]; ok && locationId == previous.LocationId {
				continue
			}
			clientIds = append(clientIds, previous.NodeId)
		}
		slices.SortFunc(clientIds, func(a server.Id, b server.Id) int {
			return a.Cmp(b)
		})
		return clientIds
	}()

	result := plan.summary(inputs)
	result.Published = written
	result.Unmapped = unmapped
	result.Removed = removed
	result.KeptGenesisPlace = keptGenesisPlace
	result.Relisted = controller.RelistConnectionsAfterDerivation(ctx, relistClientIds)
	result.LightBoundTested = lightBound.tested
	result.LightBoundSuspectExtenders = len(lightBound.suspectExtenders)
	result.LightBoundFlagged = len(lightBound.flags)
	result.IngestSeconds = ingestSeconds
	result.SolveSeconds = solveSeconds
	for _, derivedLocation := range derivedLocations {
		if derivedLocation.PeerCount == settings.MinDerivePeers {
			result.PublishedAtMinPeers += 1
		}
		if derivedLocation.CrossedRegion {
			result.CrossedRegion += 1
		}
		if derivedLocation.CrossedCountry {
			result.CrossedCountry += 1
		}
	}

	logDerivation := func() {
		excluded := plan.result.Excluded
		loggedMax := max(0, jobSettings.LoggedExcludedSourcesMax)
		excludedNames := strings.Join(excluded[:min(len(excluded), loggedMax)], " ")
		if loggedMax < len(excluded) {
			excludedNames += fmt.Sprintf(" and %d more", len(excluded)-loggedMax)
		}
		glog.Infof(
			"[derive]%d nodes solved of %d seen (%d providers, %d extenders; %d without a genesis, %d at a region or country stand-in, %d placed by a recorded lookup, %d by a last country, %d by an earlier activation) on %d terms (%d dropped, %d of them bounds past half the earth) from %d co-signed pings (%d dropped), %d refusals (%d not evidence); published %d (crossed region %d, crossed country %d, at the genesis city %d), unmapped %d, refused %d for few pings, %d for few peers, %d still moving, %d for no improvement, %d against a fresh probe's country, %d against the lookup's country, %d at a region or country the pings do not fix to a city, removed %d, relisted %d live connections; excluded %d sources [%s]; residual %.2f km against %.2f km at genesis; read in %.2fs, solved and mapped in %.2fs\n",
			result.Nodes,
			result.NodesSeen,
			result.ProviderNodes,
			result.ExtenderNodes,
			result.NodesWithoutGenesis,
			result.StandInGeneses,
			result.RecordedLookupGeneses,
			result.LastCountryGeneses,
			result.ActivationHistoryGeneses,
			result.Terms,
			result.DroppedTerms,
			result.DroppedFarTerms,
			result.CosignedPings,
			result.DroppedPings,
			result.Refusals,
			result.IgnoredRefusals,
			result.Published,
			result.CrossedRegion,
			result.CrossedCountry,
			result.KeptGenesisPlace,
			result.Unmapped,
			result.PublishRefusals.FewPings,
			result.PublishRefusals.FewPeers,
			result.PublishRefusals.StillMoving,
			result.PublishRefusals.NoImprovement,
			result.RefusedProbeCountry,
			result.RefusedLookupCountry,
			result.RefusedCoarseUncertain,
			result.Removed,
			result.Relisted,
			result.ExcludedSources,
			excludedNames,
			result.ResidualKm,
			result.GenesisResidualKm,
			result.IngestSeconds,
			result.SolveSeconds,
		)
		// The two calibration findings of the solver (GEOMAP §9), kept in
		// view: about 1.5% of synthetic honest nodes with a genesis 170-500 km
		// off converged to a wrong place, the mirror ambiguity of a node with
		// two peers, which the peer gate of three (MinDerivePeers, D11) now
		// refuses as few peers -- the nodes published at exactly the gate are
		// the thinnest evidence left; and the later reputation rounds can
		// reach the sweep cap at a few thousand nodes.
		glog.Infof(
			"[derive]calibration: %d of %d published nodes have exactly MinDerivePeers=%d peers; sweeps per reputation round %v against the cap of %d (converged %t, on stagnation %t); %d nodes still moving past PublishMaxLastStepKm=%g km when the solve stopped\n",
			result.PublishedAtMinPeers,
			result.Published,
			settings.MinDerivePeers,
			result.Sweeps,
			settings.MaxIterations,
			result.Converged,
			result.Stagnated,
			result.PublishRefusals.StillMoving,
			settings.PublishMaxLastStepKm,
		)
	}
	logDerivation()

	// The country check (derive_location_country_check.go) and what its confirmed
	// verdicts do (derive_location_country_action.go). It runs once everything is
	// published, so a slow one delays nothing, and a failure of it costs one run's
	// verdicts: those that act go on.
	countryCheck := &deriveCountryCheck{}
	countryVerdicts := []*model.DeriveCountryVerdict{}
	countryCheckHeld := false
	server.HandleError(func() {
		cells := deriveCountryCells(places.Cities(), jobSettings.CountryCheck.CellDegrees)
		check := checkCountries(inputs.terms, inputs.nodeKeys, geneses, cells, jobSettings.CountryCheck)
		previousRunTime, previousRecord, _ := model.GetDeriveCountryVerdicts(ctx)
		verdicts, record, held := continueCountryVerdicts(check, previousRunTime, previousRecord, now, jobSettings.CountryCheck)
		model.SetDeriveCountryVerdicts(ctx, now, record)
		countryCheck, countryVerdicts, countryCheckHeld = check, verdicts, held
		glog.Infof(
			"[derive]country check: %d providers tested, %d measured, %d agree, %d unexplained, %d disagree, held %t; %d of %d extenders proven\n",
			check.tested,
			check.measured,
			check.agreed,
			check.unexplained,
			len(countryVerdicts),
			countryCheckHeld,
			check.provenExtenders,
			check.extenders,
		)
		glog.Infof("[derive]country check, lasting: %s\n", summarizeCountryVerdicts(check, verdicts, jobSettings.CountryCheck))

		agreedClientIds := map[server.Id]bool{}
		for _, nodeId := range check.agreedNodeIds {
			if key, ok := deriveNodeKeyOf(nodeId); ok {
				agreedClientIds[key.id] = true
			}
		}
		maxNew := model.ProviderCountryVerdictsPerRound()
		actions, changes := continueCountryActions(model.GetProviderCountryVerdicts(ctx), verdicts, agreedClientIds, now, maxNew)
		model.SetProviderCountryVerdicts(ctx, actions)
		changes.observe()
		glog.Infof(
			"[derive]country verdicts: %d act, %d of them since this run (%d moved, %d dropped, at most %d a run), %d wait; %d returned, %d lapsed\n",
			len(actions),
			changes.moved+changes.dropped,
			changes.moved,
			changes.dropped,
			maxNew,
			changes.waiting,
			changes.returned,
			changes.lapsed,
		)
	})

	// The record of this run, which the dashboard and the monitor read
	// (SIGNALS.md §2.19c); a failure to record it costs them one run's
	// numbers, never the derivation. Sources are the nodes with terms of
	// their own, the population reputation scores.
	sources := 0
	for i := range plan.result.Nodes {
		if 0 < plan.result.Nodes[i].SourceTermCount {
			sources += 1
		}
	}
	lastRoundSweeps := 0
	if 0 < len(plan.result.Sweeps) {
		lastRoundSweeps = plan.result.Sweeps[len(plan.result.Sweeps)-1]
	}
	run := &model.DeriveLocationsRun{
		RunTime:                now,
		Nodes:                  result.Nodes,
		Sources:                sources,
		Terms:                  result.Terms,
		CosignedPings:          result.CosignedPings,
		Published:              result.Published,
		ExcludedSources:        result.ExcludedSources,
		ResidualKm:             result.ResidualKm,
		GenesisResidualKm:      result.GenesisResidualKm,
		Converged:              plan.result.Converged,
		Stagnated:              plan.result.Stagnated,
		LastRoundSweeps:        lastRoundSweeps,
		SweepCap:               settings.MaxIterations,
		RefusedFewPings:        result.PublishRefusals.FewPings,
		RefusedFewPeers:        result.PublishRefusals.FewPeers,
		RefusedStillMoving:     result.PublishRefusals.StillMoving,
		RefusedNoImprovement:   result.PublishRefusals.NoImprovement,
		RefusedProbeCountry:    result.RefusedProbeCountry,
		RefusedLookupCountry:   result.RefusedLookupCountry,
		RefusedCoarseUncertain: result.RefusedCoarseUncertain,
		KeptGenesisPlace:       result.KeptGenesisPlace,
		Relisted:               result.Relisted,
		Unmapped:               result.Unmapped,
		Sweeps:                 costs.sweeps,
		Cores:                  costs.cores,
		ReadCursors:            jobSettings.DeriveReadCursors,
		IngestSeconds:          ingestSeconds,
		SolveSeconds:           costs.solveSeconds,
		PeakBytes:              costs.peakBytes,
		SecondsPerTermSweep:    costs.secondsPerTermSweep,
		SecondsPerNodeSweep:    costs.secondsPerNodeSweep,
		BytesPerTerm:           costs.bytesPerTerm,
		BytesPerNode:           costs.bytesPerNode,
		ProjectedSeconds:       next.seconds,
		ProjectedBytes:         next.bytes,
		MaxSolveSeconds:        jobSettings.MaxSolveSeconds,
		MaxSolveBytes:          jobSettings.MaxSolveBytes,
		ExpectedExtenderPeers:  extenderPeers,
		ExpectedProviderPeers:  providerPeers,

		LightBoundTested:           lightBound.tested,
		LightBoundSuspectExtenders: len(lightBound.suspectExtenders),
		LightBoundFlagged:          len(lightBound.flags),
		LightBoundFalsified:        lightBound.counts,

		CountryCheckTested:          countryCheck.tested,
		CountryCheckMeasured:        countryCheck.measured,
		CountryCheckAgreed:          countryCheck.agreed,
		CountryCheckUnexplained:     countryCheck.unexplained,
		CountryCheckExtenders:       countryCheck.extenders,
		CountryCheckProvenExtenders: countryCheck.provenExtenders,
		CountryCheckHeld:            countryCheckHeld,
		CountryCheckDisagreements:   countCountryVerdicts(countryVerdicts, jobSettings.CountryCheck.MaxLabelPairs),
	}
	for _, verdict := range countryVerdicts {
		if verdict.Unproven {
			run.CountryCheckUnproven += 1
			continue
		}
		count, confirmedCount := &run.CountryCheckMoved, &run.CountryCheckMovedConfirmed
		if verdict.Measured == "" {
			count, confirmedCount = &run.CountryCheckDropped, &run.CountryCheckDroppedConfirmed
		}
		*count += 1
		if verdict.Confirmed {
			*confirmedCount += 1
		}
	}
	server.HandleError(func() {
		model.AddDeriveLocationsRun(ctx, run)
	})
	// the flags, for an operator to look at; a failure to store them costs
	// one run's list, never the derivation
	server.HandleError(func() {
		model.SetDeriveLightBoundFlags(ctx, now, lightBound.modelFlags())
	})
	return result, nil
}

// Node ids. A provider and an extender are keyed by different id spaces, so
// the kind is part of the id and the two can never collide.
const (
	deriveProviderNodeIdPrefix = "p:"
	deriveExtenderNodeIdPrefix = "e:"
)

// The party behind a node id.
type deriveNodeKey struct {
	nodeKind int
	id       server.Id
}

// The node id of a party, "" for a node kind that is not a node.
func deriveNodeId(nodeKind int, id server.Id) string {
	switch nodeKind {
	case model.DerivedLocationNodeKindProvider:
		return deriveProviderNodeIdPrefix + id.String()
	case model.DerivedLocationNodeKindExtender:
		return deriveExtenderNodeIdPrefix + id.String()
	default:
		return ""
	}
}

// The party a node id names, the inverse of deriveNodeId; false for a string
// that is no node id.
func deriveNodeKeyOf(nodeId string) (deriveNodeKey, bool) {
	var nodeKind int
	var idString string
	switch {
	case strings.HasPrefix(nodeId, deriveProviderNodeIdPrefix):
		nodeKind = model.DerivedLocationNodeKindProvider
		idString = strings.TrimPrefix(nodeId, deriveProviderNodeIdPrefix)
	case strings.HasPrefix(nodeId, deriveExtenderNodeIdPrefix):
		nodeKind = model.DerivedLocationNodeKindExtender
		idString = strings.TrimPrefix(nodeId, deriveExtenderNodeIdPrefix)
	default:
		return deriveNodeKey{}, false
	}
	id, err := server.ParseId(idString)
	if err != nil {
		return deriveNodeKey{}, false
	}
	return deriveNodeKey{nodeKind: nodeKind, id: id}, true
}

// The node kind of a pinger kind, false for a pinger kind that is not a node.
func derivePingerNodeKind(pingerKind int) (int, bool) {
	switch pingerKind {
	case model.NetworkPingPingerKindProvider:
		return model.DerivedLocationNodeKindProvider, true
	case model.NetworkPingPingerKindExtender:
		return model.DerivedLocationNodeKindExtender, true
	default:
		return 0, false
	}
}

// The window's pings as the solver takes them: one term per ordered pair, the
// nodes the terms name, and every party's attestation and refusal counts. The
// co-signed direct pings arrive from the cursors (mergeDeriveInputs); the
// relayed co-signatures and the refusals, a small share of the day, are then
// counted as one stream each delivers them. Not safe for concurrent use.
type deriveInputs struct {
	// ordered by source, then target
	terms []solve.Term
	// the party of every node: the sources and targets of the terms
	nodeKeys map[string]deriveNodeKey
	// every party's counts, a node or not: a refusal rate is over all of a
	// party's attestations, whoever its counterparts were
	refusals map[string]*solve.Refusals
	// the distinct peers a node of each kind was expected to measure (D26),
	// by node kind, 0 for a kind with no expectation (setExpectedPeers)
	nodeKindExpectedPeers map[int]int

	cosignedPings   int
	droppedPings    int
	refusalCount    int
	ignoredRefusals int
}

// A party's counts, created at zero.
func (self *deriveInputs) counts(nodeId string) *solve.Refusals {
	counts, ok := self.refusals[nodeId]
	if !ok {
		counts = &solve.Refusals{}
		self.refusals[nodeId] = counts
	}
	return counts
}

// Takes the co-signed pings of one pair that were relayed: attestations that
// were not refused, and not samples (§2.9).
func (self *deriveInputs) addRelayedCosigns(count *model.NetworkPingAttestationCount) {
	nodeKind, ok := derivePingerNodeKind(count.PingerKind)
	if !ok || count.Count <= 0 {
		return
	}
	source := deriveNodeId(nodeKind, count.PingerId)
	target := deriveNodeId(model.DerivedLocationNodeKindExtender, count.TargetExtenderId)
	self.counts(source).PingsAsPinger += count.Count
	self.counts(target).PingsAsTarget += count.Count
}

// Takes one refused ping (§5.5) as far as its reason is evidence: a refusal its
// target made (model.NetworkPingRefusalCountsAgainstTarget) and, when the
// target refused the claim itself, a refusal of its pinger's attestation
// (model.NetworkPingRefusalCountsAgainstPinger). A refusal with no reason, an
// acceptance whose co-signature did not verify, counts against the target
// alone, as connect means it to: the pinger's attestation was neither refused
// nor co-signed, so it is in neither of the pinger's counts. A pinger the
// target does not know and a probe refused for rate are evidence against no
// one, and count as a refusal or an attestation of neither party.
func (self *deriveInputs) addRefusal(refusal *model.NetworkPingRefusal) {
	nodeKind, ok := derivePingerNodeKind(refusal.PingerKind)
	if !ok || !model.NetworkPingRefusalCountsAgainstTarget(refusal.Reason) {
		self.ignoredRefusals += 1
		return
	}
	self.refusalCount += 1
	target := deriveNodeId(model.DerivedLocationNodeKindExtender, refusal.TargetExtenderId)
	refuser := self.counts(target)
	refuser.AsTarget += 1
	refuser.PingsAsTarget += 1
	if model.NetworkPingRefusalCountsAgainstPinger(refusal.Reason) {
		source := deriveNodeId(nodeKind, refusal.PingerId)
		pinger := self.counts(source)
		pinger.AsPinger += 1
		pinger.PingsAsPinger += 1
	}
}

// The extenders the terms name: the extenders a pinger could have sampled
// over the day.
func (self *deriveInputs) extenderNodes() int {
	extenders := 0
	for _, key := range self.nodeKeys {
		if key.nodeKind == model.DerivedLocationNodeKindExtender {
			extenders += 1
		}
	}
	return extenders
}

// Sets the peers each kind of node is expected to measure (GEOMAP §5.5,
// "coverage"; D26): the sample its pinger draws from the extenders it can
// see, which is every extender of the window but itself, up to the pinger's
// sample size. A source is then never marked down for sampling by design.
// Returns the two expectations.
func (self *deriveInputs) setExpectedPeers(jobSettings *DeriveLocationsSettings) (extenderPeers int, providerPeers int) {
	extenders := self.extenderNodes()
	extenderPeers = min(max(0, extenders-1), jobSettings.ExtenderPeerSampleSize)
	providerPeers = min(extenders, jobSettings.ProviderProbeSampleSize)
	self.nodeKindExpectedPeers = map[int]int{
		model.DerivedLocationNodeKindExtender: extenderPeers,
		model.DerivedLocationNodeKindProvider: providerPeers,
	}
	return extenderPeers, providerPeers
}

// The counts of every node, as the solver takes them.
func (self *deriveInputs) solverRefusals() map[string]solve.Refusals {
	refusals := make(map[string]solve.Refusals, len(self.nodeKeys))
	for nodeId := range self.nodeKeys {
		if counts, ok := self.refusals[nodeId]; ok {
			refusals[nodeId] = *counts
		}
	}
	return refusals
}

// What placed a genesis, for the summary and the tests.
type deriveGenesisSource int

const (
	deriveGenesisSourceActivation deriveGenesisSource = iota
	deriveGenesisSourceProbe
	deriveGenesisSourceConnection
	// the fallbacks for a node its live rows no longer place
	// (model/derive_location_genesis_fallback.go, B9): the lookup a
	// provider's ping report recorded, the country of a provider's
	// reliability row, and an extender's latest activation that placed it
	deriveGenesisSourceRecordedLookup
	deriveGenesisSourceLastCountry
	deriveGenesisSourceActivationHistory
)

// One node's genesis as the solver anchors it (§5.1).
type deriveGenesis struct {
	source   deriveGenesisSource
	level    solve.GenesisLevel
	position solve.LatLon
	radiusKm float64
	// lower case
	countryCode string
	// the genesis region, empty for a genesis placed only in its country; its
	// GeoNames id is the list's when the row has none
	region          string
	regionGeonameId uint32
	// the position is the region's or country's representative, not a place
	// of the node's own
	standIn bool
	// The genesis city in the place list, the place a derivation that does
	// not move the node beyond its genesis radius keeps (mapDerivedPosition):
	// the list's city for the row's GeoNames id, else the list's city nearest
	// the row's own coordinates in its country, for a row that predates the
	// ids. nil for a coarse genesis.
	place *geo.Place
	// the country a fresh egress probe observed the provider's exit in, lower
	// case, whatever the genesis was placed from; "" for an extender and for a
	// provider without a fresh probe
	probeCountryCode string
	// the network the node belongs to, nil when the rows that place it do not
	// say
	networkId *server.Id
}

// Whether the genesis places the node at no city of its own: a lookup that
// reached only a region or a country, or a city the job could place only at
// its region's or country's representative. Such a node is published at a
// city only when the pings fix it to a city's width
// (solve.Settings.PublishCoarseMaxUncertaintyKm).
func (self *deriveGenesis) coarse() bool {
	return self.level != solve.GenesisLevelCity || self.standIn
}

// The country a provider's derived place must be in to be listed (owner
// decision 2026-12-18, (d); controller derivedLocationRefusal), and whether
// the probe set it: a fresh probe's, else the lookup's, which is the genesis
// of a provider without a fresh probe. False for an extender, whose record
// carries its derived country under no listing rule
// (model.NetworkExtender.RecordCountryCode).
func (self *deriveGenesis) listingCountryCode(nodeKind int) (countryCode string, probed bool, ok bool) {
	if nodeKind != model.DerivedLocationNodeKindProvider {
		return "", false, false
	}
	if self.probeCountryCode != "" {
		return self.probeCountryCode, true, true
	}
	return self.countryCode, false, true
}

// The containment key of the genesis region (geo.ContainmentRegionKey), ""
// for a genesis placed only in its country.
func (self *deriveGenesis) regionKey() string {
	if self.region == "" {
		return ""
	}
	return geo.ContainmentRegionKey(self.countryCode, self.regionGeonameId, self.region)
}

// The containment key of the genesis country (geo.ContainmentCountryKey), ""
// for a genesis without one.
func (self *deriveGenesis) countryKey() string {
	if self.countryCode == "" {
		return ""
	}
	return geo.ContainmentCountryKey(self.countryCode)
}

// Reads the genesis of every node at once: the rows that place each node, and
// the location rows they name, in one query each.
func loadDeriveGeneses(
	ctx context.Context,
	nodeKeys map[string]deriveNodeKey,
	places *geo.Places,
	settings *solve.Settings,
	now time.Time,
) map[string]*deriveGenesis {
	extenderIds := []server.Id{}
	clientIds := []server.Id{}
	for _, key := range nodeKeys {
		switch key.nodeKind {
		case model.DerivedLocationNodeKindExtender:
			extenderIds = append(extenderIds, key.id)
		case model.DerivedLocationNodeKindProvider:
			clientIds = append(clientIds, key.id)
		}
	}
	activations := model.GetNetworkExtenderGeneses(ctx, extenderIds)
	probes := model.GetFreshProviderEgressLocations(ctx, clientIds, now.Add(-model.ProviderEgressLocationMaxAge))
	connections := model.GetConnectionGenesisLocations(ctx, clientIds)
	// A provider with neither a fresh probe nor a live connection has left
	// since it pinged, and a disconnect deletes its connection's lookup
	// within a minute while its pings stay a day (B9): the lookup its ping
	// report recorded, else the country its reliability row keeps.
	departedIds := []server.Id{}
	for _, clientId := range clientIds {
		_, probed := probes[clientId]
		_, connected := connections[clientId]
		if !probed && !connected {
			departedIds = append(departedIds, clientId)
		}
	}
	recordedLookups := model.GetRecordedPingerGeneses(ctx, departedIds)
	unrecordedIds := []server.Id{}
	for _, clientId := range departedIds {
		if _, ok := recordedLookups[clientId]; !ok {
			unrecordedIds = append(unrecordedIds, clientId)
		}
	}
	lastCountries := model.GetLastLookupCountryLocationIds(ctx, unrecordedIds)

	locationIds := []server.Id{}
	addLocationId := func(locationId *server.Id) {
		if locationId != nil {
			locationIds = append(locationIds, *locationId)
		}
	}
	for _, activation := range activations {
		addLocationId(activation.LocationId)
		addLocationId(activation.CityLocationId)
		addLocationId(activation.RegionLocationId)
		addLocationId(activation.CountryLocationId)
	}
	for _, probe := range probes {
		addLocationId(&probe.LocationId)
	}
	for _, connections := range []map[server.Id]*model.ConnectionGenesisLocation{connections, recordedLookups} {
		for _, connection := range connections {
			addLocationId(connection.GenesisLocationId)
			addLocationId(&connection.CityLocationId)
			addLocationId(&connection.RegionLocationId)
			addLocationId(&connection.CountryLocationId)
		}
	}
	for _, countryLocationId := range lastCountries {
		addLocationId(&countryLocationId)
	}
	slices.SortFunc(locationIds, func(a server.Id, b server.Id) int {
		return a.Cmp(b)
	})
	locationIds = slices.Compact(locationIds)

	resolver := &deriveGenesisResolver{
		places:          places,
		representatives: geo.NewRepresentatives(places),
		settings:        settings,
		locations:       model.GetLocations(ctx, locationIds),
	}
	geneses := map[string]*deriveGenesis{}
	for nodeId, key := range nodeKeys {
		var genesis *deriveGenesis
		var ok bool
		switch key.nodeKind {
		case model.DerivedLocationNodeKindExtender:
			activation := activations[key.id]
			genesis, ok = resolver.extenderGenesis(activation)
			if ok {
				genesis.networkId = &activation.NetworkId
			}
		case model.DerivedLocationNodeKindProvider:
			genesis, ok = resolver.providerGenesis(probes[key.id], connections[key.id])
			if probe := probes[key.id]; ok && probe != nil {
				genesis.probeCountryCode = strings.ToLower(probe.CountryCode)
			}
			if !ok {
				var lastCountryLocationId *server.Id
				if countryLocationId, found := lastCountries[key.id]; found {
					lastCountryLocationId = &countryLocationId
				}
				genesis, ok = resolver.departedProviderGenesis(recordedLookups[key.id], lastCountryLocationId)
			}
			for _, connection := range []*model.ConnectionGenesisLocation{recordedLookups[key.id], connections[key.id]} {
				if ok && connection != nil && connection.NetworkId != nil {
					genesis.networkId = connection.NetworkId
				}
			}
		}
		if ok {
			geneses[nodeId] = genesis
		}
	}
	return geneses
}

// Places a node's genesis from the rows that describe it. It reads no
// database: the rows are loaded first, for every node at once.
type deriveGenesisResolver struct {
	places          *geo.Places
	representatives *geo.Representatives
	settings        *solve.Settings
	locations       map[server.Id]*model.Location
}

// An extender's latest activation, as its directory row keeps it, anchored
// with its lookup's radius.
func (self *deriveGenesisResolver) extenderGenesis(activation *model.NetworkExtenderGenesis) (*deriveGenesis, bool) {
	if activation == nil {
		return nil, false
	}
	// location_id is the most precise row the lookup resolved to; the others
	// are its hierarchy, each null past the granularity the lookup reached
	var location *model.Location
	for _, locationId := range []*server.Id{
		activation.LocationId,
		activation.CityLocationId,
		activation.RegionLocationId,
		activation.CountryLocationId,
	} {
		if locationId == nil {
			continue
		}
		if found, ok := self.locations[*locationId]; ok {
			location = found
			break
		}
	}
	if location == nil {
		return nil, false
	}
	source := deriveGenesisSourceActivation
	if activation.FromActivationHistory {
		source = deriveGenesisSourceActivationHistory
	}
	return self.genesis(location, source, func(level solve.GenesisLevel) float64 {
		return self.settings.GenesisRadiusKm(deriveAccuracyKm(activation.AccuracyKm), level)
	})
}

// A provider's fresh egress probe, anchored with the probe's radius, else the
// location its connection's own lookup resolved to, anchored with the lookup's
// radius.
func (self *deriveGenesisResolver) providerGenesis(
	probe *model.ProviderEgressLocation,
	connection *model.ConnectionGenesisLocation,
) (*deriveGenesis, bool) {
	if probe != nil {
		if location, ok := self.locations[probe.LocationId]; ok {
			genesis, ok := self.genesis(location, deriveGenesisSourceProbe, func(solve.GenesisLevel) float64 {
				return self.settings.ProbedGenesisRadiusKm(probe.CityConfident)
			})
			if ok {
				return genesis, true
			}
		}
	}
	if connection == nil {
		return nil, false
	}
	return self.connectionGenesis(connection, deriveGenesisSourceConnection)
}

// A provider that has left since it pinged (B9): the lookup its ping report
// recorded beside its pings, anchored as its connection's would be, else the
// country its reliability row keeps, at the country's representative and the
// country's width -- only the country, since the row keeps where the provider
// was listed, which may be a derived place, and a derived place is only ever
// published in the provider's listed country.
func (self *deriveGenesisResolver) departedProviderGenesis(
	recorded *model.ConnectionGenesisLocation,
	lastCountryLocationId *server.Id,
) (*deriveGenesis, bool) {
	if recorded != nil {
		if genesis, ok := self.connectionGenesis(recorded, deriveGenesisSourceRecordedLookup); ok {
			return genesis, true
		}
	}
	if lastCountryLocationId == nil {
		return nil, false
	}
	location, ok := self.locations[*lastCountryLocationId]
	if !ok || location.CountryCode == "" {
		return nil, false
	}
	country := &model.Location{
		LocationId:        location.CountryLocationId,
		LocationType:      model.LocationTypeCountry,
		Country:           location.Country,
		CountryCode:       location.CountryCode,
		CountryLocationId: location.CountryLocationId,
		CountryGeonameId:  location.CountryGeonameId,
	}
	return self.genesis(country, deriveGenesisSourceLastCountry, func(level solve.GenesisLevel) float64 {
		return self.settings.GenesisRadiusKm(0, level)
	})
}

// The lookup a connection's location row keeps, or a report recorded from
// one, anchored with the lookup's radius.
func (self *deriveGenesisResolver) connectionGenesis(
	connection *model.ConnectionGenesisLocation,
	source deriveGenesisSource,
) (*deriveGenesis, bool) {
	var location *model.Location
	if connection.GenesisLocationId != nil {
		// The connection stores its genesis apart from where it is published.
		// When that row cannot be read the published columns are no
		// substitute: they may be a derived location, and a derivation must
		// never anchor to its own answer.
		location = self.locations[*connection.GenesisLocationId]
	} else {
		// a row written before the genesis column: the most precise location
		// it stores. A coarser location stores its coarsest id in the finer
		// columns (SetConnectionLocation), so the city column holds a city or
		// the country, and the region column a region or the country
		if city, ok := self.locations[connection.CityLocationId]; ok && city.LocationType == model.LocationTypeCity {
			location = city
		} else if region, ok := self.locations[connection.RegionLocationId]; ok && region.LocationType == model.LocationTypeRegion {
			location = region
		} else {
			location = self.locations[connection.CountryLocationId]
		}
	}
	if location == nil {
		return nil, false
	}
	return self.genesis(location, source, func(level solve.GenesisLevel) float64 {
		return self.settings.GenesisRadiusKm(deriveAccuracyKm(connection.AccuracyKm), level)
	})
}

// Places a location. A city is at its own coordinates, else at the place
// list's for its GeoNames id; anything coarser, or a city with neither, stands
// at its region's representative, else its country's, and is anchored at least
// as wide as that region's or country's cities spread: a lookup that could
// only place the node somewhere in the region is not evidence of where in it.
func (self *deriveGenesisResolver) genesis(
	location *model.Location,
	source deriveGenesisSource,
	radiusKm func(level solve.GenesisLevel) float64,
) (*deriveGenesis, bool) {
	level := solve.GenesisLevelCountry
	switch location.LocationType {
	case model.LocationTypeCity:
		level = solve.GenesisLevelCity
	case model.LocationTypeRegion:
		level = solve.GenesisLevelRegion
	}
	genesis := &deriveGenesis{
		source:      source,
		level:       level,
		countryCode: strings.ToLower(location.CountryCode),
	}
	if genesis.level != solve.GenesisLevelCountry && location.Region != "" {
		genesis.region = location.Region
		genesis.regionGeonameId = location.RegionGeonameId
		if genesis.regionGeonameId == 0 {
			// a row that predates the ids is keyed as the list keys its region
			genesis.regionGeonameId = self.places.RegionGeonameId(genesis.countryCode, location.Region)
		}
	}
	genesis.radiusKm = radiusKm(genesis.level)

	if genesis.level == solve.GenesisLevelCity {
		var listed *geo.Place
		if location.CityGeonameId != 0 {
			listed = self.places.CityByGeonameId(location.CityGeonameId)
		}
		// the mmdb gives 0,0 for unknown coordinates and the rows store that
		// as NULL, which reads back as 0,0
		if location.Latitude != 0 || location.Longitude != 0 {
			genesis.position = solve.LatLon{Latitude: location.Latitude, Longitude: location.Longitude}
			valid := -90 <= genesis.position.Latitude && genesis.position.Latitude <= 90 &&
				-180 <= genesis.position.Longitude && genesis.position.Longitude <= 180
			genesis.place = listed
			if valid && listed == nil {
				genesis.place, _ = self.places.NearestCity(genesis.position.Latitude, genesis.position.Longitude, genesis.countryCode)
			}
			return genesis, valid
		}
		if listed != nil {
			genesis.position = solve.LatLon{Latitude: listed.Latitude, Longitude: listed.Longitude}
			genesis.place = listed
			return genesis, true
		}
	}

	representative, ok := geo.Representative{}, false
	if genesis.region != "" {
		representative, ok = self.representatives.Region(genesis.countryCode, genesis.regionGeonameId, genesis.region)
	}
	if !ok {
		representative, ok = self.representatives.Country(genesis.countryCode)
	}
	if !ok {
		return nil, false
	}
	genesis.position = solve.LatLon{Latitude: representative.Place.Latitude, Longitude: representative.Place.Longitude}
	genesis.radiusKm = max(genesis.radiusKm, representative.SpreadKm)
	genesis.standIn = true
	return genesis, true
}

// A stored radius, 0 for none (Settings.GenesisRadiusKm).
func deriveAccuracyKm(accuracyKm *float32) float64 {
	if accuracyKm == nil {
		return 0
	}
	return float64(*accuracyKm)
}

// The place a derived point maps to (§6), and whether that place lies outside
// the genesis region or country. A crossing is not an error: the containment
// terms of §5.2 already made the solve pay for it, so one that survives is
// evidence -- of a wrong genesis, a bad k, or a colluding cluster -- and is
// counted and shown. The mapping refuses none; planDerivation publishes a
// provider's place only in the country the provider is listed in.
type deriveMapping struct {
	place *geo.Place
	// the place is the genesis's own, kept because the derived point lies
	// within the genesis radius of the genesis
	keptGenesis    bool
	crossedRegion  bool
	crossedCountry bool
}

// Maps a derived point to the nearest city anywhere; the genesis bias is the
// solve's, not the mapping's (D10). A point within the genesis radius of a
// genesis placed at a city of its own keeps that city: the lookup already
// allowed the node to be anywhere that close, so a shift inside it is no move,
// and the nearest list city to the shifted point would only relabel the node
// (a lookup's coordinate is rarely its list city's, and a fraction of a km
// can change which city is nearest).
func mapDerivedPosition(position solve.LatLon, genesis *deriveGenesis, places *geo.Places) (*deriveMapping, bool) {
	if genesis.place != nil && !genesis.coarse() && solve.DistanceKm(genesis.position, position) <= genesis.radiusKm {
		return &deriveMapping{
			place:       genesis.place,
			keptGenesis: true,
		}, true
	}
	place, _ := places.NearestCity(position.Latitude, position.Longitude, "")
	if place == nil {
		return nil, false
	}
	mapping := &deriveMapping{
		place:          place,
		crossedCountry: place.CountryCode != genesis.countryCode,
	}
	// A genesis placed only in its country has no region to leave but by
	// leaving the country. A place is in the genesis region by the same
	// GeoNames id when both have one, as the list knows its regions' ids,
	// else by the same name, the key a region filed under no subdivision goes
	// by.
	sameRegion := func() bool {
		placeRegionGeonameId := places.RegionGeonameId(place.CountryCode, place.Region)
		if genesis.regionGeonameId != 0 && placeRegionGeonameId != 0 {
			return genesis.regionGeonameId == placeRegionGeonameId
		}
		return genesis.region == place.Region
	}
	mapping.crossedRegion = mapping.crossedCountry || (genesis.region != "" && !sameRegion())
	return mapping, true
}

// The longitude from `from` to `to` the short way round, in [-180, 180): a
// correction across the antimeridian is a few degrees, not nearly 360.
func deriveLongitudeDelta(from float64, to float64) float64 {
	delta := math.Mod(to-from+180, 360)
	if delta < 0 {
		delta += 360
	}
	return delta - 180
}

// One node to publish, before its place has a location row.
type derivePublication struct {
	key        deriveNodeKey
	genesis    *deriveGenesis
	nodeResult *solve.NodeResult
	mapping    *deriveMapping
}

// The published row, at the place's location row.
func (self *derivePublication) derivedLocation(location *model.Location, now time.Time) *model.DerivedLocation {
	position := self.nodeResult.Position
	return &model.DerivedLocation{
		NodeKind:          self.key.nodeKind,
		NodeId:            self.key.id,
		GenesisLatitude:   self.genesis.position.Latitude,
		GenesisLongitude:  self.genesis.position.Longitude,
		GenesisAccuracyKm: float32(self.genesis.radiusKm),
		DeltaLatitude:     position.Latitude - self.genesis.position.Latitude,
		DeltaLongitude:    deriveLongitudeDelta(self.genesis.position.Longitude, position.Longitude),
		Latitude:          position.Latitude,
		Longitude:         position.Longitude,
		PingCount:         self.nodeResult.PingCount,
		PeerCount:         self.nodeResult.PeerCount,
		ResidualKm:        float32(self.nodeResult.ResidualKm),
		Reputation:        float32(self.nodeResult.Q),
		CrossedRegion:     self.mapping.crossedRegion,
		CrossedCountry:    self.mapping.crossedCountry,
		LocationId:        location.LocationId,
		CityLocationId:    location.CityLocationId,
		RegionLocationId:  location.RegionLocationId,
		CountryLocationId: location.CountryLocationId,
		UpdateTime:        now,
	}
}

// A publishable provider the country gate kept at its genesis: its place is
// in another country than the one it is listed in, a fresh probe's when
// probed, else its lookup's.
type deriveCountryRefusal struct {
	nodeId string
	place  *geo.Place
	// lower case
	listingCountryCode string
	probed             bool
}

// One derivation's answer before anything is stored.
type derivePlan struct {
	nodes        []solve.Node
	result       *solve.Result
	publications []*derivePublication
	// publishable nodes whose point maps to no place
	unmapped int
	// publishable nodes whose genesis placed them at no city of their own and
	// whose post-solve uncertainty is not under a city's width
	coarseUncertain int
	// publishable providers whose place contradicts the country they are
	// listed in: a fresh probe's, or without one the lookup's
	countryRefusals []*deriveCountryRefusal
	// nodes that have a genesis, by kind, and those that stand in
	providerNodes  int
	extenderNodes  int
	standInGeneses int
	nodesSeen      int
	// the nodes placed by a fallback, by source (B9)
	recordedLookupGeneses    int
	lastCountryGeneses       int
	activationHistoryGeneses int
}

// Solves the nodes that have a genesis on the window's terms, each warm
// started from the position its previous row holds, and maps every
// publishable one (§5.4). It reads no database.
func planDerivation(
	inputs *deriveInputs,
	geneses map[string]*deriveGenesis,
	previousDerivedLocations map[string]*model.DerivedLocation,
	places *geo.Places,
	settings *solve.Settings,
) *derivePlan {
	plan := &derivePlan{
		nodesSeen: len(inputs.nodeKeys),
	}
	nodeIds := make([]string, 0, len(inputs.nodeKeys))
	for nodeId := range inputs.nodeKeys {
		nodeIds = append(nodeIds, nodeId)
	}
	slices.Sort(nodeIds)
	for _, nodeId := range nodeIds {
		genesis, ok := geneses[nodeId]
		if !ok {
			continue
		}
		key := inputs.nodeKeys[nodeId]
		node := solve.Node{
			Id:            nodeId,
			Genesis:       genesis.position,
			RadiusKm:      genesis.radiusKm,
			RegionKey:     genesis.regionKey(),
			CountryKey:    genesis.countryKey(),
			ExpectedPeers: inputs.nodeKindExpectedPeers[key.nodeKind],
		}
		if previousDerivedLocation, ok := previousDerivedLocations[nodeId]; ok {
			// start from where the last derivation put the node, whatever
			// genesis it was solved from then
			node.PreviousCorrection = solve.OffsetBetween(
				genesis.position,
				solve.LatLon{Latitude: previousDerivedLocation.Latitude, Longitude: previousDerivedLocation.Longitude},
			)
		}
		plan.nodes = append(plan.nodes, node)
		switch key.nodeKind {
		case model.DerivedLocationNodeKindProvider:
			plan.providerNodes += 1
		case model.DerivedLocationNodeKindExtender:
			plan.extenderNodes += 1
		}
		if genesis.standIn {
			plan.standInGeneses += 1
		}
		switch genesis.source {
		case deriveGenesisSourceRecordedLookup:
			plan.recordedLookupGeneses += 1
		case deriveGenesisSourceLastCountry:
			plan.lastCountryGeneses += 1
		case deriveGenesisSourceActivationHistory:
			plan.activationHistoryGeneses += 1
		}
	}

	plan.result = solve.Solve(
		plan.nodes,
		inputs.terms,
		inputs.solverRefusals(),
		geo.NewPlaceContainment(places),
		settings,
	)
	for i := range plan.result.Nodes {
		nodeResult := &plan.result.Nodes[i]
		if !solve.Publishable(nodeResult, settings) {
			continue
		}
		genesis := geneses[nodeResult.Id]
		key := inputs.nodeKeys[nodeResult.Id]
		// A genesis that placed the node only in a region or a country is
		// published at a city only when the pings fix the node to a city's
		// width. Otherwise the nearest city to its point is false precision:
		// a coarse genesis is the weakest anchor, so the point goes wherever
		// the pings pull it, and with round trips read as distances that has
		// listed country-level providers in border towns hundreds of km from
		// anywhere their lookup said. The node keeps its genesis region or
		// country.
		if genesis.coarse() && !(nodeResult.UncertaintyKm < settings.PublishCoarseMaxUncertaintyKm) {
			plan.coarseUncertain += 1
			continue
		}
		mapping, ok := mapDerivedPosition(nodeResult.Position, genesis, places)
		if !ok {
			plan.unmapped += 1
			continue
		}
		// One more gate for a provider (§5.4 as amended by §10.3), the
		// listing's own rule (controller derivedLocationRefusal): a place in a
		// country other than the one a fresh egress probe watched the exit
		// leave from, or without a fresh probe the one its lookup placed it
		// in, is not published. Without a derivation a fresh probe or the
		// lookup is where the provider is listed (§6), and the listing refuses
		// a derived place in another country, so publishing one would only
		// have the listing refuse it at every connect while the row counted as
		// published. The probe is evidence of where the traffic exits; the
		// pings, of where the device sits. Where they disagree on the country,
		// the listing keeps the genesis, and the ranking gate stays the
		// backstop.
		if listingCountryCode, probed, ok := genesis.listingCountryCode(key.nodeKind); ok &&
			strings.ToLower(mapping.place.CountryCode) != listingCountryCode {
			plan.countryRefusals = append(plan.countryRefusals, &deriveCountryRefusal{
				nodeId:             nodeResult.Id,
				place:              mapping.place,
				listingCountryCode: listingCountryCode,
				probed:             probed,
			})
			continue
		}
		plan.publications = append(plan.publications, &derivePublication{
			key:        key,
			genesis:    genesis,
			nodeResult: nodeResult,
			mapping:    mapping,
		})
	}
	return plan
}

// The plan's part of the result; the caller adds what storing it did, and
// counts the published rows, which are the publications that also found a
// location row.
func (self *derivePlan) summary(inputs *deriveInputs) *DeriveLocationsResult {
	refusedProbeCountry := 0
	refusedLookupCountry := 0
	for _, refusal := range self.countryRefusals {
		if refusal.probed {
			refusedProbeCountry += 1
		} else {
			refusedLookupCountry += 1
		}
	}
	return &DeriveLocationsResult{
		CosignedPings:       inputs.cosignedPings,
		DroppedPings:        inputs.droppedPings,
		Refusals:            inputs.refusalCount,
		IgnoredRefusals:     inputs.ignoredRefusals,
		NodesSeen:           self.nodesSeen,
		Nodes:               len(self.result.Nodes),
		ProviderNodes:       self.providerNodes,
		ExtenderNodes:       self.extenderNodes,
		NodesWithoutGenesis: self.nodesSeen - len(self.nodes),
		StandInGeneses:      self.standInGeneses,
		// the fallbacks (B9)
		RecordedLookupGeneses:    self.recordedLookupGeneses,
		LastCountryGeneses:       self.lastCountryGeneses,
		ActivationHistoryGeneses: self.activationHistoryGeneses,
		Terms:                    self.result.TermCount,
		DroppedTerms:             self.result.DroppedTermCount,
		DroppedFarTerms:          self.result.DroppedFarTermCount,
		ExcludedSources:          len(self.result.Excluded),
		Unmapped:                 self.unmapped,
		RefusedProbeCountry:      refusedProbeCountry,
		// the listing's rule for an unprobed provider, and the coarse gate
		RefusedLookupCountry:   refusedLookupCountry,
		RefusedCoarseUncertain: self.coarseUncertain,
		PublishRefusals:        self.result.PublishRefusals,
		ResidualKm:             self.result.ResidualKm,
		GenesisResidualKm:      self.result.GenesisResidualKm,
		Sweeps:                 self.result.Sweeps,
		Converged:              self.result.Converged,
		Stagnated:              self.result.Stagnated,
	}
}
