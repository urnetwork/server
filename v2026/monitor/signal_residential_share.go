package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Signal residential-share implements SIGNALS.md §2.9g. A residential-locked
// proxy, and every customer who picks one, draws from the provider egress
// addresses classified residential, and the taskworker's unique-exit sweep
// counts those beside every other fresh address every 10 minutes
// (urnetwork_proxy_unique_exit_supply_class_keys). This signal warns when the
// residential share of them falls well under what it was at the same hour of
// the last days. It reads totals only: no country, address, provider or
// network leaves Mimir.
func NewResidentialShareSignal() Signal {
	return &signalAdapter{
		number: "2.9g", key: "residential-share", name: "Residential share of provider egress",
		probe: residentialShareProbe{},
	}
}

type residentialShareProbe struct{}

func (residentialShareProbe) id() string             { return "mimir/residential-share" }
func (residentialShareProbe) tier() string           { return tierWarn }
func (residentialShareProbe) cadence() time.Duration { return 30 * time.Minute }

const (
	// The earlier days whose value at the same hour makes the usual share.
	residentialShareUsualDays = 7
	// Fewer days than this do not make a usual share.
	residentialShareMinUsualDays = 3
	// A day with fewer addresses than this has no share to judge: the probes
	// or the sweep failed, or the environment is small.
	residentialShareMinKeys = 1000.0
	// The share is low under this part of the usual one.
	residentialShareLowRatio = 0.75
	// A replica that set the gauge longer ago than this no longer does. The
	// sweep sets it every 10 minutes, on any one replica.
	residentialShareSnapshotMaxAge = 25 * time.Minute
	residentialShareFreshness      = 5 * time.Minute
)

// The two classes of the gauge (model.UniqueExitSupplyClassResidential,
// model.UniqueExitSupplyClassOther).
const (
	residentialShareClassResidential = "residential"
	residentialShareClassOther       = "other"
)

// The addresses by class now (day 0) and at the same hour of each earlier day,
// from the replicas whose snapshot was fresh then. A replica keeps the values
// it set last, so without the snapshot's age a fall would stay hidden behind
// every replica that swept before it.
func residentialShareQuery(environment string) string {
	selector := fmt.Sprintf(`{env=%s,job="taskworker"}`, strconv.Quote(environment))
	parts := []string{}
	for day := 0; day <= residentialShareUsualDays; day++ {
		offset := ""
		if 0 < day {
			offset = fmt.Sprintf(" offset %dd", day)
		}
		keys := "urnetwork_proxy_unique_exit_supply_class_keys" + selector + offset
		snapshot := "urnetwork_proxy_unique_exit_supply_class_snapshot_timestamp_seconds" + selector + offset
		parts = append(parts, fmt.Sprintf(
			`label_replace(sum by (class) (max by (country,region,class) (%s and on (host,block,instance) (timestamp(%s) - %s < %.0f))),"monitor_day","%d","","")`,
			keys, snapshot, snapshot, residentialShareSnapshotMaxAge.Seconds(), day,
		))
	}
	return strings.Join(parts, " or ")
}

// The addresses of one day, by class.
type residentialShareDay struct {
	residential float64
	other       float64
}

func (self *residentialShareDay) keys() float64 {
	return self.residential + self.other
}

// Zero for a day without addresses.
func (self *residentialShareDay) share() float64 {
	if self.keys() <= 0 {
		return 0
	}
	return self.residential / self.keys()
}

// The current day and the earlier ones that have a share to judge, or the
// reason there is nothing to compare. The gauge has no residential series
// while no address is residential, so a day with other addresses alone is a
// measured zero; a day without other addresses was not measured.
func parseResidentialShareFrame(response mimirInstantResponse, now time.Time) (current *residentialShareDay, usual []*residentialShareDay, visibilityReason string) {
	days := make([]*residentialShareDay, residentialShareUsualDays+1)
	seen := map[string]bool{}
	for _, series := range response.Data.Result {
		if len(series.Metric) != 2 {
			return nil, nil, "unexpected_labels"
		}
		day, err := strconv.Atoi(series.Metric["monitor_day"])
		if err != nil || day < 0 || residentialShareUsualDays < day {
			return nil, nil, "unknown_day"
		}
		class := series.Metric["class"]
		if class != residentialShareClassResidential && class != residentialShareClassOther {
			return nil, nil, "unknown_class"
		}
		// a day has one spelling, so that a repeated one is seen
		key := strconv.Itoa(day) + "/" + class
		if seen[key] {
			return nil, nil, "duplicate_series"
		}
		seen[key] = true
		evaluatedAt, value, err := mimirInstantValue(series.Value)
		if err != nil || now.Sub(evaluatedAt) > residentialShareFreshness || now.Sub(evaluatedAt) < -30*time.Second ||
			math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return nil, nil, "invalid_or_stale_metric"
		}
		if days[day] == nil {
			days[day] = &residentialShareDay{}
		}
		if class == residentialShareClassResidential {
			days[day].residential = value
		} else {
			days[day].other = value
		}
	}
	for day := range days {
		if !seen[strconv.Itoa(day)+"/"+residentialShareClassOther] || days[day].keys() < residentialShareMinKeys {
			days[day] = nil
		}
	}
	if days[0] == nil {
		return nil, nil, "no_current_count"
	}
	for _, day := range days[1:] {
		if day != nil {
			usual = append(usual, day)
		}
	}
	if len(usual) < residentialShareMinUsualDays {
		return days[0], usual, "too_few_earlier_days"
	}
	return days[0], usual, ""
}

// The median of the days' shares and of their addresses by class. The medians
// are taken one by one, so they need not come from the same day.
func usualResidentialShare(days []*residentialShareDay) (share float64, median *residentialShareDay) {
	shares, residentials, others := []float64{}, []float64{}, []float64{}
	for _, day := range days {
		shares = append(shares, day.share())
		residentials = append(residentials, day.residential)
		others = append(others, day.other)
	}
	return medianFloat64(shares), &residentialShareDay{residential: medianFloat64(residentials), other: medianFloat64(others)}
}

func (residentialShareProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	hosts := env.cfg.hostsWithRole("services")
	if len(hosts) == 0 {
		return nil, fmt.Errorf("residential share: no services host in inventory for the loopback Mimir query")
	}
	now := env.now().UTC()
	queryURL := "http://127.0.0.1:3100/prometheus/api/v1/query?query=" + url.QueryEscape(residentialShareQuery(env.cfg.env)) +
		"&time=" + strconv.FormatInt(now.Unix(), 10)
	output, gateway, err := mimirShellFirstServiceGateway(ctx, env.runner, hosts, nil,
		"curl -fsS --max-time 30 --max-filesize 1048576 '"+queryURL+"'", 1048576)
	if err != nil {
		return nil, fmt.Errorf("residential share: query Mimir: %w", err)
	}
	var response mimirInstantResponse
	if err := json.Unmarshal([]byte(output), &response); err != nil {
		return nil, fmt.Errorf("residential share: decode Mimir response: %w", err)
	}
	if response.Status != "success" || response.Data.ResultType != "vector" || len(response.Warnings) != 0 {
		return nil, fmt.Errorf("residential share: Mimir response was not a complete vector")
	}

	target := env.cfg.env + "/provider-egress"
	current, usualDays, visibilityReason := parseResidentialShareFrame(response, now)
	if visibilityReason != "" {
		return []finding{{
			probeId: "mimir/residential-share", tier: tierWarn, class: "provider-residential-share-unobservable",
			target: target, sustain: 2,
			symptom:   "The residential share of the provider egress addresses cannot be compared with its usual value.",
			mechanism: "Without a current count and enough earlier days, a loss of residential supply looks the same as a healthy day.",
			baseline: fmt.Sprintf(
				"A replica counted at least %.0f addresses in the last %.0f minutes, and at least %d of the last %d days have such a count at this hour.",
				residentialShareMinKeys, residentialShareSnapshotMaxAge.Minutes(), residentialShareMinUsualDays, residentialShareUsualDays,
			),
			observed: fmt.Sprintf("visibility_reason=%s usual_days=%d metrics_gateway=%s", visibilityReason, len(usualDays), gateway.name),
			evidence: "Only a fixed reason is exported; the samples are discarded.",
			context:  "A new environment has no earlier days. A Grafana roll leaves recent samples unreadable for minutes, which one more run outlasts.",
			action:   "On the taskworker dashboard read \"sweep_proxy_exits snapshot age\". If it grows, the unique-exit sweep no longer runs or its read fails: follow §1.2 for the task and §2.2 for the query. If it is low, check the address counts against §2.19f, whose probes make them.",
			verify:   "The check compares a current count with at least three earlier days for two runs.",
			playbook: "SIGNALS.md §2.9g",
		}}, nil
	}
	findings := []finding{healthyFinding("mimir/residential-share", tierWarn, "provider-residential-share-unobservable", target)}
	usualShare, usual := usualResidentialShare(usualDays)
	if residentialShareLowRatio*usualShare <= current.share() {
		return append(findings, healthyFinding("mimir/residential-share", tierWarn, "provider-residential-share-low", target)), nil
	}
	return append(findings, finding{
		probeId: "mimir/residential-share", tier: tierWarn, class: "provider-residential-share-low",
		target: target, sustain: 2,
		symptom: fmt.Sprintf(
			"%.1f%% of the provider egress addresses are residential, usually %.1f%% at this hour",
			100*current.share(), 100*usualShare,
		),
		mechanism: "Either residential addresses went missing, because their providers left or their class is no longer confirmed within a day, or many addresses of another class joined. The two counts below tell which.",
		baseline: fmt.Sprintf(
			"The share stays above %.0f%% of its median at the same hour of the last %d days.",
			100*residentialShareLowRatio, residentialShareUsualDays,
		),
		observed: fmt.Sprintf(
			"residential_share=%.3f usual_share=%.3f residential_addresses=%.0f usual_residential_addresses=%.0f other_addresses=%.0f usual_other_addresses=%.0f usual_days=%d metrics_gateway=%s",
			current.share(), usualShare, current.residential, usual.residential, current.other, usual.other, len(usualDays), gateway.name,
		),
		evidence: "Totals of distinct egress addresses seen by the probes in the last 24 hours. No country, address, provider or network leaves Mimir.",
		context:  "An address counts as residential only while a probe confirmed the class within a day and neither ARIN flag is set, so a slow prober or an ARIN database release moves the share without any provider leaving. An address whose class is not known counts as other.",
		action:   "Compare the two counts with their usual values. Residential down and other up by about as much: the classification moved; check the ARIN database (§2.9d) and the probe coverage (§2.19f) before anything else. Residential down alone: providers left or their class aged out; read the taskworker dashboard's table by region and §2.19f. Other up alone: a large group of providers joined; nothing is broken, but unlocked customers now get a residential exit less often, so tell whoever looks after the supply. Do not change the lock or a threshold for this alert.",
		verify:   "The share is back above three quarters of its usual value for two runs, or its new level is explained and the usual value has followed it.",
		playbook: "SIGNALS.md §2.9g",
	}), nil
}
