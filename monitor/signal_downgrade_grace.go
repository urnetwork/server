package monitor

// Signal downgrade-grace implements SIGNALS.md §35.1 (storage-grace-monitor; DESIGN.md §19.8's warn row for the
// downgrade grace, §19.4's grace pass, D-OPS-23; owner decision 816). Every 5 min one Postgres aggregate reads the
// graces taskworker's hourly downgrade grace pass (model.RunDowngradeGracePass) keeps in network_quota_state, at this
// watcher's clock. It counts the graces of networks that hold no pro balance in window, as the pass finds them from
// the balances: a network that paid again is out of its grace at once, before the pass clears its columns.
//
//   - downgrade-grace-deletion-late: a network still in its grace a day past grace_end_time. Postgres holds no repo
//     state, so a grace that still stands reads as repos not yet shredding. A grace's columns are cleared only when
//     its network pays again or its deletion is done, so the row also holds for a network whose repos are all
//     shredding a day past its end, and while nothing queues the deletion every network at its end stays here: it
//     errs toward warning, never toward silence;
//   - downgrade-grace-warning-late: a grace with a warning lead still owed a day past its mark, the mark being
//     grace_end_time less the longest lead below grace_warned_lead_days (a lapse's 30, 7 and 1 days, a chosen
//     downgrade's 7 and 1, model.DefaultDowngradeGraceSettings; a kind not set reads as a lapse). The pass moves the
//     end when a first warning goes late, so the mark moves with it and only a warning that does not go keeps this
//     open;
//   - downgrade-grace-kind-unknown: a grace whose kind is still unset a day past its fall: the market gave no reason
//     within the day the pass reads it for, and the grace reads as a lapse. The fall is the grace's own, since an
//     unset kind's end is still the one written at its start, the fall plus a lapse's grace. The pass sets such a kind
//     a lapse at its next run and keeps no mark of why, so the finding lasts from the day's end to that run, about
//     an hour at most, and opens at one read; a watcher whose reads all miss that time does not see it, and one that
//     stands longer is a pass that does not reach the network;
//   - downgrade-grace-unobservable: the Postgres read failed or answered another shape, or the env's sidecar.yml did
//     not read.
//
// Each class warns only while sidecar.yml's downgrade_grace reads on (server.CurrentSidecarConfig, as taskworker reads
// it); in observe and warn no Postgres is read and every class reports healthy, so a finding opened under on clears
// when the mode goes back.

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func NewDowngradeGraceSignal() Signal {
	return &signalAdapter{
		number: "35.1", key: "downgrade-grace", name: "the downgrade grace pass's deletions, warnings and kinds",
		probe: newDowngradeGraceProbe(),
	}
}

const downgradeGraceProbeId = "storage/downgrade-grace"

// SIGNALS.md §35.1's classes.
const (
	downgradeGraceClassDeletionLate = "downgrade-grace-deletion-late"
	downgradeGraceClassWarningLate  = "downgrade-grace-warning-late"
	downgradeGraceClassKindUnknown  = "downgrade-grace-kind-unknown"
	downgradeGraceClassUnobservable = "downgrade-grace-unobservable"
)

// The targets of the signal's findings: the graces, and the env's sidecar.yml for a mode that did not read.
const (
	downgradeGraceTargetGraces        = "network_quota_state"
	downgradeGraceTargetSidecarConfig = "sidecar.yml"
)

// The signal's tunables. Every limit is a field (QD-702).
type DowngradeGraceMonitorSettings struct {
	// How long past a grace's end its deletion may wait: a day (§19.8).
	DeletionLate time.Duration
	// How long past its mark a warning may wait: a day (§19.8).
	WarningLate time.Duration
	// How long past the fall a kind may stay unset: the day the pass reads the market for (§19.8's "in a day").
	KindUnknownAfter time.Duration
	// A lapse's grace, which dates the fall of a grace whose kind is unset: its end is still the fall plus this.
	LapseGrace time.Duration
	// The warnings' leads in days, as the pass sends them.
	LapseLeadDays  []int
	ChosenLeadDays []int
	// Consecutive runs a late deletion or warning must hold before it opens.
	WarnSustain int
	// Consecutive runs an unset kind must hold before it opens: one, since the pass sets it at its next run.
	KindUnknownSustain int
	Cadence            time.Duration
}

func DefaultDowngradeGraceMonitorSettings() *DowngradeGraceMonitorSettings {
	pass := model.DefaultDowngradeGraceSettings()
	return &DowngradeGraceMonitorSettings{
		DeletionLate:       24 * time.Hour,
		WarningLate:        24 * time.Hour,
		KindUnknownAfter:   pass.KindReadMax,
		LapseGrace:         model.DefaultNetworkDowngradeGraceSettings().LapseGrace,
		LapseLeadDays:      pass.LapseLeadDays,
		ChosenLeadDays:     pass.ChosenLeadDays,
		WarnSustain:        2,
		KindUnknownSustain: 1,
		Cadence:            5 * time.Minute,
	}
}

type downgradeGraceProbe struct {
	settings *DowngradeGraceMonitorSettings
	// nil reads the mode through server's loader (readSidecarDowngradeGraceMode)
	readMode func() (server.SidecarDowngradeGraceMode, error)
}

func newDowngradeGraceProbe() *downgradeGraceProbe {
	return &downgradeGraceProbe{settings: DefaultDowngradeGraceMonitorSettings()}
}

func (self *downgradeGraceProbe) id() string             { return downgradeGraceProbeId }
func (self *downgradeGraceProbe) tier() string           { return tierWarn }
func (self *downgradeGraceProbe) cadence() time.Duration { return self.settings.Cadence }

// The mode as every service reads the env's sidecar.yml. Only a loader that panics is an error; a file that is absent
// or does not parse reads observe there, which warns nothing.
func readSidecarDowngradeGraceMode() (mode server.SidecarDowngradeGraceMode, returnErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			mode, returnErr = server.SidecarDowngradeGraceObserve, fmt.Errorf("server's sidecar.yml loader failed: %v", recovered)
		}
	}()
	return server.CurrentSidecarConfig().DowngradeGraceMode(), nil
}

// One class's late networks in one read.
type downgradeGraceLate struct {
	count int64
	// one of them, the lowest id; "" with none
	networkId string
	// how far the furthest of them is past its end, mark or fall; zero with none
	past time.Duration
}

// One read's late networks by class, and the graces it counted them in.
type downgradeGraceCounts struct {
	deletionLate downgradeGraceLate
	warningLate  downgradeGraceLate
	kindUnknown  downgradeGraceLate
	graceCount   int64
}

var downgradeGraceKindPattern = regexp.MustCompile(`^[a-z_]+$`)

// A network id as Postgres prints a uuid.
var downgradeGraceNetworkIdPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// The leads as a Postgres int array. A lead that is not a positive count of days is no lead.
func downgradeGraceLeadArray(leadDays []int) (string, error) {
	parts := make([]string, 0, len(leadDays))
	for _, leadDay := range leadDays {
		if leadDay <= 0 {
			return "", fmt.Errorf("a warning lead of %d days", leadDay)
		}
		parts = append(parts, strconv.Itoa(leadDay))
	}
	return "ARRAY[" + strings.Join(parts, ",") + "]::int[]", nil
}

// A limit in whole seconds. A limit below zero is no limit.
func downgradeGraceSeconds(name string, limit time.Duration) (string, error) {
	if limit < 0 {
		return "", fmt.Errorf("%s of %s", name, limit)
	}
	return strconv.FormatInt(int64(limit/time.Second), 10), nil
}

// The one aggregate at now: for each class its count, its lowest network id and how many seconds its furthest network
// is past its end, mark or fall, then the count of graces. Every value is formatted here, from the clock, the settings
// and model's kind constant, so no outside text reaches the statement. It reads network_quota_state through its
// partial index on the graces, and for each grace the balances of its network alone, by their network: whether it paid
// is read in the select list, which Postgres runs once a grace and never as a join over every balance.
func downgradeGraceQuery(now time.Time, settings *DowngradeGraceMonitorSettings) (string, error) {
	chosen := model.NetworkDowngradeGraceKindChosen
	if !downgradeGraceKindPattern.MatchString(chosen) {
		return "", fmt.Errorf("unexpected grace kind %q", chosen)
	}
	deletionLate, err := downgradeGraceSeconds("DeletionLate", settings.DeletionLate)
	if err != nil {
		return "", err
	}
	warningLate, err := downgradeGraceSeconds("WarningLate", settings.WarningLate)
	if err != nil {
		return "", err
	}
	kindUnknownAfter, err := downgradeGraceSeconds("KindUnknownAfter", settings.KindUnknownAfter)
	if err != nil {
		return "", err
	}
	lapseGrace, err := downgradeGraceSeconds("LapseGrace", settings.LapseGrace)
	if err != nil {
		return "", err
	}
	lapseLeads, err := downgradeGraceLeadArray(settings.LapseLeadDays)
	if err != nil {
		return "", err
	}
	chosenLeads, err := downgradeGraceLeadArray(settings.ChosenLeadDays)
	if err != nil {
		return "", err
	}
	// the columns are timestamp in UTC, as server writes them
	nowSql := "'" + now.UTC().Format("2006-01-02 15:04:05.999999") + "'::timestamp"
	return `
		WITH grace AS (
			SELECT
				q.network_id,
				q.grace_kind,
				extract(epoch FROM (` + nowSql + ` - q.grace_end_time)) AS past_end,
				(
					SELECT max(owed.lead_days)
					FROM unnest(
						CASE WHEN q.grace_kind = '` + chosen + `' THEN ` + chosenLeads + `
						ELSE ` + lapseLeads + ` END
					) AS owed(lead_days)
					WHERE owed.lead_days < coalesce(q.grace_warned_lead_days, 2147483647)
				) AS next_lead_days,
				EXISTS (
					SELECT 1
					FROM transfer_balance b
					WHERE
						b.network_id = q.network_id AND
						b.pro = true AND
						b.start_time <= ` + nowSql + ` AND
						` + nowSql + ` < b.end_time
				) AS paid
			FROM network_quota_state q
			WHERE q.grace_end_time IS NOT NULL
		), past AS (
			SELECT
				network_id,
				past_end,
				past_end + next_lead_days::bigint * 86400 AS past_mark,
				CASE WHEN grace_kind IS NULL THEN past_end + ` + lapseGrace + ` END AS past_fall
			FROM grace
			WHERE NOT paid
		), late AS (
			SELECT
				network_id,
				past_end,
				past_mark,
				past_fall,
				` + deletionLate + ` <= past_end AS deletion_late,
				coalesce(` + warningLate + ` <= past_mark, false) AS warning_late,
				coalesce(` + kindUnknownAfter + ` <= past_fall, false) AS kind_unknown
			FROM past
		)
		SELECT
			count(*) FILTER (WHERE deletion_late),
			coalesce(min(network_id::text) FILTER (WHERE deletion_late), ''),
			coalesce(floor(max(past_end) FILTER (WHERE deletion_late)), 0)::bigint,
			count(*) FILTER (WHERE warning_late),
			coalesce(min(network_id::text) FILTER (WHERE warning_late), ''),
			coalesce(floor(max(past_mark) FILTER (WHERE warning_late)), 0)::bigint,
			count(*) FILTER (WHERE kind_unknown),
			coalesce(min(network_id::text) FILTER (WHERE kind_unknown), ''),
			coalesce(floor(max(past_fall) FILTER (WHERE kind_unknown)), 0)::bigint,
			count(*)
		FROM late;
	`, nil
}

// The aggregate's one row. A count that is no count, a class counting more than the graces, or a class whose network
// id does not match its count is no answer.
func parseDowngradeGraceCounts(rows []pgRow) (*downgradeGraceCounts, error) {
	row, err := pgAggregateRow(rows, 10)
	if err != nil {
		return nil, err
	}
	count := func(column int) (int64, error) {
		value, err := strconv.ParseInt(row.str(column), 10, 64)
		if err != nil || value < 0 {
			return 0, fmt.Errorf("invalid response for the downgrade grace aggregate: column %d", column)
		}
		return value, nil
	}
	counts := &downgradeGraceCounts{}
	if counts.graceCount, err = count(9); err != nil {
		return nil, err
	}
	for i, late := range []*downgradeGraceLate{&counts.deletionLate, &counts.warningLate, &counts.kindUnknown} {
		column := 3 * i
		if late.count, err = count(column); err != nil {
			return nil, err
		}
		late.networkId = row.str(column + 1)
		pastSeconds, err := count(column + 2)
		if err != nil {
			return nil, err
		}
		late.past = time.Duration(min(pastSeconds, math.MaxInt64/int64(time.Second))) * time.Second
		switch {
		case counts.graceCount < late.count:
			return nil, fmt.Errorf("invalid response for the downgrade grace aggregate: column %d counts more than the graces", column)
		case late.count == 0 && (late.networkId != "" || 0 < pastSeconds):
			return nil, fmt.Errorf("invalid response for the downgrade grace aggregate: column %d names a network it does not count", column)
		case 0 < late.count && !downgradeGraceNetworkIdPattern.MatchString(late.networkId):
			return nil, fmt.Errorf("invalid response for the downgrade grace aggregate: column %d names no network", column+1)
		}
	}
	return counts, nil
}

func (self *downgradeGraceProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	readMode := self.readMode
	if readMode == nil {
		readMode = readSidecarDowngradeGraceMode
	}
	mode, err := readMode()
	if err != nil {
		return []finding{self.graceFinding(downgradeGraceClassUnobservable, downgradeGraceTargetSidecarConfig,
			"the env's sidecar.yml did not read, so whether downgrade_grace is on is unknown", err.Error())}, nil
	}
	findings := []finding{healthyFinding(downgradeGraceProbeId, tierWarn, downgradeGraceClassUnobservable, downgradeGraceTargetSidecarConfig)}
	if mode != server.SidecarDowngradeGraceOn {
		// observe and warn: nothing is read and nothing warns
		return append(findings, self.evaluate(nil)...), nil
	}
	query, err := downgradeGraceQuery(env.now(), self.settings)
	if err != nil {
		return nil, err
	}
	rows, err := env.runner.pg(ctx, query)
	var counts *downgradeGraceCounts
	if err == nil {
		counts, err = parseDowngradeGraceCounts(rows)
	}
	if err != nil {
		return append(findings, self.graceFinding(downgradeGraceClassUnobservable, downgradeGraceTargetGraces,
			"the graces in network_quota_state did not read from Postgres", err.Error())), nil
	}
	return append(findings, self.evaluate(counts)...), nil
}

// Every finding about the graces from one read's counts. With no counts, as while the mode is not on, every class is
// healthy.
func (self *downgradeGraceProbe) evaluate(counts *downgradeGraceCounts) []finding {
	if counts == nil {
		counts = &downgradeGraceCounts{}
	}
	settings := self.settings
	past := func(late downgradeGraceLate) string {
		return late.past.Round(time.Minute).String()
	}
	findings := []finding{healthyFinding(downgradeGraceProbeId, tierWarn, downgradeGraceClassUnobservable, downgradeGraceTargetGraces)}
	if late := counts.deletionLate; 0 < late.count {
		findings = append(findings, self.graceFinding(downgradeGraceClassDeletionLate, downgradeGraceTargetGraces,
			"a network is still in its downgrade grace a day past its end: its hosted copies are not deleted, and Postgres does not say whether its repos are shredding yet",
			fmt.Sprintf("%d of %d graces past grace_end_time + %s, the furthest %s past its end, e.g. network %s", late.count, counts.graceCount, settings.DeletionLate, past(late), late.networkId)))
	} else {
		findings = append(findings, healthyFinding(downgradeGraceProbeId, tierWarn, downgradeGraceClassDeletionLate, downgradeGraceTargetGraces))
	}
	if late := counts.warningLate; 0 < late.count {
		findings = append(findings, self.graceFinding(downgradeGraceClassWarningLate, downgradeGraceTargetGraces,
			"a downgrade grace warning is unsent a day past its mark",
			fmt.Sprintf("%d of %d graces owe a lead past its mark + %s, the furthest %s past its mark, e.g. network %s", late.count, counts.graceCount, settings.WarningLate, past(late), late.networkId)))
	} else {
		findings = append(findings, healthyFinding(downgradeGraceProbeId, tierWarn, downgradeGraceClassWarningLate, downgradeGraceTargetGraces))
	}
	if late := counts.kindUnknown; 0 < late.count {
		findings = append(findings, self.graceFinding(downgradeGraceClassKindUnknown, downgradeGraceTargetGraces,
			"a fall's grace kind is still unset a day past the fall: the market gave no reason within the day, and the grace reads as a lapse",
			fmt.Sprintf("%d of %d graces with no kind %s past the fall, the furthest %s past its fall, e.g. network %s", late.count, counts.graceCount, settings.KindUnknownAfter, past(late), late.networkId)))
	} else {
		findings = append(findings, healthyFinding(downgradeGraceProbeId, tierWarn, downgradeGraceClassKindUnknown, downgradeGraceTargetGraces))
	}
	return findings
}

// A finding of class at target, sustained as the class is.
func (self *downgradeGraceProbe) graceFinding(class string, target string, symptom string, observed string) finding {
	finding := finding{
		probeId:  downgradeGraceProbeId,
		tier:     tierWarn,
		class:    class,
		target:   target,
		symptom:  symptom,
		observed: observed,
		sustain:  self.settings.WarnSustain,
		playbook: "SIGNALS.md §35.1; DESIGN.md §19.4's downgrade grace, §19.8, D-OPS-23",
	}
	switch class {
	case downgradeGraceClassDeletionLate:
		finding.action = "Read taskworker's quota_downgrade_grace_pass logs and urnetwork_downgrade_grace_overdue{reason}: warnings means a lead is unsent (see downgrade-grace-warning-late) or the last lead's day is not over, mode that taskworker reads a downgrade_grace other than on, queue that the deletion did not queue, and failed that the network's own step raised, as the pass's log line for it says; with none, the deletion is queued, waits its cluster's turn or is shredding, or the network's log does not read: `sidecarctl network deleted-storage <env> --list` names those. Nothing is deleted while a lead is owed; never delete by hand."
	case downgradeGraceClassWarningLate:
		finding.action = "Read urnetwork_downgrade_grace_warnings_total{result} and the account message outbox: no_recipient means the network has no billing address. The deletion waits for every lead, so a late warning delays it and loses nothing."
	case downgradeGraceClassKindUnknown:
		finding.sustain = self.settings.KindUnknownSustain
		finding.action = "Within about an hour past the day, the pass sets a lapse at its next run and this clears: the network's market gave no reason, and many at once say the market reads fail (the pass's '[quota][grace] end reason not read yet' logs). Past that, taskworker's quota_downgrade_grace_pass is not running or not reaching the network. A lapse is the longer grace, so nothing is deleted sooner."
	case downgradeGraceClassUnobservable:
		finding.sustain = 1
		finding.unobservable = true
	}
	return finding
}
