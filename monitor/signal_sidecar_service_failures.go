package monitor

// Signal sidecar-service-failures implements SIGNALS.md §31.2 (OPS-M3-02; §19.8's warn on each service's and
// the push sender's failures, D-OPS-8, D-OPS-9). Each minute one Mimir query reads, for each service
// monitor.yml's sidecar_services block lists, its requests and 5xx answers over the last 5 minutes from
// urnetwork_<svc>_http_requests_total, summed over every route and block. The push sender answers no requests:
// its row reads the wakes it settled, urnetwork_wake_settled_total, those that went to a vendor or should have.
//
//   - a 5xx or failed share past 1%, once the window holds 100, warns sidecar-service-failure;
//   - a service with no current series, or whose failures are not published yet (the edges, dns and certs, until
//     their owners publish theirs), reads sidecar-service-failure-unobservable, which holds its warn open.
//
// sidecar-service-alarm, the faults the engines name themselves, comes from the log tail (sidecar_service_alarms.go).
//
// Its settings are §31's, SidecarSloSettings.

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"time"
)

// SIGNALS.md §31.2's signal.
func NewSidecarServiceFailuresSignal() Signal {
	return &signalAdapter{
		number: "31.2", key: "sidecar-service-failures", name: "Sidecar service failures",
		probe: sidecarServiceFailuresProbe{},
	}
}

const sidecarServiceFailuresProbeId = "sidecar/service-failures"

// SIGNALS.md §31.2's classes.
const (
	sidecarServiceFailureClass             = "sidecar-service-failure"
	sidecarServiceFailureClassUnobservable = "sidecar-service-failure-unobservable"
)

// A service's partitions, each tagged <service>/<part>.
const (
	sidecarServiceFailurePartRequests = "requests"
	sidecarServiceFailurePartFailures = "failures"
	sidecarServiceFailurePartFresh    = "fresh"
)

// The signal's probe.
type sidecarServiceFailuresProbe struct {
	// nil queries Mimir
	query sidecarStorageQuery
}

// The probe's alert id.
func (sidecarServiceFailuresProbe) id() string { return sidecarServiceFailuresProbeId }

// The probe's highest tier.
func (sidecarServiceFailuresProbe) tier() string { return tierWarn }

// How often the probe runs.
func (sidecarServiceFailuresProbe) cadence() time.Duration { return time.Minute }

// The push sender's service in slo_table.go, whose failures are its wakes' results.
const sidecarServiceFailureWake = "wake"

// Results of urnetwork_wake_settled_total (pushservice's WakeSettledResult): the wakes a vendor took, or answered of a
// token whose app is gone, and those that failed. The others needed no send.
const (
	sidecarWakeGoodResults   = "sent|unregistered"
	sidecarWakeFailedResults = "refused|given_up|expired|no_vendor|malformed"
)

// Whether the service publishes its failures: the push sender its wakes' results, another its http requests, where its
// row counts them.
func sidecarServiceFailuresMeasured(service string) bool {
	if service == sidecarServiceFailureWake {
		return true
	}
	row, ok := sloRowOf(service)
	if !ok {
		return false
	}
	for _, objective := range row.objectives {
		if objective.kind == sloObjectiveAvailability {
			return true
		}
	}
	return false
}

// A measured service's selectors: what it had to do, what of that failed, and the series that shows it runs.
func sidecarServiceFailureSelectors(environment string, service string) (all string, failures string, running string) {
	if service == sidecarServiceFailureWake {
		const settled = "urnetwork_wake_settled_total"
		return sloBurnSelector(environment, settled, `result=~"`+sidecarWakeGoodResults+"|"+sidecarWakeFailedResults+`"`),
			sloBurnSelector(environment, settled, `result=~"`+sidecarWakeFailedResults+`"`),
			// a sender with no wake to settle yet still holds its gauge
			sloBurnSelector(environment, "urnetwork_wake_held")
	}
	metric := "urnetwork_" + service + "_http_requests_total"
	all = sloBurnSelector(environment, metric)
	return all, sloBurnSelector(environment, metric, `code=~"5.."`), all
}

// The query for the measured services, "" when none is.
func sidecarServiceFailuresQuery(environment string, settings *SidecarSloSettings, services []string) string {
	expressions := []string{}
	for _, service := range services {
		if !sidecarServiceFailuresMeasured(service) {
			continue
		}
		all, failures, running := sidecarServiceFailureSelectors(environment, service)
		expressions = append(expressions,
			sidecarStorageTag("sum(increase("+all+sidecarStorageRange(settings.FailureWindow)+"))", service+"/"+sidecarServiceFailurePartRequests),
			sidecarStorageTag("sum(increase("+failures+sidecarStorageRange(settings.FailureWindow)+"))", service+"/"+sidecarServiceFailurePartFailures),
			sidecarStorageTag("count"+sidecarStorageFresh(running, settings.MetricFreshness), service+"/"+sidecarServiceFailurePartFresh),
		)
	}
	return sidecarStorageJoin(expressions...)
}

// One run's findings.
func (self sidecarServiceFailuresProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	settings := env.cfg.sidecarSlo
	if gate, ok := sidecarSloSignalGate(settings, sidecarServiceFailuresProbeId, sidecarServiceFailureClassUnobservable); ok {
		return []finding{gate}, nil
	}
	query := self.query
	if query == nil {
		query = sidecarSloMimirQuery
	}
	var samples []*sidecarStorageSample
	var queryErr error
	if text := sidecarServiceFailuresQuery(env.cfg.env, settings, settings.Services); text != "" {
		samples, queryErr = query(ctx, env, text)
	}
	return sidecarServiceFailureFindings(settings, settings.Services, samples, queryErr), nil
}

// Every listed service's finding from one query's samples.
func sidecarServiceFailureFindings(settings *SidecarSloSettings, services []string, samples []*sidecarStorageSample, queryErr error) []finding {
	values := map[string]float64{}
	for _, sample := range samples {
		if !math.IsNaN(sample.value) && !math.IsInf(sample.value, 0) {
			values[sample.check] = sample.value
		}
	}
	blind := func(service string, symptom string, observed string) finding {
		return finding{
			probeId: sidecarServiceFailuresProbeId, tier: tierWarn, class: sidecarServiceFailureClassUnobservable, target: service,
			sustain: 1, unobservable: true, symptom: symptom, observed: observed,
			playbook: "SIGNALS.md §31.2",
		}
	}
	findings := []finding{}
	for _, service := range services {
		if !sidecarServiceFailuresMeasured(service) {
			findings = append(findings, blind(service, "the service's failures are not published as http requests yet", ""))
			continue
		}
		if queryErr != nil {
			findings = append(findings, blind(service, "the service's requests did not read from Mimir", queryErr.Error()))
			continue
		}
		fresh, hasFresh := values[service+"/"+sidecarServiceFailurePartFresh]
		requests, hasRequests := values[service+"/"+sidecarServiceFailurePartRequests]
		// a sender that settled nothing yet has no series of its results: it owed no wake
		if !hasFresh || fresh <= 0 || (!hasRequests && service != sidecarServiceFailureWake) {
			findings = append(findings, blind(service, "the service publishes no current request series", ""))
			continue
		}
		// no series of a failure is no failure
		failures := values[service+"/"+sidecarServiceFailurePartFailures]
		share := 0.0
		if 0 < requests {
			share = failures / requests
		}
		if settings.FailureMinRequests <= requests && settings.FailureShare < share {
			failing := finding{
				probeId: sidecarServiceFailuresProbeId, tier: tierWarn, class: sidecarServiceFailureClass, target: service,
				sustain:   settings.WarnSustain,
				symptom:   fmt.Sprintf("the service answered %.1f%% of its requests 5xx over %s", 100*share, settings.FailureWindow),
				mechanism: "Its blocks fail requests their callers retry or lose, which burns its SLO budget.",
				baseline:  "Under 1% of a service's requests answered 5xx in any 5 minutes.",
				verify:    "The 5xx share falls under 1% for two runs.",
				observed:  "requests_" + sidecarStorageRange(settings.FailureWindow) + "=" + strconv.FormatFloat(requests, 'f', 0, 64) + " failures=" + strconv.FormatFloat(failures, 'f', 0, 64),
				action:    "Read the service's logs and its blocks' readiness; a failure that burns its SLO budget pages through §31.1.",
				playbook:  "SIGNALS.md §31.2; §19.8 (DESIGN.md)",
			}
			if service == sidecarServiceFailureWake {
				failing.symptom = fmt.Sprintf("the push sender failed %.1f%% of the wakes it owed a vendor over %s", 100*share, settings.FailureWindow)
				failing.mechanism = "Apple or Google refuses or puts off its sends, no vendor's key is mounted, or its queue stands past a minute. A closed app then learns of its news only when it is opened."
				failing.baseline = "Under 1% of the wakes that go to a vendor fail in any 5 minutes."
				failing.verify = "The failed share falls under 1% for two runs."
				failing.action = "Split urnetwork_wake_settled_total by platform and result: refused is the vendor key's or topic's, given_up the vendor's own state, no_vendor a key taskworker does not hold, expired the sender's queue or Redis, malformed a producer of another release."
			}
			findings = append(findings, failing)
		} else {
			findings = append(findings, healthyFinding(sidecarServiceFailuresProbeId, tierWarn, sidecarServiceFailureClass, service))
		}
	}
	return findings
}
