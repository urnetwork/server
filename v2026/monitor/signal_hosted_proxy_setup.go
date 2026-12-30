// SIGNALS.md §25.5a reads the off-site hosted-proxy setup windows.
package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	// the first part of each lane's target; the runner's machine can change
	hostedSetupTarget   = "proxy-test"
	hostedSetupSlow     = "hosted-proxy-setup-slow"
	hostedSetupUnknown  = "hosted-proxy-setup-unobservable"
	hostedSetupMaxBytes = 128 * 1024
	hostedSetupMaxAge   = 24 * time.Hour
	hostedSetupActivity = 10 * time.Minute
	hostedSetupFresh    = 2 * time.Minute
)

// Each family has one finite label schema in tests/proxy-test/metrics.go. The
// copy to the publishing host adds site, which names the place the runner
// measures from, and Fluent Bit adds env, host and job; host is the
// publisher's, not the runner's. A range selector returns raw scrape clocks.
const hostedSetupQuery = `{env="main",job="node",site!="",__name__=~"urnetwork_proxy_test_(up|heartbeat_timestamp_seconds|start_timestamp_seconds|all_setup_window_(samples|seconds|timeouts|age_seconds)|lane_runs_total)",lane=~"|round_robin|us_probe",stat=~"|p90",outcome=~"|ready|ok|ready_timeout|browser_error|navigate_timeout|http_error|site_refused|load_timeout"}[10m]`

var hostedSetupLanes = []struct {
	name     string
	target   float64
	outcomes []string
}{
	{"round_robin", 7, []string{"ok", "ready_timeout", "browser_error", "navigate_timeout", "http_error", "site_refused", "load_timeout"}},
	{"us_probe", 3, []string{"ready", "ready_timeout"}},
}

type hostedProxySetupProbe struct{}

func NewHostedProxySetupSignal() Signal {
	return &signalAdapter{number: "25.5a", key: "hosted-proxy-setup", name: "Off-site hosted proxy setup p90", probe: hostedProxySetupProbe{}}
}

func (hostedProxySetupProbe) id() string             { return "mimir/hosted-proxy-setup" }
func (hostedProxySetupProbe) tier() string           { return tierWarn }
func (hostedProxySetupProbe) cadence() time.Duration { return time.Minute }

func (self hostedProxySetupProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if env.cfg.env != "main" {
		return nil, nil
	}
	now := env.now().UTC().Truncate(time.Second)
	raw, err := readProviderMimirQuery(ctx, env, hostedSetupQuery, now, hostedSetupMaxBytes)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		findings := self.findings(nil, now, "mimir-source")
		for i := range findings {
			if findings[i].class == hostedSetupUnknown {
				findings[i].observed += " " + observationFailureDetails(err, classifyObservationError(err)) + mimirQueryFailureDetails(err)
			}
		}
		return findings, nil
	}
	frame := parseHostedSetup(raw, now)
	if frame == nil {
		return self.findings(nil, now, "invalid-source"), nil
	}
	return self.findings(frame, now, ""), nil
}

type hostedSetupFrame map[string]map[string][]jwtRejectionsSample

func parseHostedSetup(raw string, now time.Time) hostedSetupFrame {
	var response struct {
		mimirRangeResponse
		Warnings []string `json:"warnings"`
		Infos    []string `json:"infos"`
	}
	if len(raw) > hostedSetupMaxBytes || !providerConnectionsJsonShape(raw) || json.Unmarshal([]byte(raw), &response) != nil || response.Status != "success" || response.Error != "" || response.Data.ResultType != "matrix" || len(response.Warnings)+len(response.Infos) != 0 || len(response.Data.Result) > 27 {
		return nil
	}
	frame := hostedSetupFrame{"": {}, "round_robin": {}, "us_probe": {}}
	site, publisher := "", ""
	for _, row := range response.Data.Result {
		m := row.Metric
		lane, key := m["lane"], strings.TrimPrefix(m["__name__"], "urnetwork_proxy_test_")
		if m["env"] != "main" || m["host"] == "" || m["job"] != "node" || m["site"] == "" || m["__name__"] != "urnetwork_proxy_test_"+key || frame[lane] == nil {
			return nil
		}
		// one runner in one place: two places are two series, never one
		if site == "" {
			site, publisher = m["site"], m["host"]
		}
		if m["site"] != site || m["host"] != publisher {
			return nil
		}
		counter := false
		switch key {
		case "up", "heartbeat_timestamp_seconds", "start_timestamp_seconds":
			if lane != "" || len(m) != 5 {
				return nil
			}
		case "all_setup_window_samples", "all_setup_window_timeouts", "all_setup_window_age_seconds":
			if lane == "" || len(m) != 6 {
				return nil
			}
		case "all_setup_window_seconds":
			if lane == "" || len(m) != 7 || m["stat"] != "p90" {
				return nil
			}
		case "lane_runs_total":
			if lane == "" || len(m) != 7 {
				return nil
			}
			switch m["outcome"] {
			case "ok", "ready", "ready_timeout", "browser_error", "navigate_timeout", "http_error", "site_refused", "load_timeout":
			default:
				return nil
			}
			key = m["outcome"]
			counter = true
		default:
			return nil
		}
		if _, dup := frame[lane][key]; dup {
			frame[lane][key] = nil
			continue
		}
		points, ok := providerScoreReadPoints(row.Values, now, counter)
		if !ok || points[0].at <= float64(now.Add(-hostedSetupActivity).Unix()) {
			frame[lane][key] = nil
			continue
		}
		frame[lane][key] = points
	}
	if len(frame[""]["up"]) < 2 || len(frame[""]["heartbeat_timestamp_seconds"]) < 2 {
		return nil
	}
	return frame
}

func hostedSetupLast(points []jwtRejectionsSample, stamp float64) (float64, bool) {
	if len(points) == 0 || points[len(points)-1].at != stamp {
		return 0, false
	}
	return points[len(points)-1].value, true
}

type hostedSetupWindow struct{ p90, samples, timeouts, oldestAge float64 }

func (frame hostedSetupFrame) window(lane string, outcomes []string, now time.Time) (hostedSetupWindow, string) {
	var w hostedSetupWindow
	header, fields := frame[""], frame[lane]
	pulses := header["heartbeat_timestamp_seconds"]
	upPoints := header["up"]
	if len(pulses) < 2 || len(upPoints) != len(pulses) {
		return w, "writer-clock-missing"
	}
	last := pulses[len(pulses)-1]
	// The runner's own start, from the same write as its windows. A write of a
	// former process is told apart by it, wherever the runner is.
	started, ok := hostedSetupLast(header["start_timestamp_seconds"], last.at)
	if !ok || started <= 0 || started > last.value {
		return w, "runner-start-missing"
	}
	up, ok := hostedSetupLast(header["up"], last.at)
	end := float64(now.Unix())
	if !ok || up != 1 || last.at > end || last.value > last.at+2 || last.value > end || end-last.at > hostedSetupFresh.Seconds() || end-last.value > hostedSetupFresh.Seconds() || last.value <= started+1 {
		return w, "writer-stopped-or-stale"
	}
	for _, item := range []struct {
		field string
		dest  *float64
	}{{"all_setup_window_samples", &w.samples}, {"all_setup_window_timeouts", &w.timeouts}, {"all_setup_window_seconds", &w.p90}, {"all_setup_window_age_seconds", &w.oldestAge}} {
		*item.dest, ok = hostedSetupLast(fields[item.field], last.at)
		if !ok {
			return w, "unpaired-window"
		}
	}
	// The check's target is defined on a full 100 setups. The source retains
	// old runs indefinitely; an active publisher can keep re-exporting them.
	if w.samples != 100 || w.timeouts > w.samples || math.Trunc(w.timeouts) != w.timeouts || w.oldestAge > hostedSetupMaxAge.Seconds() || last.value-w.oldestAge <= started+1 {
		return w, "immature-old-or-previous-generation-window"
	}
	// The last 100 represent current evidence only after a measured setup
	// advanced during the ten-minute lookback. New writes and create errors
	// alone can continue indefinitely while the measurements stand still.

	starts := header["start_timestamp_seconds"]
	if len(starts) != len(pulses) {
		return w, "runner-start-missing"
	}
	for index, pulse := range pulses {
		// one process wrote them all: two that take turns at the file could
		// otherwise pass while their counts happen to rise
		if starts[index].at != pulse.at || starts[index].value != started {
			return w, "more-than-one-runner"
		}
		if upPoints[index].at != pulse.at || upPoints[index].value != 1 || pulse.value > pulse.at+2 || pulse.at-pulse.value > hostedSetupFresh.Seconds() || pulse.value <= started+1 {
			return w, "unpaired-activity-clocks"
		}
		if index > 0 && pulse.value < pulses[index-1].value {
			return w, "source-reset"
		}
	}
	recent := false
	for _, outcome := range outcomes {
		points := fields[outcome]
		if len(points) != len(pulses) {
			return w, "missing-outcome-census"
		}
		for index, point := range points {
			pulse := pulses[index]
			if point.at != pulse.at {
				return w, "unpaired-activity-clocks"
			}
			if index == 0 {
				continue
			}
			previous := points[index-1]
			if point.value < previous.value || point.value != previous.value && pulse.value == pulses[index-1].value {
				return w, "source-reset"
			}
			if point.value > previous.value && pulse.value > pulses[index-1].value && pulses[index-1].value >= end-hostedSetupActivity.Seconds() {
				recent = true
			}
		}
	}
	if !recent {
		return w, "no-recent-measured-setup"
	}
	return w, ""
}

func (self hostedProxySetupProbe) findings(frame hostedSetupFrame, now time.Time, sourceReason string) []finding {
	var result []finding
	for _, lane := range hostedSetupLanes {
		target := hostedSetupTarget + "/" + lane.name
		var w hostedSetupWindow
		reason := sourceReason
		if reason == "" {
			w, reason = frame.window(lane.name, lane.outcomes, now)
		}
		if reason != "" {
			result = append(result, finding{probeId: self.id(), tier: tierWarn, class: hostedSetupUnknown, target: target, sustain: 1,
				symptom: "The off-site runner cannot establish the current hosted setup percentile for this lane.", observed: "reason=" + reason,
				baseline: "One running proxy-test process supplies one fresh, advancing 100-setup window per lane.",
				action:   "Inspect the proxy-test runner, its held and left-out runs, the copy of its metrics file and the publication to Mimir.", verify: "Require a fresh complete window from the current process and a new measured setup.", playbook: "SIGNALS.md §25.5a"},
				stormClearHold(self.id(), hostedSetupSlow, target))
			continue
		}
		result = append(result, healthyFinding(self.id(), tierWarn, hostedSetupUnknown, target))
		if w.p90 <= lane.target {
			result = append(result, healthyFinding(self.id(), tierWarn, hostedSetupSlow, target))
			continue
		}
		result = append(result, finding{probeId: self.id(), tier: tierWarn, class: hostedSetupSlow, target: target, sustain: 1,
			symptom: "The off-site hosted proxy runner measured slow setup on this lane.", mechanism: "Setup measures time from the successful creation attempt to a parsed trace through the hosted proxy. A readiness timeout contributes its elapsed time.",
			baseline: fmt.Sprintf("The lane's nearest-rank p90 target is at most %.0f seconds across 100 measured setups.", lane.target),
			observed: fmt.Sprintf("p90_seconds=%.3f samples=100 ready_timeouts=%.0f oldest_seconds=%.3f evaluation_unix=%d", w.p90, w.timeouts, w.oldestAge, now.Unix()),
			context:  "Both lanes use one external observer. The window excludes failed creates, interrupted runs and the runs the runner left out because its own direct requests failed or were slow. The trace destination and the observer's own network can affect setup.",
			action:   "Compare hosted creation, ready timeouts, provider selection and the observer's connectivity for the same window.", verify: "Require a full advancing window inside the lane's setup target.", playbook: "SIGNALS.md §25.5a"})
	}
	return result
}
