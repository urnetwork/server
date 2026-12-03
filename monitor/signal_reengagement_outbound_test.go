package monitor

// SIGNALS.md §2.22e on fixture Mimir answers: the newest scan judgment of a
// campaign pages while it holds the campaign at its stop line and warns while
// its complaint counts did not read, whichever process judged; a judgment
// past its age holds nothing; a judgment without its values, or Mimir not
// answering, is blind.

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var reengagementOutboundTestNow = time.Date(2026, time.December, 10, 2, 40, 0, 0, time.UTC)

// One process's judgment of a campaign as the query tags it.
func reengagementOutboundTestJudgment(campaign string, process string, judgedAt time.Time, stopped float64, complaintsUnread float64) []*sidecarStorageSample {
	labels := []string{"campaign", campaign, "host", "taskworker-" + process, "instance", "instance-" + process}
	return []*sidecarStorageSample{
		sidecarStorageTestSample(reengagementOutboundCheckJudged, float64(judgedAt.Unix()), labels...),
		sidecarStorageTestSample(reengagementOutboundCheckStopped, stopped, labels...),
		sidecarStorageTestSample(reengagementOutboundCheckComplaintsUnread, complaintsUnread, labels...),
	}
}

// Both campaigns judged by today's 02:30 scan in one process, the team
// campaign as given and the relaunch under its line.
func reengagementOutboundTestScan(stopped float64, complaintsUnread float64) []*sidecarStorageSample {
	scanAt := reengagementOutboundTestNow.Add(-10 * time.Minute)
	return slices.Concat(
		reengagementOutboundTestJudgment("team", "a", scanAt, stopped, complaintsUnread),
		reengagementOutboundTestJudgment("relaunch", "a", scanAt, 0, 0),
	)
}

func evaluateReengagementOutbound(samples []*sidecarStorageSample, now time.Time) []finding {
	return reengagementOutboundProbe{settings: DefaultReengagementOutboundSettings()}.evaluate(DefaultReengagementOutboundSettings(), now, samples)
}

func reengagementOutboundTestFinding(t *testing.T, findings []finding, class string, target string) finding {
	t.Helper()
	for _, finding := range findings {
		if finding.class == class && finding.target == target && !finding.healthy {
			return finding
		}
	}
	t.Fatalf("no %s %s among %v", class, target, sidecarStorageTestRaised(findings))
	return finding{}
}

// The scan held the team campaign at its stop line: a page on Slack, not one
// of §19.8's rota rows. The relaunch, under its line, raises nothing.
func TestReengagementOutboundStoppedJudgmentPages(t *testing.T) {
	findings := evaluateReengagementOutbound(reengagementOutboundTestScan(1, 0), reengagementOutboundTestNow)
	requireSidecarStorageRaised(t, findings, "reengagement-outbound-stopped outbound.team")
	stopped := reengagementOutboundTestFinding(t, findings, reengagementOutboundClassStopped, "outbound.team")
	if stopped.tier != tierPage || stopped.sustain != 2 || stopped.isUnobservable() {
		t.Errorf("finding %+v", stopped)
	}
	for _, want := range []string{"campaign=team", "stopped=true", "judging_processes=1", "judgment_age=10m0s"} {
		if !strings.Contains(stopped.observed, want) {
			t.Errorf("observed %q lacks %s", stopped.observed, want)
		}
	}
	alerts := sidecarStorageTestAlerts(NewReengagementOutboundSignal(), findings, func() time.Time { return reengagementOutboundTestNow })
	if len(alerts) != 1 || alerts[0].Severity != SeverityPage || alerts[0].Class != reengagementOutboundClassStopped || alerts[0].unobservable {
		t.Fatalf("alerts %+v", alerts)
	}
	for _, row := range pageClasses {
		if row.class == reengagementOutboundClassStopped {
			t.Error("the outbound page is a §19.8 rota row")
		}
	}
	// the stream off, or every campaign under its line: nothing
	requireSidecarStorageRaised(t, evaluateReengagementOutbound(reengagementOutboundTestScan(0, 0), reengagementOutboundTestNow))
}

// The newest judgment is the campaign's, whichever process made it: an older
// process still pushing its stop cannot outvote a newer scan under the line,
// and a newer stop pages over an older clear. A process that publishes no
// time judged nothing that can be ordered.
func TestReengagementOutboundNewestJudgmentWins(t *testing.T) {
	yesterday := reengagementOutboundTestNow.Add(-24*time.Hour - 10*time.Minute)
	today := reengagementOutboundTestNow.Add(-10 * time.Minute)

	cleared := slices.Concat(
		reengagementOutboundTestJudgment("team", "old", yesterday, 1, 0),
		reengagementOutboundTestJudgment("team", "new", today, 0, 0),
	)
	requireSidecarStorageRaised(t, evaluateReengagementOutbound(cleared, reengagementOutboundTestNow))

	stoppedAgain := slices.Concat(
		reengagementOutboundTestJudgment("team", "old", yesterday, 0, 0),
		reengagementOutboundTestJudgment("team", "new", today, 1, 0),
	)
	requireSidecarStorageRaised(t, evaluateReengagementOutbound(stoppedAgain, reengagementOutboundTestNow), "reengagement-outbound-stopped outbound.team")

	// two processes at the same second: the stricter reading wins
	tied := slices.Concat(
		reengagementOutboundTestJudgment("team", "a", today, 0, 0),
		reengagementOutboundTestJudgment("team", "b", today, 1, 0),
	)
	findings := evaluateReengagementOutbound(tied, reengagementOutboundTestNow)
	requireSidecarStorageRaised(t, findings, "reengagement-outbound-stopped outbound.team")
	if stopped := reengagementOutboundTestFinding(t, findings, reengagementOutboundClassStopped, "outbound.team"); !strings.Contains(stopped.observed, "judging_processes=2") {
		t.Errorf("observed %q", stopped.observed)
	}

	untimed := slices.Concat(
		reengagementOutboundTestJudgment("team", "new", today, 0, 0),
		[]*sidecarStorageSample{sidecarStorageTestSample(reengagementOutboundCheckStopped, 1, "campaign", "team", "host", "taskworker-x", "instance", "instance-x")},
	)
	requireSidecarStorageRaised(t, evaluateReengagementOutbound(untimed, reengagementOutboundTestNow))
}

// A judgment past 26 h is no current scan's: a stop the scans stopped judging
// holds nothing, and one exactly 26 h old still pages.
func TestReengagementOutboundJudgmentPastItsAgeHoldsNothing(t *testing.T) {
	judgedAt := reengagementOutboundTestNow.Add(-26 * time.Hour)
	samples := reengagementOutboundTestJudgment("team", "a", judgedAt, 1, 0)
	requireSidecarStorageRaised(t, evaluateReengagementOutbound(samples, reengagementOutboundTestNow), "reengagement-outbound-stopped outbound.team")
	requireSidecarStorageRaised(t, evaluateReengagementOutbound(samples, reengagementOutboundTestNow.Add(time.Second)))
	// no judgment at all: nothing judged the campaign since the processes started
	requireSidecarStorageRaised(t, evaluateReengagementOutbound(nil, reengagementOutboundTestNow))
}

// Counts that did not read hold the campaign: a warn, not a page.
func TestReengagementOutboundUnreadComplaintsWarn(t *testing.T) {
	findings := evaluateReengagementOutbound(reengagementOutboundTestScan(0, 1), reengagementOutboundTestNow)
	requireSidecarStorageRaised(t, findings, "reengagement-outbound-complaints-unread outbound.team")
	unread := reengagementOutboundTestFinding(t, findings, reengagementOutboundClassComplaintsUnread, "outbound.team")
	if unread.tier != tierWarn || unread.isUnobservable() || !strings.Contains(unread.action, "Never switch the stop line off") {
		t.Errorf("finding %+v", unread)
	}
}

// A newest judgment without a valid time or without its two values, and
// Mimir not answering, are blind, never a clear.
func TestReengagementOutboundMalformedJudgmentsAreBlind(t *testing.T) {
	today := reengagementOutboundTestNow.Add(-10 * time.Minute)
	labels := []string{"campaign", "team", "host", "taskworker-a", "instance", "instance-a"}
	cases := map[string][]*sidecarStorageSample{
		"no stopped value": {
			sidecarStorageTestSample(reengagementOutboundCheckJudged, float64(today.Unix()), labels...),
			sidecarStorageTestSample(reengagementOutboundCheckComplaintsUnread, 0, labels...),
		},
		"no complaints value": {
			sidecarStorageTestSample(reengagementOutboundCheckJudged, float64(today.Unix()), labels...),
			sidecarStorageTestSample(reengagementOutboundCheckStopped, 1, labels...),
		},
		"a stopped value of 2":        reengagementOutboundTestJudgment("team", "a", today, 2, 0),
		"a complaints value of NaN":   reengagementOutboundTestJudgment("team", "a", today, 0, math.NaN()),
		"dated an hour ahead":         reengagementOutboundTestJudgment("team", "a", reengagementOutboundTestNow.Add(time.Hour), 0, 0),
		"no time":                     reengagementOutboundTestJudgment("team", "a", time.Unix(0, 0), 0, 0),
		"a time that is not a number": append(reengagementOutboundTestJudgment("team", "b", today, 0, 0), sidecarStorageTestSample(reengagementOutboundCheckJudged, math.Inf(1), labels...)),
	}
	for name, samples := range cases {
		findings := evaluateReengagementOutbound(samples, reengagementOutboundTestNow)
		raised := sidecarStorageTestRaised(findings)
		if !slices.Equal(raised, []string{"reengagement-outbound-unobservable outbound.team"}) {
			t.Errorf("%s: raised %v", name, raised)
			continue
		}
		if blind := reengagementOutboundTestFinding(t, findings, reengagementOutboundClassUnobservable, "outbound.team"); !blind.isUnobservable() || blind.frame != "judgment" {
			t.Errorf("%s: finding %+v", name, blind)
		}
	}
	// a clock a few minutes ahead is within the allowance
	requireSidecarStorageRaised(t, evaluateReengagementOutbound(reengagementOutboundTestJudgment("team", "a", reengagementOutboundTestNow.Add(4*time.Minute), 0, 0), reengagementOutboundTestNow))

	probe := reengagementOutboundProbe{settings: DefaultReengagementOutboundSettings(), query: fixedSidecarStorageQuery(nil, errors.New("no services host"))}
	env := &probeEnv{cfg: &monitorConfig{env: "synthetic"}, now: func() time.Time { return reengagementOutboundTestNow }}
	findings, err := probe.check(t.Context(), env)
	if err != nil {
		t.Fatal(err)
	}
	requireSidecarStorageRaised(t, findings, "reengagement-outbound-unobservable outbound")
	if !findings[0].isUnobservable() || findings[0].frame != "mimir" || !isVisibilityAlertClass(findings[0].class) {
		t.Errorf("finding %+v", findings[0])
	}
}

// One bounded instant query reads every process's last judgment within the
// judgment's age, ended processes included, through a services host's
// loopback Mimir, and its answer reads back into a page.
func TestReengagementOutboundQueryReadsEveryProcessWithinTheRange(t *testing.T) {
	query := reengagementOutboundQuery("synthetic", 26*time.Hour)
	for _, part := range []string{
		`max by (campaign, host, instance) (max_over_time(urnetwork_reengagement_outbound_judged_timestamp_seconds{env="synthetic",instance!=""}[93600s]))`,
		`max by (campaign, host, instance) (last_over_time(urnetwork_reengagement_outbound_stopped{env="synthetic",instance!=""}[93600s]))`,
		`max by (campaign, host, instance) (last_over_time(urnetwork_reengagement_outbound_complaints_unread{env="synthetic",instance!=""}[93600s]))`,
		`"monitor_check","judged"`, `"monitor_check","stopped"`, `"monitor_check","complaints_unread"`,
	} {
		if !strings.Contains(query, part) {
			t.Errorf("the query lacks %s: %s", part, query)
		}
	}

	judgedAt := strconv.FormatInt(reengagementOutboundTestNow.Add(-10*time.Minute).Unix(), 10)
	at := strconv.FormatInt(reengagementOutboundTestNow.Unix(), 10)
	series := func(check string, campaign string, value string) string {
		return `{"metric":{"monitor_check":"` + check + `","campaign":"` + campaign + `","host":"taskworker-a","instance":"instance-a"},"value":[` + at + `,"` + value + `"]}`
	}
	source := &sidecarStorageTestSource{answer: `{"status":"success","data":{"resultType":"vector","result":[` + strings.Join([]string{
		series("judged", "team", judgedAt), series("stopped", "team", "1"), series("complaints_unread", "team", "0"),
		series("judged", "relaunch", judgedAt), series("stopped", "relaunch", "0"), series("complaints_unread", "relaunch", "0"),
	}, ",") + `]}}`}
	env := &probeEnv{
		cfg:    &monitorConfig{env: "synthetic", hosts: []*host{{name: "services-1", roles: []string{"services"}}}},
		runner: &sourceRunner{source: source},
		now:    func() time.Time { return reengagementOutboundTestNow },
	}
	findings, err := reengagementOutboundProbe{settings: DefaultReengagementOutboundSettings()}.check(t.Context(), env)
	if err != nil {
		t.Fatal(err)
	}
	requireSidecarStorageRaised(t, findings, "reengagement-outbound-stopped outbound.team")
	if len(source.commands) != 1 {
		t.Fatalf("%d commands", len(source.commands))
	}
	for _, part := range []string{"--max-time 15", "--max-filesize 262144", "max_over_time(urnetwork_reengagement_outbound_judged_timestamp_seconds", "time=" + at, "http://127.0.0.1:3100/prometheus/api/v1/query"} {
		if !strings.Contains(source.commands[0], part) {
			t.Errorf("the command lacks %s: %s", part, source.commands[0])
		}
	}

	source.answer = `{"status":"error","error":"synthetic refusal"}`
	findings, err = reengagementOutboundProbe{settings: DefaultReengagementOutboundSettings()}.check(t.Context(), env)
	if err != nil {
		t.Fatal(err)
	}
	requireSidecarStorageRaised(t, findings, "reengagement-outbound-unobservable outbound")
}

// The signal is registered at §2.22e on its settings' cadence, and its
// classes are classified: the page and the warn incidents, the blind read
// visibility.
func TestReengagementOutboundSignalRegistered(t *testing.T) {
	found := false
	for _, signal := range NewSignals() {
		if signal.Key() == "reengagement-outbound" {
			found = true
			if signal.Number() != "2.22e" || signal.ID() != reengagementOutboundProbeId || signal.Cadence() != DefaultReengagementOutboundSettings().Cadence {
				t.Errorf("registration number=%s id=%s cadence=%s", signal.Number(), signal.ID(), signal.Cadence())
			}
		}
	}
	if !found {
		t.Fatal("reengagement-outbound is not registered")
	}
	for class, want := range map[string]alertClassKind{
		reengagementOutboundClassStopped:          incidentAlertClass,
		reengagementOutboundClassComplaintsUnread: incidentAlertClass,
		reengagementOutboundClassUnobservable:     visibilityAlertClass,
	} {
		if kind, ok := alertClassKinds[class]; !ok || kind != want {
			t.Errorf("%s classified %v/%t, want %v", class, kind, ok, want)
		}
	}
	settings := &ReengagementOutboundSettings{Cadence: 15 * time.Minute}
	if cadence := (reengagementOutboundProbe{settings: settings}).cadence(); cadence != 15*time.Minute {
		t.Errorf("cadence %s is not the settings'", cadence)
	}
}
