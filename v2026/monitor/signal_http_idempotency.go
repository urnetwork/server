package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Signal http-idempotency implements SIGNALS.md §25.6. A POST route that opts
// in to idempotency keys (router.Idempotent; the table of idempotent routes,
// routeidempotency, owner 2026-12-10) runs a keyed request at most once per
// caller and key, and answers its repeats with the first answer, from a record
// in the route's store: Redis, which a request runs without when it is
// unavailable, or Postgres, which refuses with 503 then. Every process that
// serves such a route counts its keyed requests by what the record did
// (urnetwork_http_idempotency_requests_total{store,route,result}), each result
// created at zero when the route opts in.
//
// The signal reads the counts of every route the processes export in one
// Mimir evaluation, with no route set of its own, and raises each class at
// most once for the environment, naming the worst routes in its evidence:
// requests that ran without a working record, refusals because the store was
// unavailable, repeats answered in progress, keys clients misused, final
// answers recorded without their body, and repeats answered that their
// outcome is unknown. Missing, partial or stale counts are unobservable, never
// a measured zero, and so is a result the router counts that the signal does
// not know. Only route ids and counts leave Mimir.
func NewHttpIdempotencySignal() Signal {
	return NewHttpIdempotencySignalWithSettings(DefaultHttpIdempotencySignalSettings())
}

// The signal with explicit thresholds.
func NewHttpIdempotencySignalWithSettings(settings *HttpIdempotencySignalSettings) Signal {
	return &signalAdapter{
		number: "25.6", key: "http-idempotency", name: "API idempotency keys",
		probe: httpIdempotencyProbe{settings: settings},
	}
}

// The probe id of every finding.
const httpIdempotencyProbeId = "mimir/http-idempotency"

// The windows and lines of SIGNALS.md §25.6. The lines are proposals for the
// owner (2026-12-10). Every count is a route's, in requests, summed over every
// process that serves it; a share is a fraction of 1. A cadence or window
// under a minute, a window or QueryTimeout not in whole seconds, LongRange
// under Range, a share outside (0, 1], a response bound over
// mimirShellResponseMaxBytes, or any other field that is not positive
// (ClockSkew may be zero) is an invalid policy (valid): the signal reads
// nothing and reports unobservable.
type HttpIdempotencySignalSettings struct {
	// How often the signal runs.
	Cadence time.Duration
	// The window of the store, unavailable and in-progress reads: long enough
	// that a route with a few keyed requests a minute holds a share, short
	// enough that a store outage shows within two cadences.
	Range time.Duration
	// The window of the rare events, misused keys, answers recorded without
	// their body and outcomes unknown, which a client bug, one large answer or
	// one process that dies mid-request makes a few times an hour. At least
	// Range.
	LongRange time.Duration
	// A route's requests that ran without a working record (unrecorded,
	// record_failed and release_failed) in Range, as a share of those that ran
	// (claimed and unrecorded), and the fewest that count. Healthy is near
	// zero: each store call is bounded by StoreTimeout and fails only when the
	// store does.
	StoreFailureShare   float64
	StoreFailureMinimum float64
	// A route's requests refused 503 because its store was unavailable, in
	// Range. Each one is a customer's request that ran nothing.
	UnavailableMinimum float64
	// A route's repeats answered 409 in progress in Range, as a share of its
	// claims, and the fewest that count. A repeat is a client resend after a
	// lost answer, and one that finds its first copy still running after
	// PendingWaitTimeout (2 s) is rare.
	InProgressShare   float64
	InProgressMinimum float64
	// A route's requests refused for a key that named another request or was
	// invalid, in LongRange. Either is a client bug.
	KeyMisuseMinimum float64
	// A route's final answers recorded without their body, in LongRange.
	NotRetainedMinimum float64
	// A route's repeats answered 409 outcome unknown in LongRange: a Postgres
	// claim whose holder ended without an answer, which may have committed.
	// Each one is a customer's operation that failed without knowing whether
	// it took effect.
	OutcomeUnknownMinimum float64
	// The most routes an alert names.
	WorstRouteCount int
	// The most (route, store) pairs a read takes. More is a label set the
	// router does not make, and the read is unobservable.
	MaxRouteCount int
	// A route whose newest sample is older than this is stale. Processes push
	// every 15 seconds.
	Freshness time.Duration
	// How far ahead of the monitor's clock a sample may be. Zero allows none.
	ClockSkew time.Duration
	// Bounds the loopback Mimir query: its time, in whole seconds, and its
	// answer, at most mimirShellResponseMaxBytes.
	QueryTimeout         time.Duration
	MaxResponseByteCount int
}

// The defaults of SIGNALS.md §25.6. A new instance on every call.
func DefaultHttpIdempotencySignalSettings() *HttpIdempotencySignalSettings {
	return &HttpIdempotencySignalSettings{
		Cadence:             5 * time.Minute,
		Range:               15 * time.Minute,
		LongRange:           time.Hour,
		StoreFailureShare:   0.01,
		StoreFailureMinimum: 5,
		UnavailableMinimum:  1,
		InProgressShare:     0.02,
		InProgressMinimum:   10,
		KeyMisuseMinimum:    10,
		NotRetainedMinimum:  1,
		// healthy is zero: it takes a process that dies, or a record that
		// fails, while it runs a money request
		OutcomeUnknownMinimum: 1,
		WorstRouteCount:       3,
		// today three routes opt in; every group of the rollout adds some
		MaxRouteCount: 256,
		// eight missed pushes
		Freshness:            2 * time.Minute,
		ClockSkew:            30 * time.Second,
		QueryTimeout:         15 * time.Second,
		MaxResponseByteCount: 4 * 1024 * 1024,
	}
}

// Whether every window and line can be read: an invalid policy reads nothing
// and is unobservable.
func (self *HttpIdempotencySignalSettings) valid() bool {
	return self != nil && time.Minute <= self.Cadence &&
		time.Minute <= self.Range && self.Range%time.Second == 0 &&
		self.Range <= self.LongRange && self.LongRange%time.Second == 0 &&
		0 < self.StoreFailureShare && self.StoreFailureShare <= 1 && 0 < self.StoreFailureMinimum &&
		0 < self.UnavailableMinimum &&
		0 < self.InProgressShare && self.InProgressShare <= 1 && 0 < self.InProgressMinimum &&
		0 < self.KeyMisuseMinimum && 0 < self.NotRetainedMinimum && 0 < self.OutcomeUnknownMinimum &&
		0 < self.WorstRouteCount && 0 < self.MaxRouteCount &&
		0 < self.Freshness && 0 <= self.ClockSkew &&
		time.Second <= self.QueryTimeout && self.QueryTimeout%time.Second == 0 &&
		0 < self.MaxResponseByteCount && self.MaxResponseByteCount <= mimirShellResponseMaxBytes
}

// The probe of SIGNALS.md §25.6; nil settings are the defaults.
type httpIdempotencyProbe struct {
	settings *HttpIdempotencySignalSettings
}

// The probe's identity and tier, shared by every finding.
func (httpIdempotencyProbe) id() string   { return httpIdempotencyProbeId }
func (httpIdempotencyProbe) tier() string { return tierWarn }

// How often the registry runs the probe.
func (self httpIdempotencyProbe) cadence() time.Duration {
	return self.effectiveSettings().Cadence
}

// The probe's settings, or the defaults when it has none.
func (self httpIdempotencyProbe) effectiveSettings() *HttpIdempotencySignalSettings {
	if self.settings == nil {
		return DefaultHttpIdempotencySignalSettings()
	}
	return self.settings
}

// The results a keyed request counts under (router/idempotency.go's
// idempotencyResults), a fixed vocabulary the router creates at zero for every
// route that opts in; TestHttpIdempotencyReadsEveryResultTheRouterCounts fails
// when the two differ. Each keyed request counts one of claimed, replayed,
// in_progress, key_reused, unrecorded, unavailable, invalid_key,
// uncredentialed and outcome_unknown. A request that holds a claim then counts
// one of recorded, record_failed, released and release_failed (none when its
// process dies), and not_retained beside recorded: every claimed one, and one
// whose claim write failed, since the write may have landed (unrecorded on
// Redis, given back beside unavailable or in_progress on Postgres).
var httpIdempotencyResults = []string{
	"claimed", "replayed", "in_progress", "key_reused", "unrecorded", "unavailable",
	"recorded", "record_failed", "released", "release_failed", "not_retained",
	"invalid_key", "uncredentialed", "outcome_unknown",
}

// The stores a route's record lives in.
var httpIdempotencyStores = map[string]bool{"redis": true, "pg": true}

// The parts of the evaluation, named by monitor_metric: each route's counts by
// result over Range and over LongRange, and the time of its newest sample.
const (
	httpIdempotencyRangePart        = "range"
	httpIdempotencyLongRangePart    = "long_range"
	httpIdempotencyNewestSamplePart = "newest_sample"
)

// One evaluation over every exported route: the counts by route, store and
// result over both windows, and each route's newest raw sample (an instant
// selector holds a series for 5 minutes after its last push). No route
// matcher: the routes are whatever the processes export.
func httpIdempotencyQuery(environment string, settings *HttpIdempotencySignalSettings) string {
	selector := fmt.Sprintf("urnetwork_http_idempotency_requests_total{env=%s}", strconv.Quote(environment))
	part := func(name string, expression string) string {
		return fmt.Sprintf(`label_replace(%s,"monitor_metric",%s,"__name__",".*")`, expression, strconv.Quote(name))
	}
	counts := func(window time.Duration) string {
		return fmt.Sprintf("sum by (route,store,result) (increase(%s[%s]))", selector, stormDuration(window))
	}
	return strings.Join([]string{
		part(httpIdempotencyRangePart, counts(settings.Range)),
		part(httpIdempotencyLongRangePart, counts(settings.LongRange)),
		part(httpIdempotencyNewestSamplePart, fmt.Sprintf("max by (route,store) (timestamp(%s))", selector)),
	}, " or ")
}

// One route's counts over one window, authoritative only when every result
// has exactly one valid sample.
type httpIdempotencyCounts struct {
	resultCounts map[string]float64
	invalid      bool
}

// Every result counted once, with a valid value.
func (self *httpIdempotencyCounts) complete() bool {
	return !self.invalid && len(self.resultCounts) == len(httpIdempotencyResults)
}

// The keyed requests that reached the record, one result each.
func (self *httpIdempotencyCounts) keyed() float64 {
	keyed := 0.0
	for _, result := range []string{"claimed", "replayed", "in_progress", "key_reused", "unrecorded", "unavailable", "invalid_key", "uncredentialed", "outcome_unknown"} {
		keyed += self.resultCounts[result]
	}
	return keyed
}

// One route and its store, as the evaluation found them.
type httpIdempotencyRoute struct {
	route string
	store string
	// part -> the counts over that part's window
	partCounts map[string]*httpIdempotencyCounts
	// unix seconds of the newest sample
	newestSample      float64
	newestSampleSeen  bool
	newestSampleValid bool
}

// The route as a finding names it: its quoted id and its store.
func (self *httpIdempotencyRoute) name() string {
	return strconv.Quote(self.route) + "/" + self.store
}

// The evaluation's routes in (route, store) order, the routes it cannot read
// whole, and why.
type httpIdempotencyFrame struct {
	routes           []*httpIdempotencyRoute
	staleRoutes      []string
	incompleteRoutes []string
	reasons          []string
}

// Groups the evaluation by route and store. A missing, duplicate, invalid or
// stale part makes the read unknown without discarding the routes it does
// prove; labels outside the contract leave nothing to read.
func parseHttpIdempotencyFrame(response mimirInstantResponse, now time.Time, settings *HttpIdempotencySignalSettings) httpIdempotencyFrame {
	frame := httpIdempotencyFrame{}
	reasonSet := map[string]bool{}
	knownResults := map[string]bool{}
	for _, result := range httpIdempotencyResults {
		knownResults[result] = true
	}
	type routeKey struct{ route, store string }
	routeKeyRoutes := map[routeKey]*httpIdempotencyRoute{}
	for _, series := range response.Data.Result {
		part, route, store, result := series.Metric["monitor_metric"], series.Metric["route"], series.Metric["store"], series.Metric["result"]
		counted := part == httpIdempotencyRangePart || part == httpIdempotencyLongRangePart
		unexpectedLabel := false
		for label := range series.Metric {
			if label != "monitor_metric" && label != "route" && label != "store" && (label != "result" || !counted) {
				unexpectedLabel = true
			}
		}
		switch {
		case !counted && part != httpIdempotencyNewestSamplePart:
			reasonSet["unknown_metric_part"] = true
			continue
		case unexpectedLabel:
			reasonSet["unexpected_labels"] = true
			continue
		case route == "" || store == "" || (counted && result == ""):
			reasonSet["unlabeled_series"] = true
			continue
		case !httpIdempotencyStores[store]:
			reasonSet["unknown_store"] = true
			continue
		case counted && !knownResults[result]:
			reasonSet["unknown_result"] = true
			continue
		}
		key := routeKey{route: route, store: store}
		entry := routeKeyRoutes[key]
		if entry == nil {
			entry = &httpIdempotencyRoute{route: route, store: store, partCounts: map[string]*httpIdempotencyCounts{
				httpIdempotencyRangePart:     {resultCounts: map[string]float64{}},
				httpIdempotencyLongRangePart: {resultCounts: map[string]float64{}},
			}}
			routeKeyRoutes[key] = entry
		}
		evaluatedAt, value, err := mimirInstantValue(series.Value)
		valid := err == nil && !math.IsNaN(value) && !math.IsInf(value, 0) && 0 <= value &&
			now.Sub(evaluatedAt) <= settings.Freshness && -settings.ClockSkew <= now.Sub(evaluatedAt)
		if !valid {
			reasonSet["invalid_or_stale_metric"] = true
		}
		if !counted {
			if entry.newestSampleSeen {
				reasonSet["duplicate_metric"] = true
				entry.newestSampleValid = false
				continue
			}
			entry.newestSample, entry.newestSampleSeen, entry.newestSampleValid = value, true, valid
			continue
		}
		counts := entry.partCounts[part]
		if _, duplicate := counts.resultCounts[result]; duplicate {
			reasonSet["duplicate_metric"] = true
			counts.invalid = true
			continue
		}
		counts.resultCounts[result] = value
		counts.invalid = counts.invalid || !valid
	}
	if len(response.Data.Result) == 0 {
		reasonSet["no_series"] = true
	}
	if settings.MaxRouteCount < len(routeKeyRoutes) {
		reasonSet["too_many_routes"] = true
		routeKeyRoutes = map[routeKey]*httpIdempotencyRoute{}
	}
	for _, entry := range routeKeyRoutes {
		frame.routes = append(frame.routes, entry)
	}
	sort.Slice(frame.routes, func(i, j int) bool {
		if frame.routes[i].route != frame.routes[j].route {
			return frame.routes[i].route < frame.routes[j].route
		}
		return frame.routes[i].store < frame.routes[j].store
	})
	for _, entry := range frame.routes {
		age := now.Sub(unixFloatTime(entry.newestSample))
		if !entry.newestSampleSeen || !entry.newestSampleValid || settings.Freshness < age || age < -settings.ClockSkew {
			reasonSet["stale_route"] = true
			frame.staleRoutes = append(frame.staleRoutes, entry.name())
		}
		if !entry.partCounts[httpIdempotencyRangePart].complete() || !entry.partCounts[httpIdempotencyLongRangePart].complete() {
			reasonSet["incomplete_route"] = true
			frame.incompleteRoutes = append(frame.incompleteRoutes, entry.name())
		}
	}
	for reason := range reasonSet {
		frame.reasons = append(frame.reasons, reason)
	}
	sort.Strings(frame.reasons)
	return frame
}

// Reads the evaluation through the first services host that answers, at the
// monitor's clock. A query that fails is an error, which the registry reports
// as cannot-observe.
func (self httpIdempotencyProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	settings := self.effectiveSettings()
	target := env.cfg.env + "/http-idempotency"
	if !settings.valid() {
		return []finding{httpIdempotencyUnobservable(target, "invalid_policy", "routes=0", "none", settings.Freshness)}, nil
	}
	hosts := env.cfg.hostsWithRole("services")
	if len(hosts) == 0 {
		return nil, fmt.Errorf("http idempotency: no services host in inventory for the loopback Mimir query")
	}
	now := env.now().UTC()
	queryUrl := "http://127.0.0.1:3100/prometheus/api/v1/query?query=" + url.QueryEscape(httpIdempotencyQuery(env.cfg.env, settings)) +
		"&time=" + strconv.FormatInt(now.Unix(), 10)
	command := fmt.Sprintf("curl -fsS --max-time %d --max-filesize %d '%s'", int64(settings.QueryTimeout/time.Second), settings.MaxResponseByteCount, queryUrl)
	output, gateway, err := mimirShellFirstServiceGateway(ctx, env.runner, hosts, nil, command, settings.MaxResponseByteCount)
	if err != nil {
		if lifecycleErr := probeLifecycleError(ctx, err); lifecycleErr != nil {
			return nil, lifecycleErr
		}
		return nil, fmt.Errorf("http idempotency: query Mimir: %w", err)
	}
	var response mimirInstantResponse
	if err := json.Unmarshal([]byte(output), &response); err != nil {
		return nil, fmt.Errorf("http idempotency: decode Mimir response: %w", err)
	}
	if response.Status != "success" || response.Data.ResultType != "vector" {
		return nil, fmt.Errorf("http idempotency: Mimir response was not a successful vector")
	}
	frame := parseHttpIdempotencyFrame(response, now, settings)
	return httpIdempotencyFindings(frame, settings, target, gateway.name), nil
}

// A read that cannot establish the record's state on every route.
func httpIdempotencyUnobservable(target string, reasons string, coverage string, gateway string, freshness time.Duration) finding {
	return finding{
		probeId: httpIdempotencyProbeId, tier: tierWarn, class: "http-idempotency-unobservable",
		target: target, sustain: 2,
		symptom:   "The API idempotency counts are missing, partial, stale or ambiguous.",
		mechanism: "Every process that serves an opted-in route creates each of the route's results at zero, so a route's counts are all there or its processes do not export them: a build before the counter, a push or ingestion gap, a route taken out or renamed less than a window ago, or a query that no longer matches. A result the signal does not know (unknown_result) is a router that counts more than this monitor reads: ship the monitor that reads it with, or before, that router. Missing evidence is not a measured zero.",
		baseline:  fmt.Sprintf("Every exported route has one valid count for each of its %d results over both windows, and a sample from the last %s.", len(httpIdempotencyResults), freshness),
		observed:  "visibility_reason=" + reasons + " " + coverage + " metrics_gateway=" + gateway,
		evidence:  "Only fixed structural reasons and route ids are exported; raw samples and process labels stay in Mimir.",
		context:   "The routes are whatever the processes export (the api, and the proxy for a hosted device's in-process calls); the monitor keeps no route set. A route taken out of the table of idempotent routes (routeidempotency/routes.go) or renamed reads stale until its old series leave the window.",
		action:    "Check that the API build carries urnetwork_http_idempotency_requests_total with its route label, the stats push of the api blocks (§8.12, §11.20c), and the query shape. Until it is read, the API's [h][idempotency] log lines (glog -v 1) show store failures.",
		verify:    "Every part reads fresh for two cadences.",
		playbook:  "SIGNALS.md §25.6",
	}
}

// The routes the read could not take whole, up to WorstRouteCount of each.
func httpIdempotencyCoverage(frame httpIdempotencyFrame, settings *HttpIdempotencySignalSettings) string {
	listed := func(names []string) string {
		if settings.WorstRouteCount < len(names) {
			return "[" + strings.Join(names[:settings.WorstRouteCount], ", ") + ", ...]"
		}
		return "[" + strings.Join(names, ", ") + "]"
	}
	return fmt.Sprintf("routes=%d stale=%d incomplete=%d stale_routes=%s incomplete_routes=%s",
		len(frame.routes), len(frame.staleRoutes), len(frame.incompleteRoutes), listed(frame.staleRoutes), listed(frame.incompleteRoutes))
}

// One finding per class for the environment's target: raised when any route's
// complete counts cross its line, healthy only when the whole read is
// complete, and otherwise nothing, so the notifier holds what it saw.
func httpIdempotencyFindings(frame httpIdempotencyFrame, settings *HttpIdempotencySignalSettings, target string, gateway string) []finding {
	findings := []finding{}
	complete := len(frame.reasons) == 0
	if complete {
		findings = append(findings, healthyFinding(httpIdempotencyProbeId, tierWarn, "http-idempotency-unobservable", target))
	} else {
		findings = append(findings, httpIdempotencyUnobservable(target, strings.Join(frame.reasons, ","), httpIdempotencyCoverage(frame, settings), gateway, settings.Freshness))
	}
	// a proven positive needs only its own routes' counts; a clear needs the
	// whole read
	raise := func(proven bool, class string, raised finding) {
		switch {
		case proven:
			findings = append(findings, raised)
		case complete:
			findings = append(findings, healthyFinding(httpIdempotencyProbeId, tierWarn, class, target))
		}
	}
	// a part of a whole, at most all of it
	share := func(part float64, whole float64) float64 {
		switch {
		case part <= 0:
			return 0
		case whole <= part:
			return 1
		}
		return part / whole
	}
	// The routes whose complete counts over a window cross a line, worst first
	// (ties in route order), and up to WorstRouteCount of them named. The
	// line returns whether a route crosses, its rank and its numbers.
	type crossing struct {
		rank   float64
		detail string
	}
	cross := func(part string, line func(counts *httpIdempotencyCounts) (bool, float64, string)) (int, string) {
		crossings := []crossing{}
		for _, entry := range frame.routes {
			counts := entry.partCounts[part]
			if !counts.complete() {
				continue
			}
			if over, rank, numbers := line(counts); over {
				crossings = append(crossings, crossing{rank: rank, detail: fmt.Sprintf("route=%q store=%s %s", entry.route, entry.store, numbers)})
			}
		}
		sort.SliceStable(crossings, func(i, j int) bool { return crossings[i].rank > crossings[j].rank })
		named := []string{}
		for index, over := range crossings {
			if settings.WorstRouteCount <= index {
				break
			}
			named = append(named, over.detail)
		}
		return len(crossings), fmt.Sprintf("routes_over=%d/%d worst=[%s]", len(crossings), len(frame.routes), strings.Join(named, "; "))
	}
	window := stormDuration(settings.Range)
	longWindow := stormDuration(settings.LongRange)
	suffix := func(window string) string {
		return " window=" + window + " metrics_gateway=" + gateway
	}

	failingCount, failing := cross(httpIdempotencyRangePart, func(counts *httpIdempotencyCounts) (bool, float64, string) {
		resultCounts := counts.resultCounts
		ran := resultCounts["claimed"] + resultCounts["unrecorded"]
		failed := resultCounts["unrecorded"] + resultCounts["record_failed"] + resultCounts["release_failed"]
		failedShare := share(failed, ran)
		return settings.StoreFailureMinimum <= failed && settings.StoreFailureShare <= failedShare, failedShare,
			fmt.Sprintf("unrecorded=%.0f record_failed=%.0f release_failed=%.0f ran=%.0f share=%.4f",
				resultCounts["unrecorded"], resultCounts["record_failed"], resultCounts["release_failed"], ran, failedShare)
	})
	raise(0 < failingCount, "http-idempotency-store-failing", finding{
		probeId: httpIdempotencyProbeId, tier: tierWarn, class: "http-idempotency-store-failing", target: target, sustain: 2,
		symptom:   fmt.Sprintf("Keyed API requests ran without a working idempotency record on %d route(s) in %s", failingCount, window),
		mechanism: "A keyed request claims its key in the route's store before its handler runs, and after it records the final answer or gives the claim back. unrecorded: Redis did not take the claim within StoreTimeout, or the record's server pepper or an API key's lookup was unavailable, so the request ran without a working record and a resend of it can run again (a second client minted, a second code mailed that voids the first); a claim whose write failed may still have landed, so the request records under it after it runs. record_failed: the answer was not written, so resends are answered 409 in progress until ClaimTimeout ends; then a Redis route runs them again, and a Postgres route answers them 409 idempotency_outcome_unknown (http-idempotency-outcome-unknown). A handler that outlived ClaimTimeout and lost its claim to another copy counts here too. release_failed: a claim the request gave back holds its key until ClaimTimeout, and its resends are answered 409 until then; a Postgres claim write that failed is given back too, so a Postgres outage counts here beside http-idempotency-store-unavailable.",
		baseline:  fmt.Sprintf("Under %.1f%% of a route's requests that ran (claimed and unrecorded), or fewer than %.0f, in %s.", 100*settings.StoreFailureShare, settings.StoreFailureMinimum, window),
		observed:  failing + suffix(window),
		evidence:  "sum by (route,store,result) (increase(urnetwork_http_idempotency_requests_total[" + window + "])) over every process that serves the routes.",
		context:   "A Redis route runs without its record when Redis is unavailable, availability over deduplication; a Postgres route refuses instead (http-idempotency-store-unavailable). Each store call is bounded by StoreTimeout: 1 s for Redis, 5 s for Postgres.",
		action:    "Check the worst routes' store: for redis the cluster and the API's Redis pool (§1.4, §3.5b, §26.7), for pg PgBouncer and the API's database pool (§2.11a, §26.1, §26.3). The API logs each store error as [h][idempotency] at glog -v 1. The record recovers by itself when the store answers; nothing is replayed by hand.",
		verify:    "Every route stays under the line for two cadences.",
		playbook:  "SIGNALS.md §25.6",
	})

	unavailableCount, unavailable := cross(httpIdempotencyRangePart, func(counts *httpIdempotencyCounts) (bool, float64, string) {
		refused := counts.resultCounts["unavailable"]
		return settings.UnavailableMinimum <= refused, refused, fmt.Sprintf("unavailable=%.0f keyed=%.0f", refused, counts.keyed())
	})
	raise(0 < unavailableCount, "http-idempotency-store-unavailable", finding{
		probeId: httpIdempotencyProbeId, tier: tierWarn, class: "http-idempotency-store-unavailable", target: target, sustain: 1,
		symptom:   fmt.Sprintf("Keyed API requests were refused 503 because their idempotency store was unavailable, on %d route(s) in %s", unavailableCount, window),
		mechanism: "A route whose record is in Postgres (a money route) refuses a keyed request with 503 idempotency_unavailable, and runs nothing, when it cannot claim the key within StoreTimeout (5 s), or when the record's server pepper or an API key's lookup is unavailable. A money route needs Postgres to run at all, so the refusal costs it nothing, and the client retries with the same key.",
		baseline:  fmt.Sprintf("Fewer than %.0f refusal(s) a route in %s.", settings.UnavailableMinimum, window),
		observed:  unavailable + suffix(window),
		evidence:  "increase(urnetwork_http_idempotency_requests_total{result=\"unavailable\"}[" + window + "]) by route, over every process that serves the routes.",
		context:   "Each refusal is a customer-visible 503 that ran nothing; the customer's retry with the same key runs or replays the operation once the store answers.",
		action:    "Check the database path of the API: PgBouncer starvation and backlog (§2.11a, §26.1), the API's database pool acquire wait (§26.3) and PostgreSQL itself (§1.3, §5.12). The API logs each store error as [h][idempotency] at glog -v 1. Refusals of every keyed request while Postgres is healthy are the server pepper (idempotency.yml idempotency_pepper, credential requirement http-idempotency), which the API logs as [h][idempotency]no server pepper. The API reads it again a minute after each failed read (router IdempotencyPepperSettings.RetryInterval), so once the vault holds it the refusals end within a minute, without a restart.",
		verify:    "No refusal in the window for two cadences.",
		playbook:  "SIGNALS.md §25.6",
	})

	inProgressCount, inProgress := cross(httpIdempotencyRangePart, func(counts *httpIdempotencyCounts) (bool, float64, string) {
		resultCounts := counts.resultCounts
		held := resultCounts["in_progress"]
		heldShare := share(held, resultCounts["claimed"])
		return settings.InProgressMinimum <= held && settings.InProgressShare <= heldShare, heldShare,
			fmt.Sprintf("in_progress=%.0f claimed=%.0f replayed=%.0f share=%.4f", held, resultCounts["claimed"], resultCounts["replayed"], heldShare)
	})
	raise(0 < inProgressCount, "http-idempotency-in-progress-high", finding{
		probeId: httpIdempotencyProbeId, tier: tierWarn, class: "http-idempotency-in-progress-high", target: target, sustain: 2,
		symptom:   fmt.Sprintf("Resent keyed API requests were answered 409 in progress on %d route(s) in %s", inProgressCount, window),
		mechanism: "A resend whose key another copy holds waits PendingWaitTimeout (2 s) for that copy's answer, then is answered 409 idempotency_in_progress with Retry-After; so is one whose record this release cannot read. Many such answers mean the first copies outlive the wait (a slow handler or dependency), or hold claims their process can no longer finish: a process that died or was killed holds its claims until ClaimTimeout (1 min for Redis, 2 min for Postgres), as does a claim whose release failed. Past ClaimTimeout a Redis key runs again, and a Postgres key's repeats are answered outcome unknown (http-idempotency-outcome-unknown).",
		baseline:  fmt.Sprintf("Under %.1f%% of a route's claims, or fewer than %.0f, in %s.", 100*settings.InProgressShare, settings.InProgressMinimum, window),
		observed:  inProgress + suffix(window),
		evidence:  "increase(urnetwork_http_idempotency_requests_total{result=~\"in_progress|claimed\"}[" + window + "]) by route, over every process that serves the routes.",
		context:   "Resends follow a lost answer. replayed is the record answering them, as designed; in_progress is a resend that came while its first copy still ran. A deploy without drain can leave claims for one ClaimTimeout.",
		action:    "Compare the worst routes' handler duration (urnetwork_http_request_duration_seconds, §25.3) and the API's restarts in the window (§8.2, §13). A sustained share with slow handlers names the dependency; a burst after restarts is held claims and ends within ClaimTimeout.",
		verify:    "Every route stays under the line for two cadences.",
		playbook:  "SIGNALS.md §25.6",
	})

	misuseCount, misuse := cross(httpIdempotencyLongRangePart, func(counts *httpIdempotencyCounts) (bool, float64, string) {
		resultCounts := counts.resultCounts
		misused := resultCounts["key_reused"] + resultCounts["invalid_key"]
		return settings.KeyMisuseMinimum <= misused, misused,
			fmt.Sprintf("key_reused=%.0f invalid_key=%.0f keyed=%.0f", resultCounts["key_reused"], resultCounts["invalid_key"], counts.keyed())
	})
	raise(0 < misuseCount, "http-idempotency-key-misuse", finding{
		probeId: httpIdempotencyProbeId, tier: tierWarn, class: "http-idempotency-key-misuse", target: target, sustain: 2,
		symptom:   fmt.Sprintf("Clients misused idempotency keys on %d route(s) in %s", misuseCount, longWindow),
		mechanism: "key_reused (422 idempotency_key_reused): a key came back with a different request (another body, path, query or fingerprint header), so a client uses one key for two operations or changes a request it retries. invalid_key (400 idempotency_key_invalid): a key shorter than MinKeyLength or longer than MaxKeyLength, or two different keys in Idempotency-Key and X-UR-Idempotency-Key. Either is a client bug, and the request ran nothing.",
		baseline:  fmt.Sprintf("Fewer than %.0f a route in %s.", settings.KeyMisuseMinimum, longWindow),
		observed:  misuse + suffix(longWindow),
		evidence:  "increase(urnetwork_http_idempotency_requests_total{result=~\"key_reused|invalid_key\"}[" + longWindow + "]) by route, over every process that serves the routes.",
		context:   "The URnetwork clients keep one key per operation and send X-UR-Idempotency-Key; third-party API clients send Idempotency-Key. The record logs no caller.",
		action:    "Find the client that sends them: a client release in the window (the apps, the sdk, the web manager), or a third-party API client on the named routes. Fix a client that changes its request under one key; a third-party client is told the contract (one key per operation, the same request on every retry).",
		verify:    "Under the floor for two cadences after the client fix ships.",
		playbook:  "SIGNALS.md §25.6",
	})

	notRetainedCount, notRetained := cross(httpIdempotencyLongRangePart, func(counts *httpIdempotencyCounts) (bool, float64, string) {
		resultCounts := counts.resultCounts
		bare := resultCounts["not_retained"]
		return settings.NotRetainedMinimum <= bare, bare, fmt.Sprintf("not_retained=%.0f recorded=%.0f", bare, resultCounts["recorded"])
	})
	raise(0 < notRetainedCount, "http-idempotency-answer-not-retained", finding{
		probeId: httpIdempotencyProbeId, tier: tierWarn, class: "http-idempotency-answer-not-retained", target: target, sustain: 1,
		symptom:   fmt.Sprintf("Final API answers were recorded without their body on %d route(s) in %s", notRetainedCount, longWindow),
		mechanism: "A final answer larger than the route's MaxAnswerBodyByteCount (64 KiB by default) is recorded without its body. Its request ran; a resend of its key is answered 409 idempotency_answer_not_retained, so the client never gets that answer and cannot run the operation again under the key.",
		baseline:  fmt.Sprintf("Fewer than %.0f a route in %s: every final answer fits the record.", settings.NotRetainedMinimum, longWindow),
		observed:  notRetained + suffix(longWindow),
		evidence:  "increase(urnetwork_http_idempotency_requests_total{result=\"not_retained\"}[" + longWindow + "]) by route, over every process that serves the routes.",
		context:   "Answers of today's opted-in routes are far below the bound; a route whose answer grows with its data (a list) does not belong in the table of idempotent routes (routeidempotency/routes.go).",
		action:    "Raise MaxAnswerBodyByteCount in the route's policy settings (routeidempotency/routes.go), or take the route out of the table. urnetwork_http_response_bytes_total (router/metrics.go) shows the route's answer sizes.",
		verify:    "No answer recorded without its body for two cadences after the deploy.",
		playbook:  "SIGNALS.md §25.6",
	})

	unknownCount, unknown := cross(httpIdempotencyLongRangePart, func(counts *httpIdempotencyCounts) (bool, float64, string) {
		resultCounts := counts.resultCounts
		lost := resultCounts["outcome_unknown"]
		return settings.OutcomeUnknownMinimum <= lost, lost,
			fmt.Sprintf("outcome_unknown=%.0f claimed=%.0f record_failed=%.0f release_failed=%.0f",
				lost, resultCounts["claimed"], resultCounts["record_failed"], resultCounts["release_failed"])
	})
	raise(0 < unknownCount, "http-idempotency-outcome-unknown", finding{
		probeId: httpIdempotencyProbeId, tier: tierWarn, class: "http-idempotency-outcome-unknown", target: target, sustain: 1,
		symptom:   fmt.Sprintf("Keyed API requests were answered that their outcome is unknown on %d route(s) in %s", unknownCount, longWindow),
		mechanism: "On a route whose record is in Postgres (a money route), a claim whose holder ended without an answer is never taken over, because the holder may have committed: its process died or was killed while the handler ran, its record write failed (record_failed), or the handler outlived ClaimTimeout (2 min). From ClaimTimeout until the record's time ends (24 h), every repeat of the key is answered 409 idempotency_outcome_unknown and runs nothing. The URnetwork clients end that operation as failed with its outcome unknown, and a user who tries again starts a new operation under a new key. A route whose handler records its answer in its own transaction (RecordsInTransaction) takes such a claim over instead, and its handler answers this itself only when its transaction's COMMIT result was lost and its record could not be read (POST /pay/gamma/intent, POST /pay/gift/gamma-intent), its claim kept until ClaimTimeout.",
		baseline:  fmt.Sprintf("Fewer than %.0f a route in %s: every holder of a money request records its answer or gives its claim back.", settings.OutcomeUnknownMinimum, longWindow),
		observed:  unknown + suffix(longWindow),
		evidence:  "increase(urnetwork_http_idempotency_requests_total{result=\"outcome_unknown\"}[" + longWindow + "]) by route, over every process that serves the routes.",
		context:   "Each one is a customer's money operation (today a balance code redeemed) whose result the API cannot give: it may have run. A third-party client that repeats one key counts once for each repeat. A new operation under a new key runs the route again, and only the route's own model keeps it from a second effect.",
		action:    "Find what ended the holders: API restarts or kills shortly before (§8.2, §13; a deploy without drain), record_failed on the same routes (http-idempotency-store-failing; the Postgres path, §2.11a, §26.1, §26.3), or a handler slower than ClaimTimeout (§25.3); on POST /pay/gamma/intent or POST /pay/gift/gamma-intent, a purchase whose COMMIT result was lost while Postgres was out of reach (\"whether it committed could not be read\" in the api log). Check the effect for the callers of the window (their redeemed codes and balance) before support tells a customer to try again.",
		verify:    "No outcome unknown answered for two cadences after the cause is fixed.",
		playbook:  "SIGNALS.md §25.6",
	})
	return findings
}
