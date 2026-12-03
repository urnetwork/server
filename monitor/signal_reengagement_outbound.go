package monitor

// Signal reengagement-outbound implements SIGNALS.md §2.22e (QD-1482; server
// controller/reengagement_outbound_controller.go). The re-engagement engine's
// outbound stream mails two campaigns, the Team launch and the Burner and Bot
// relaunch, and its daily scan stops opening a campaign's episodes once a
// wave's complaint rate passes the campaign's stop line, or while Brevo's
// complaint counts do not read. Every scan publishes its judgment of each
// campaign in the process that ran it: urnetwork_reengagement_outbound_stopped,
// urnetwork_reengagement_outbound_complaints_unread and the scan's time,
// urnetwork_reengagement_outbound_judged_timestamp_seconds.
//
// One Mimir query reads each process's last judgment within
// JudgmentMaxAge, the processes that have ended since included, so a deploy
// forgets no judgment and an older process's cannot outvote a newer scan's:
// the newest judgment is the campaign's. It pages while that judgment holds
// the campaign at its stop line, warns while it could not read the counts,
// and is blind while Mimir does not answer or a judgment comes without its
// values. No series or finding names a network, an address or a wave's
// readers: campaigns, processes and counts only.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/urnetwork/server/reengagement"
)

// SIGNALS.md §2.22e maps to signal_reengagement_outbound.go and
// signal_reengagement_outbound_test.go.
func NewReengagementOutboundSignal() Signal {
	return &signalAdapter{
		number: "2.22e", key: "reengagement-outbound", name: "Outbound campaigns held at their complaint stop line",
		probe: reengagementOutboundProbe{settings: DefaultReengagementOutboundSettings()},
	}
}

const reengagementOutboundProbeId = "reengagement/outbound"

// SIGNALS.md §2.22e's classes.
const (
	reengagementOutboundClassStopped          = "reengagement-outbound-stopped"
	reengagementOutboundClassComplaintsUnread = "reengagement-outbound-complaints-unread"
	reengagementOutboundClassUnobservable     = "reengagement-outbound-unobservable"
)

// The judgment's gauges (server controller/reengagement_outbound_controller.go).
const (
	reengagementOutboundStoppedMetric          = "urnetwork_reengagement_outbound_stopped"
	reengagementOutboundComplaintsUnreadMetric = "urnetwork_reengagement_outbound_complaints_unread"
	reengagementOutboundJudgedMetric           = "urnetwork_reengagement_outbound_judged_timestamp_seconds"
)

// The query's partitions.
const (
	reengagementOutboundCheckJudged           = "judged"
	reengagementOutboundCheckStopped          = "stopped"
	reengagementOutboundCheckComplaintsUnread = "complaints_unread"
)

// The outbound campaigns signal's settings. DefaultReengagementOutboundSettings
// is the only source of a default.
type ReengagementOutboundSettings struct {
	// How often the signal reads. The judgments move once a day, at the
	// 02:30 UTC scan: 5 min pages within minutes of it. Must be positive:
	// the registry refuses a signal without a cadence.
	Cadence time.Duration
	// How far back a judgment counts: the query's range over every process's
	// pushed samples, and the judgment's own age. The daily scan judges each
	// campaign every 24 h, and 26 h rides out a scan up to 2 h late. A
	// judgment older than this is no current scan's and holds nothing, so a
	// non-positive age holds none and nothing pages.
	JudgmentMaxAge time.Duration
	// How far a judgment's time may run ahead of the monitor's clock before
	// it reads as malformed: the hosts' clocks agree within 5 min. Zero reads
	// any judgment dated after the monitor's clock as malformed.
	ClockSkewAllowance time.Duration
	// How long one Mimir query may take, in whole seconds: 15 s, as the
	// storage signals'. Under a second sends curl 0, its no limit, leaving
	// the probe's own deadline.
	MimirQueryTimeout time.Duration
	// The most of one Mimir answer read, past which the query fails and the
	// signal reads blind: 256 KiB, far over three series a campaign for each
	// process that ran a scan within the range. Non-positive refuses every
	// answer, so the signal reads blind.
	MimirResponseMaxByteCount int
	// Consecutive observations before the page or the warn opens: 2, riding
	// out one read caught between a scan's gauges. 1 or less opens at the
	// first.
	Sustain int
}

// A new instance on every call.
func DefaultReengagementOutboundSettings() *ReengagementOutboundSettings {
	return &ReengagementOutboundSettings{
		Cadence:                   5 * time.Minute,
		JudgmentMaxAge:            26 * time.Hour,
		ClockSkewAllowance:        5 * time.Minute,
		MimirQueryTimeout:         15 * time.Second,
		MimirResponseMaxByteCount: 256 * 1024,
		Sustain:                   2,
	}
}

// The outbound campaigns probe, at its settings.
type reengagementOutboundProbe struct {
	// nil reads the defaults
	settings *ReengagementOutboundSettings
	// nil queries Mimir
	query sidecarStorageQuery
}

// The probe's alert identity.
func (self reengagementOutboundProbe) id() string { return reengagementOutboundProbeId }

// Its tier: a campaign held at its stop line pages.
func (self reengagementOutboundProbe) tier() string { return tierPage }

// Its cadence, the settings'.
func (self reengagementOutboundProbe) cadence() time.Duration {
	return self.settingsOrDefault().Cadence
}

// The probe's settings, or the defaults where it holds none.
func (self reengagementOutboundProbe) settingsOrDefault() *ReengagementOutboundSettings {
	if self.settings == nil {
		return DefaultReengagementOutboundSettings()
	}
	return self.settings
}

// The one query: each process's last judgment of each campaign within the
// window, its time the largest it pushed, so a process that ended since
// still counts.
func reengagementOutboundQuery(environment string, window time.Duration) string {
	read := func(function string, metric string, check string) string {
		return sidecarStorageTag(
			"max by (campaign, host, instance) ("+function+"("+sidecarStorageSelector(environment, metric, `instance!=""`)+sidecarStorageRange(window)+"))",
			check,
		)
	}
	return sidecarStorageJoin(
		read("max_over_time", reengagementOutboundJudgedMetric, reengagementOutboundCheckJudged),
		read("last_over_time", reengagementOutboundStoppedMetric, reengagementOutboundCheckStopped),
		read("last_over_time", reengagementOutboundComplaintsUnreadMetric, reengagementOutboundCheckComplaintsUnread),
	)
}

// The production query: curl to the loopback Mimir on the first services
// host that answers, the storage signals' path, at the settings' bounds.
func (self reengagementOutboundProbe) mimirQuery(ctx context.Context, env *probeEnv, query string) ([]*sidecarStorageSample, error) {
	metricHosts := env.cfg.hostsWithRole("services")
	if len(metricHosts) == 0 {
		return nil, errors.New("no services host in inventory for the loopback Mimir query")
	}
	settings := self.settingsOrDefault()
	limit := settings.MimirResponseMaxByteCount
	command := "curl -fsS --max-time " + strconv.FormatInt(int64(settings.MimirQueryTimeout/time.Second), 10) +
		" --max-filesize " + strconv.Itoa(limit) +
		" --data-urlencode " + shellSingleQuote("query="+query) +
		" --data-urlencode " + shellSingleQuote("time="+strconv.FormatInt(env.now().Unix(), 10)) +
		" 'http://127.0.0.1:3100/prometheus/api/v1/query'"
	output, _, err := mimirShellFirstServiceGateway(ctx, env.runner, metricHosts, nil, command, limit)
	if err != nil {
		return nil, err
	}
	return parseSidecarStorageSamples(output)
}

// Reads every campaign's judgments in one query and judges them at the
// monitor's clock; a query that fails reads blind, never healthy.
func (self reengagementOutboundProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	settings := self.settingsOrDefault()
	query := self.query
	if query == nil {
		query = self.mimirQuery
	}
	samples, err := query(ctx, env, reengagementOutboundQuery(env.cfg.env, settings.JudgmentMaxAge))
	if err != nil {
		return []finding{self.unobservableFinding(reengagement.StreamOutbound, "mimir",
			"the outbound campaigns' judgments did not read from Mimir, so a campaign held at its stop line cannot be seen", err.Error())}, nil
	}
	return self.evaluate(settings, env.now(), samples), nil
}

// One process's last judgment of a campaign.
type reengagementOutboundJudgment struct {
	judgedAt            float64
	hasJudgedAt         bool
	stopped             float64
	hasStopped          bool
	complaintsUnread    float64
	hasComplaintsUnread bool
}

// The findings for every campaign from one query's samples at now.
func (self reengagementOutboundProbe) evaluate(settings *ReengagementOutboundSettings, now time.Time, samples []*sidecarStorageSample) []finding {
	// campaign -> process -> its last judgment
	campaignJudgments := map[string]map[string]*reengagementOutboundJudgment{}
	for _, sample := range samples {
		campaign := sample.label("campaign")
		process := sample.label("host") + "/" + sample.label("instance")
		judgments, ok := campaignJudgments[campaign]
		if !ok {
			judgments = map[string]*reengagementOutboundJudgment{}
			campaignJudgments[campaign] = judgments
		}
		judgment, ok := judgments[process]
		if !ok {
			judgment = &reengagementOutboundJudgment{}
			judgments[process] = judgment
		}
		switch sample.check {
		case reengagementOutboundCheckJudged:
			judgment.judgedAt, judgment.hasJudgedAt = sample.value, true
		case reengagementOutboundCheckStopped:
			judgment.stopped, judgment.hasStopped = sample.value, true
		case reengagementOutboundCheckComplaintsUnread:
			judgment.complaintsUnread, judgment.hasComplaintsUnread = sample.value, true
		}
	}
	findings := []finding{}
	for _, campaign := range reengagement.OutboundCampaigns() {
		findings = append(findings, self.judge(settings, now, campaign, campaignJudgments[campaign])...)
	}
	return findings
}

// The campaign's findings from its processes' judgments: the newest is the
// campaign's. Processes that judged at the same second agree or the stricter
// reading wins.
func (self reengagementOutboundProbe) judge(settings *ReengagementOutboundSettings, now time.Time, campaign string, judgments map[string]*reengagementOutboundJudgment) []finding {
	target := reengagement.StreamOutbound + "." + campaign
	healthy := []finding{
		healthyFinding(reengagementOutboundProbeId, tierPage, reengagementOutboundClassStopped, target),
		healthyFinding(reengagementOutboundProbeId, tierWarn, reengagementOutboundClassComplaintsUnread, target),
	}
	newest := math.Inf(-1)
	for _, judgment := range judgments {
		if !judgment.hasJudgedAt {
			// a process with no time judged nothing this signal can order
			continue
		}
		if math.IsNaN(judgment.judgedAt) || math.IsInf(judgment.judgedAt, 0) || judgment.judgedAt <= 0 {
			return []finding{self.unobservableFinding(target, "judgment",
				"a process published a judgment of the "+campaign+" campaign with no valid time", fmt.Sprintf("judged_at=%v", judgment.judgedAt))}
		}
		newest = max(newest, judgment.judgedAt)
	}
	if math.IsInf(newest, -1) {
		// no scan judged the campaign within the range: nothing holds it
		return healthy
	}
	judgedAt := time.Unix(int64(newest), 0).UTC()
	if now.Add(settings.ClockSkewAllowance).Before(judgedAt) {
		return []finding{self.unobservableFinding(target, "judgment",
			"the newest judgment of the "+campaign+" campaign is dated ahead of the monitor's clock",
			"judged_at="+judgedAt.Format(time.RFC3339))}
	}
	age := now.Sub(judgedAt)
	if settings.JudgmentMaxAge < age {
		return healthy
	}
	stopped, complaintsUnread := false, false
	processes := 0
	valid := func(value float64, has bool) bool {
		return has && (value == 0 || value == 1)
	}
	for _, judgment := range judgments {
		if !judgment.hasJudgedAt || judgment.judgedAt != newest {
			continue
		}
		processes++
		if !valid(judgment.stopped, judgment.hasStopped) || !valid(judgment.complaintsUnread, judgment.hasComplaintsUnread) {
			return []finding{self.unobservableFinding(target, "judgment",
				"the newest judgment of the "+campaign+" campaign came without its stopped or complaints-unread value",
				fmt.Sprintf("judged_at=%s stopped=%v/%t complaints_unread=%v/%t", judgedAt.Format(time.RFC3339),
					judgment.stopped, judgment.hasStopped, judgment.complaintsUnread, judgment.hasComplaintsUnread))}
		}
		stopped = stopped || judgment.stopped == 1
		complaintsUnread = complaintsUnread || judgment.complaintsUnread == 1
	}
	observed := fmt.Sprintf("campaign=%s judged_at=%s judgment_age=%s stopped=%t complaints_unread=%t judging_processes=%d",
		campaign, judgedAt.Format(time.RFC3339), age.Round(time.Minute), stopped, complaintsUnread, processes)
	findings := []finding{}
	if stopped {
		findings = append(findings, finding{
			probeId: reengagementOutboundProbeId, tier: tierPage, class: reengagementOutboundClassStopped, target: target,
			sustain: settings.Sustain,
			symptom: fmt.Sprintf("The outbound stream's latest scan (%s) held the %s campaign at its complaint stop line: a wave's complaint rate passed it, and the scan opens none of the campaign's episodes",
				judgedAt.Format(time.RFC3339), campaign),
			mechanism: "Each daily scan reads Brevo's spam reports of every wave the campaign mailed within its lookback (the wave's tag, anonymous reports included) over the sends Brevo was asked for, and holds the campaign once one wave, or its waves together, pass the stop line (reengagement.yml outbound.<campaign>.stop_line: 0.08% for the Team launch, the house line, and 0.1% for the relaunch). Opened episodes keep running their steps; team_3_reply has its own, lower line. The scan judges again every day from the counts, so the hold lasts while the wave stays within the lookback.",
			baseline:  "Every wave of the campaign under its complaint stop line.",
			observed:  observed,
			evidence:  "Mimir: each process's last urnetwork_reengagement_outbound_stopped and urnetwork_reengagement_outbound_judged_timestamp_seconds within the range; the newest judgment is the campaign's. No network, address or reader is read.",
			context:   "The taskworker logs which wave passed the line and its spam reports over its sends in its [reengagement]outbound " + campaign + " stopped line; the onboarding dashboard's outbound row charts the scan's outcomes. The house's other stop lines (bounces 1.5%, unsubscribes 0.8%) are read on Brevo's report by hand.",
			action:    "Read the [reengagement]outbound " + campaign + " stopped line in the taskworker's logs and the wave's tag in Brevo, and find why readers complained (the copy, the audience, the addresses' age) before another wave goes. To end the campaign, switch its first step off or end its experiment in reengagement.yml. Move the stop line only on the owner's word; never mail the campaign's readers another way.",
			verify:    "A later scan judges the campaign under its line, or the campaign is switched off: the newest judgment reads stopped 0.",
			playbook:  "SIGNALS.md §2.22e; mmm/outbound/PLAN.md §3 and §4",
		})
	} else {
		findings = append(findings, healthy[0])
	}
	if complaintsUnread {
		findings = append(findings, finding{
			probeId: reengagementOutboundProbeId, tier: tierWarn, class: reengagementOutboundClassComplaintsUnread, target: target,
			sustain: settings.Sustain,
			symptom: fmt.Sprintf("The outbound stream's latest scan (%s) could not read Brevo's complaint counts for the %s campaign and opened none of its episodes",
				judgedAt.Format(time.RFC3339), campaign),
			mechanism: "A stop line that cannot be read holds its campaign (fail closed): the scan reads Brevo's aggregated report of each wave's tag (GET /v3/smtp/statistics/aggregatedReport) and opens nothing for the campaign when a read fails. team_3_reply waits on the same counts.",
			baseline:  "Every scan reads the complaint counts of each wave the campaign mailed.",
			observed:  observed,
			evidence:  "Mimir: each process's last urnetwork_reengagement_outbound_complaints_unread and urnetwork_reengagement_outbound_judged_timestamp_seconds within the range; the newest judgment is the campaign's.",
			context:   "The taskworker's [reengagement]outbound " + campaign + " opens nothing today line carries the read's error. The live report's shape and date-range limits were tested only against a stand-in when the stream was built.",
			action:    "Read that line for the cause: the Brevo key (vault brevo.yml), Brevo's rate limits or an outage, or a changed response shape, and repair the read. Never switch the stop line off to let the campaign run.",
			verify:    "A later scan reads the counts: the newest judgment reads complaints unread 0.",
			playbook:  "SIGNALS.md §2.22e",
		})
	} else {
		findings = append(findings, healthy[1])
	}
	return findings
}

// What did not read, which holds the signal's other findings open.
func (self reengagementOutboundProbe) unobservableFinding(target string, frame string, symptom string, observed string) finding {
	return finding{
		probeId: reengagementOutboundProbeId, tier: tierWarn, class: reengagementOutboundClassUnobservable, target: target, frame: frame,
		sustain: 1, unobservable: true,
		symptom:  symptom,
		observed: observed,
		action:   "Restore the Mimir read through a services host, or the taskworker's push of the outbound gauges; until then a campaign held at its stop line cannot page.",
		verify:   "The signal reads every campaign's newest judgment.",
		playbook: "SIGNALS.md §2.22e",
	}
}
