// Observes selection intent and the exact empty-result boundary without target
// identities, extra storage reads, or changing provider eligibility.
package model

import (
	"context"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/privateprovidercapture"
)

var findProviders2SelectionOutcomes = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_selection_outcomes_total",
	Help: "Request-local provider-selection outcomes by fixed intent and terminal explanation; no target or caller identifiers",
}, []string{"target_kind", "request_class", "ip_family", "rank_mode", "outcome", "reason"})

var findProviders2StageSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name: "urnetwork_findproviders2_stage_seconds", Help: "Provider-selection stage residence, including failed and canceled work",
	Buckets: prometheus.DefBuckets,
}, []string{"stage"})

var findProviders2StageInflight = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_findproviders2_stage_inflight", Help: "Provider-selection requests currently inside each fixed stage",
}, []string{"stage"})

var findProviders2SelectionSchema = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "urnetwork_findproviders2_selection_schema_version", Help: "Fixed selection-diagnostic schema supported by this process",
})

var findProviders2NativeSourceOutcomes = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_findproviders2_native_source_outcomes_total",
	Help: "Visited native bucket outcomes after request filters; unavailable is degraded priority, never proven exhaustion, even when online fallback fills the response",
}, []string{"rank_mode", "source", "outcome"})

var findProviders2NativeSourceSchema = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "urnetwork_findproviders2_native_source_schema_version",
	Help: "Fixed native-source diagnostic schema supported even before the first provider request",
})

// Registers the schema even on a process with no requests; quiet and old
// producers remain distinguishable without a sentinel customer request.
func init() {
	findProviders2SelectionSchema.Set(4)
	findProviders2NativeSourceSchema.Set(1)
	prometheus.MustRegister(findProviders2SelectionOutcomes, findProviders2StageSeconds, findProviders2StageInflight, findProviders2SelectionSchema, findProviders2NativeSourceOutcomes, findProviders2NativeSourceSchema)
}

// Counts local observations of the pages actually requested, not unique fleet
// providers. Alternate-mode pages can overlap; only zero/nonzero is causal.
type findProviders2LoadObservation struct {
	missingTargets int
	missingPages   int
	privateCapture *privateprovidercapture.Recorder
	privateSource  string
	missingGroup   *findProviders2MissingGroup
	// rows a modern-only traversal left unread because their pages hold no
	// modern provider (network_client_score_modern.go): refused by
	// capability without a read
	unreadNonModernRows int
	// the traversals the request opened, of every level
	cursors []*clientScoreCursor
}

func (self *findProviders2LoadObservation) addCursor(cursor *clientScoreCursor) {
	if self != nil {
		self.cursors = append(self.cursors, cursor)
	}
}

// Whether every traversal the request opened read all of its pages. One that
// ended at its row allowance did not, and proves nothing of what it left.
func (self *findProviders2LoadObservation) everyPageRead() bool {
	for _, cursor := range self.cursors {
		if !cursor.everyPageRead() {
			return false
		}
	}
	return true
}

// The pools actually offered to positive-quota answer draws in one location
// attempt. Keep their existing maps until the level finishes. A later live
// verdict can revoke a candidate from every pool, including earlier phases.
type findProviders2DrawPool struct {
	scores  map[server.Id]*ClientScore
	quality bool
}

type findProviders2DrawPools []findProviders2DrawPool

func (self *findProviders2DrawPools) record(scores map[server.Id]*ClientScore, quota int, mode RankMode) {
	if quota > 0 && len(scores) > 0 {
		*self = append(*self, findProviders2DrawPool{scores: scores, quality: mode == RankModeQuality})
	}
}

// Called only for an empty answer. A Quality-only refusal revokes that
// native admission; it does not revoke a separately admitted Online draw.
func (self findProviders2DrawPools) hasSurvivor(hard, offline, incapable, quality map[server.Id]bool) bool {
	for _, pool := range self {
		for id := range pool.scores {
			if !hard[id] && !offline[id] && !incapable[id] && !(pool.quality && quality[id]) {
				return true
			}
		}
	}
	return false
}

// Owned by one request. No identity map or observation state outlives it.
type findProviders2SelectionObservation struct {
	args                 *FindProviders2Args
	targetKind           string
	targetCountry        string // the one country every location spec resolves to, "" otherwise
	fallbackLevel        string // the region or country level the location fallback answered from, "" otherwise
	climbedPastExcluded  bool   // the location fallback left a level the request's own ExcludeClientIds emptied
	requestClass         string
	rankMode             string
	stage                string
	stageStarted         time.Time
	outcome              string
	reason               string
	discovery            bool
	directRequested      bool
	backfillUnavailable  bool
	loaded               int
	passedRequestFilters bool
	drawable             bool
	dropped              [5]int
	explicitSources      uint8
	// a target the request read holds an exit of the request's
	// ExcludeDestinations, whatever rule refused it (noteDestinations)
	destinationRead      bool
	requestedCount       int
	discoveryReturned    int
	explicitReturned     int
	primaryClientScores  map[server.Id]*ClientScore
	backfillClientScores map[server.Id]*ClientScore
	load                 findProviders2LoadObservation
	privateStarted       time.Time
	privateGroupCount    int
	// the answer holds a provider the online fallback drew: the requested
	// and the other bucket answered nothing for its pool
	onlineFallback bool
}

// Captures only bounded request intent; resolving target types later reuses
// metadata the selector already loaded rather than starting a new query.
func newFindProviders2SelectionObservation(args *FindProviders2Args) *findProviders2SelectionObservation {
	rankMode := args.RankMode
	if rankMode == "" {
		rankMode = RankModeQuality
	} else if rankMode != RankModeQuality && rankMode != RankModeSpeed && rankMode != RankModeOnline {
		rankMode = "unknown"
	}
	requestClass := "default_minimum"
	if args.ForceMinimum {
		requestClass = "forced_minimum"
	} else if args.ForceCount {
		switch {
		case args.Count <= 0:
			requestClass = "count_zero"
		case args.Count <= 2:
			requestClass = "count_small"
		default:
			requestClass = "count_positive"
		}
	}
	observation := &findProviders2SelectionObservation{
		args: args, targetKind: findProviders2TargetKind(args, nil, nil), requestClass: requestClass, rankMode: rankMode,
	}
	for _, spec := range args.Specs {
		if spec != nil && spec.ClientId != nil {
			observation.directRequested = true
		}
	}
	observation.enter("validate")
	return observation
}

// Uses fixed target types only. Missing/legacy directory entries stay unknown;
// a caller's country is never substituted for the requested target's kind.
func findProviders2TargetKind(args *FindProviders2Args, countries map[string]server.Id, directory map[server.Id]*locationDirectoryEntry) string {
	kind := "none"
	add := func(next string) {
		if kind == "none" {
			kind = next
		} else if kind != next {
			kind = "mixed"
		}
	}
	for _, spec := range args.Specs {
		if spec == nil {
			continue
		}
		if spec.LocationId != nil {
			next := "location_unknown"
			if entry := directory[*spec.LocationId]; entry != nil {
				switch entry.LocationType {
				case LocationTypeCountry, LocationTypeRegion, LocationTypeCity:
					next = entry.LocationType
				}
			}
			if next == "location_unknown" {
				for _, countryId := range countries {
					if countryId == *spec.LocationId {
						next = "country"
						break
					}
				}
			}
			add(next)
		}
		if spec.LocationGroupId != nil {
			add("group")
		}
		if spec.BestAvailable {
			add("best_available")
		}
		if spec.ClientId != nil {
			add("direct")
		}
	}
	return kind
}

// The lowercase code of the one country every spec's location belongs to,
// through the directory or, for a legacy entry, the country list; "" when the
// specs name none, two countries, a group or the best available exits, or a
// location neither resolves.
func findProviders2TargetCountry(args *FindProviders2Args, countries map[string]server.Id, directory map[server.Id]*locationDirectoryEntry) string {
	country := ""
	for _, spec := range args.Specs {
		if spec == nil {
			continue
		}
		if spec.LocationGroupId != nil || spec.BestAvailable {
			return ""
		}
		if spec.LocationId == nil {
			continue
		}
		next := ""
		if entry := directory[*spec.LocationId]; entry != nil {
			next = strings.ToLower(entry.CountryCode)
		} else {
			for code, countryId := range countries {
				if countryId == *spec.LocationId {
					next = code
					break
				}
			}
		}
		if next == "" || (country != "" && next != country) {
			return ""
		}
		country = next
	}
	return country
}

// Ends the previous stage before starting the next; each request owns exactly
// one inflight increment, which finish also releases on error or panic.
func (self *findProviders2SelectionObservation) enter(stage string) {
	if self.stage != "" {
		findProviders2StageInflight.WithLabelValues(self.stage).Dec()
		findProviders2StageSeconds.WithLabelValues(self.stage).Observe(time.Since(self.stageStarted).Seconds())
	}
	self.stage, self.stageStarted = stage, time.Now()
	findProviders2StageInflight.WithLabelValues(stage).Inc()
}

// One fixed outcome for each native tier the request actually visits. A
// successful online answer must not hide a native publication/read failure.
func (self *findProviders2SelectionObservation) nativeSource(mode RankMode, backfill bool, outcome string) {
	if mode != RankModeQuality && mode != RankModeSpeed {
		mode = "unknown"
	}
	source := "primary"
	if backfill {
		source = "alternate"
	}
	findProviders2NativeSourceOutcomes.WithLabelValues(mode, source, outcome).Inc()
}

// Explains the earliest proven zero boundary. Missing cache evidence is not
// proof of missing providers, and a filter-empty sample is not fleet scarcity.
func (self *findProviders2SelectionObservation) complete(resultCount int) {
	self.outcome, self.reason = "zero", "unclassified_zero"
	switch {
	case 0 < resultCount:
		self.outcome = "nonempty"
		switch {
		case self.onlineFallback:
			// whatever its size: neither native bucket answered, and its
			// discovered providers are online members drawn uniformly
			self.reason = "online_fallback"
		case 10 <= resultCount:
			self.reason = "returned_10_plus"
		case 3 <= resultCount:
			self.reason = "returned_3_9"
		case !self.discovery:
			self.reason = "returned_small_direct"
		case 0 < self.explicitReturned:
			self.reason = "returned_small_mixed_direct"
		case self.requestedCount <= self.discoveryReturned:
			self.reason = "returned_small_requested"
		case self.backfillUnavailable || 0 < self.load.missingPages || 0 < self.load.missingTargets:
			self.reason = "returned_small_cache_unknown"
		default:
			// Both independently sampled modes can contain the same provider.
			// Count their filtered union without another map or storage read.
			eligibleCount := len(self.primaryClientScores)
			for clientId := range self.backfillClientScores {
				if _, ok := self.primaryClientScores[clientId]; !ok {
					eligibleCount++
				}
			}
			if self.discoveryReturned < eligibleCount {
				self.reason = "returned_small_eligible"
			} else if reason := self.filterReason(); reason != "unclassified_zero" {
				self.reason = "returned_small_" + reason
			} else if 0 < self.load.unreadNonModernRows {
				self.reason = "returned_small_filtered_capability"
			} else {
				self.reason = "returned_small_sample"
			}
		}
	case self.discovery && self.args.ForceCount && self.args.Count <= 0:
		self.reason = "intentional_zero"
	case !self.discovery && self.directRequested:
		self.reason = "direct_excluded"
	case self.targetKind == "none":
		self.reason = "no_specs"
	case !self.discovery:
		self.reason = "unresolved_target"
	case 0 < self.load.missingPages:
		self.reason = "cache_page_gap"
	case 0 < self.load.missingTargets:
		self.reason = "cache_missing"
	case self.backfillUnavailable:
		self.reason = "backfill_unavailable"
	case self.loaded == 0 && 0 < self.load.unreadNonModernRows:
		// a modern-only request whose targets hold no modern page
		self.reason = "filtered_capability"
	case self.loaded == 0:
		self.reason = "cache_empty"
	case self.passedRequestFilters && self.rankMode == "unknown":
		self.reason = "unsupported_rank"
	case self.drawable:
		self.reason = "drawable_not_selected"
	case self.passedRequestFilters:
		self.reason = "no_drawable_candidates"
	default:
		self.reason = self.filterReason()
	}
}

// The target kind the answer came from: the requested kind, or the level the
// location fallback climbed to (network_client_location_fallback.go). A
// climbed empty answer read its target's country, or its region when the
// climb ended there, last, so it is explained by that level's supply, not by
// the narrow target the request named. A climb over targets in more than one
// country keeps the requested kind, since no one country's supply explains it.
// So does a climb past a level the request's own exclusions emptied: they
// explain the answer, whatever the level it ended at.
func (self *findProviders2SelectionObservation) answeredTargetKind() string {
	if self.fallbackLevel != "" && !self.climbedPastExcluded && clientScoreSupplyCountry(self.targetCountry) {
		return self.fallbackLevel
	}
	return self.targetKind
}

// Whether every target the request has read was published without an
// admitted provider: the cache_empty boundary of complete, known before the
// answer is. A missing or partial cache, an unavailable source and a
// modern-only read that left rows unread are not proof of empty supply, and
// a target whose admitted providers the request's filters removed was not
// empty.
func (self *findProviders2SelectionObservation) targetsWithoutSupply() bool {
	return self.loaded == 0 &&
		self.load.missingPages == 0 &&
		self.load.missingTargets == 0 &&
		!self.backfillUnavailable &&
		self.load.unreadNonModernRows == 0
}

// Whether the request's own ExcludeClientIds removed every candidate of the
// targets it has read, the filtered_client_ids boundary of complete with the
// proof the climb needs: every page of the targets was read, so no candidate
// was passed over. A candidate ExcludeDestinations removed is not such a one,
// since the asking window may hold that exit, nor is one any other filter
// removed. Targets published without a candidate, read before or beside them,
// change nothing.
func (self *findProviders2SelectionObservation) targetsExcluded() bool {
	return 0 < self.loaded &&
		self.load.missingPages == 0 &&
		self.load.missingTargets == 0 &&
		!self.backfillUnavailable &&
		!self.passedRequestFilters &&
		self.filterReason() == "filtered_client_ids" &&
		self.load.everyPageRead()
}

// Notes an exit of the request's ExcludeDestinations among the candidates just
// read. It runs before any rule removes one: a held exit is refused as often for
// its address family, a hard exclusion or a capability as for the exclusion
// itself, and dropped and explicitSources keep the first refusal alone.
func (self *findProviders2SelectionObservation) noteDestinations(clientScores map[server.Id]*ClientScore, excludedClientIds map[server.Id]uint8) {
	if self.destinationRead {
		return
	}
	for clientId, sources := range excludedClientIds {
		if sources&2 != 0 && clientScores[clientId] != nil {
			self.destinationRead = true
			return
		}
	}
}

// Whether the targets the request has read hold providers and none can serve
// it: each was refused, by the modern rule without a read, or by a hard
// exclusion, network access, the address family, a capability or the
// request's ExcludeClientIds, and every page was read. One of its
// ExcludeDestinations may be an exit the asking window holds, so the target
// serves the client already, whatever rule refuses that exit to this request.
func (self *findProviders2SelectionObservation) targetsUnusable() bool {
	refused := self.load.unreadNonModernRows
	for _, dropped := range self.dropped {
		refused += dropped
	}
	return 0 < refused &&
		!self.destinationRead &&
		self.load.missingPages == 0 &&
		self.load.missingTargets == 0 &&
		!self.backfillUnavailable &&
		!self.passedRequestFilters &&
		self.load.everyPageRead()
}

// Why the location fallback leaves the targets the request has read for the
// level above them, or "" when it stays. answeredCount is how many providers
// the request has: a named one its target holds counts among the refused, as
// it is not drawn again, and is an answer from the target.
func (self *findProviders2SelectionObservation) climbCause(answeredCount int) string {
	switch {
	case self.targetsWithoutSupply():
		return findProviders2LocationFallbackNoSupply
	case self.targetsExcluded():
		return findProviders2LocationFallbackExcluded
	case answeredCount == 0 && self.targetsUnusable():
		return findProviders2LocationFallbackUnusable
	default:
		return ""
	}
}

// Classifies actual removed candidates, not the presence of an exclusion
// field. Destination tails may be live-window refills; neither field proves
// the client's current health or why it excluded a provider.
func (self *findProviders2SelectionObservation) filterReason() string {
	explicitReason := "filtered_explicit"
	switch self.explicitSources {
	case 1:
		explicitReason = "filtered_client_ids"
	case 2:
		explicitReason = "filtered_destinations"
	case 3:
		explicitReason = "filtered_explicit_mixed"
	}
	reason := "unclassified_zero"
	for i, next := range [5]string{"filtered_hard", "filtered_network", "filtered_family", explicitReason, "filtered_capability"} {
		if self.dropped[i] == 0 {
			continue
		}
		if reason != "unclassified_zero" {
			return "filtered_mixed"
		}
		reason = next
	}
	return reason
}

// Runs for every exit, including canceled/failed requests omitted by the
// legacy completed-list metric. Arbitrary errors never become label values.
func (self *findProviders2SelectionObservation) finish(ctx context.Context) {
	findProviders2StageInflight.WithLabelValues(self.stage).Dec()
	findProviders2StageSeconds.WithLabelValues(self.stage).Observe(time.Since(self.stageStarted).Seconds())
	if self.outcome == "" {
		self.outcome, self.reason = "error", self.stage
		if ctx.Err() != nil {
			self.outcome = "canceled"
		}
	}
	findProviders2SelectionOutcomes.WithLabelValues(self.targetKind, self.requestClass, findProviders2OutcomeIpFamily(self.args.IpFamily), self.rankMode, self.outcome, self.reason).Inc()
	self.finishPrivateCapture(ctx)
}
