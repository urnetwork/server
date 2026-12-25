package model

// The re-engagement results (mmm/reengagement/PLAN.md "MEASUREMENT"): the
// nightly aggregate the experiment readout reads, reengagement_results_daily,
// and the cohort episodes it is computed from, loaded one cohort day at a
// time. An episode belongs to the UTC day of its first step, a real send or a
// virtual (holdout) send; the windows over its facts are
// reengagement/results.go's.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
)

// ----- results rows -----

// ReengagementResultsRow is one row of reengagement_results_daily: the
// dimension tuple and the counts. Counts are episodes, never events: a network
// counts once per episode, in the cohort day of the episode's first step. The
// JSON names are the contract the analysis (mmm/onboarding/analyze.mjs) reads.
type ReengagementResultsRow struct {
	CohortDay    time.Time `json:"-"`
	CohortDayStr string    `json:"cohort_day"`
	Experiment   string    `json:"experiment"`
	Variant      string    `json:"variant"`
	Stream       string    `json:"stream"`
	Platform     string    `json:"platform"`
	Tier         string    `json:"tier"`
	Exposures    int       `json:"exposures"`
	// VirtualExposures are the exposures whose first step was a virtual send:
	// the holdout
	VirtualExposures int `json:"virtual_exposures"`
	Sent             int `json:"sent"`
	Delivered        int `json:"delivered"`
	LandingClicked   int `json:"landing_clicked"`
	ReasonAnswers    int `json:"reason_answers"`
	Keeps            int `json:"keeps"`
	Reactivation7d   int `json:"reactivation_7d"`
	Reactivation30d  int `json:"reactivation_30d"`
	Retention90d     int `json:"retention_90d"`
	ProRestart30d    int `json:"pro_restart_30d"`
	Unsubscribe      int `json:"unsubscribe"`
	Complaint        int `json:"complaint"`
	HardBounce       int `json:"hard_bounce"`
	// MaturedDays is the cohort day's age in whole days at rollup time: a
	// window of W days has closed for every episode of the day once this is
	// more than W (the first steps fall anywhere in the day)
	MaturedDays int       `json:"matured_days"`
	ComputedAt  time.Time `json:"computed_at"`
	// the decision metrics added after the first columns, last in the JSON:
	// Reactivation14d is reengage_never_1's primary metric
	// (reengagement.EpisodeOutcomes.Reactivation14d), TrialToPaid35d
	// reengage_trial_1's (reengagement.EpisodeOutcomes.TrialToPaid35d)
	Reactivation14d int `json:"reactivation_14d"`
	TrialToPaid35d  int `json:"trial_to_paid_35d"`
	// the outbound campaigns' measures, last (QD-1493;
	// reengagement/results_outbound.go). nil, null in the JSON, is one that was
	// not measured because its source was unavailable, an older release wrote
	// the row, or it is another campaign's measure.
	// Reactivation90d is every stream's. TeammatesInvited21d counts
	// invitations, the rest episodes
	Reactivation90d     *int `json:"reactivation_90d"`
	Teams21d            *int `json:"teams_21d"`
	CliTwoDevices21d    *int `json:"cli_two_devices_21d"`
	TeammatesInvited21d *int `json:"teammates_invited_21d"`
	AnswersMachines     *int `json:"answers_machines"`
	AnswersDomain       *int `json:"answers_domain"`
	AnswersAgents       *int `json:"answers_agents"`
	AnswersFiles        *int `json:"answers_files"`
	AnswersSecurity     *int `json:"answers_security"`
	AnswersOther        *int `json:"answers_other"`
	AnswersBill         *int `json:"answers_bill"`
	AnswersLabs         *int `json:"answers_labs"`
	BurnerAddress14d    *int `json:"burner_address_14d"`
	BotReleased         *int `json:"bot_released"`
}

// One of the outbound campaigns' columns: the measure it holds, and its count
// in a row.
type reengagementMeasureColumn struct {
	measure reengagement.ResultsMeasures
	name    string
	count   func(r *ReengagementResultsRow) **int
}

// The outbound campaigns' columns, in the order the reads and the write name
// them. The two new choices have a separate coverage bit.
func reengagementMeasureColumns() []reengagementMeasureColumn {
	return []reengagementMeasureColumn{
		{measure: reengagement.MeasureReactivation90d, name: "reactivation_90d", count: func(r *ReengagementResultsRow) **int { return &r.Reactivation90d }},
		{measure: reengagement.MeasureTeams, name: "teams_21d", count: func(r *ReengagementResultsRow) **int { return &r.Teams21d }},
		{measure: reengagement.MeasureCliTwoDevices, name: "cli_two_devices_21d", count: func(r *ReengagementResultsRow) **int { return &r.CliTwoDevices21d }},
		{measure: reengagement.MeasureTeammatesInvited, name: "teammates_invited_21d", count: func(r *ReengagementResultsRow) **int { return &r.TeammatesInvited21d }},
		{measure: reengagement.MeasureAnswers, name: "answers_machines", count: func(r *ReengagementResultsRow) **int { return &r.AnswersMachines }},
		{measure: reengagement.MeasureAnswers, name: "answers_domain", count: func(r *ReengagementResultsRow) **int { return &r.AnswersDomain }},
		{measure: reengagement.MeasureAnswers, name: "answers_agents", count: func(r *ReengagementResultsRow) **int { return &r.AnswersAgents }},
		{measure: reengagement.MeasureAnswers, name: "answers_files", count: func(r *ReengagementResultsRow) **int { return &r.AnswersFiles }},
		{measure: reengagement.MeasureAnswers, name: "answers_security", count: func(r *ReengagementResultsRow) **int { return &r.AnswersSecurity }},
		{measure: reengagement.MeasureAnswers, name: "answers_other", count: func(r *ReengagementResultsRow) **int { return &r.AnswersOther }},
		{measure: reengagement.MeasureBillAndLabs, name: "answers_bill", count: func(r *ReengagementResultsRow) **int { return &r.AnswersBill }},
		{measure: reengagement.MeasureBillAndLabs, name: "answers_labs", count: func(r *ReengagementResultsRow) **int { return &r.AnswersLabs }},
		{measure: reengagement.MeasureBotReleased, name: "bot_released", count: func(r *ReengagementResultsRow) **int { return &r.BotReleased }},
	}
}

// The measures the row holds: the ones its episodes could be measured on.
func (r *ReengagementResultsRow) Measured() (measured reengagement.ResultsMeasures) {
	for _, column := range reengagementMeasureColumns() {
		if *column.count(r) != nil {
			measured |= column.measure
		}
	}
	return
}

// Adds n to a column of a measure the row holds from here on, whatever n is:
// a measured zero is a zero, and one not measured stays nil.
func addReengagementMeasure(count **int, n int) {
	if *count == nil {
		*count = new(int)
	}
	**count += n
}

// Key is the ordering tuple, the admin endpoint's keyset cursor.
func (r *ReengagementResultsRow) Key() reengagement.ResultsKey {
	return reengagement.ResultsKey{
		CohortDay:  r.CohortDayStr,
		Experiment: r.Experiment,
		Variant:    r.Variant,
		Stream:     r.Stream,
		Platform:   r.Platform,
		Tier:       r.Tier,
	}
}

// Add adds one episode's outcomes to the row.
func (r *ReengagementResultsRow) Add(o reengagement.EpisodeOutcomes) {
	r.Exposures += 1
	inc := func(v bool, n *int) {
		if v {
			*n += 1
		}
	}
	inc(o.Virtual, &r.VirtualExposures)
	inc(o.Sent, &r.Sent)
	inc(o.Delivered, &r.Delivered)
	inc(o.LandingClicked, &r.LandingClicked)
	inc(o.ReasonAnswered, &r.ReasonAnswers)
	inc(o.Kept, &r.Keeps)
	inc(o.Reactivation7d, &r.Reactivation7d)
	inc(o.Reactivation30d, &r.Reactivation30d)
	inc(o.Retention90d, &r.Retention90d)
	inc(o.ProRestart30d, &r.ProRestart30d)
	inc(o.Unsubscribe, &r.Unsubscribe)
	inc(o.Complaint, &r.Complaint)
	inc(o.HardBounce, &r.HardBounce)
	inc(o.Reactivation14d, &r.Reactivation14d)
	inc(o.TrialToPaid35d, &r.TrialToPaid35d)
	one := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	measure := func(m reengagement.ResultsMeasures, count **int, n int) {
		if o.Measured.Has(m) {
			addReengagementMeasure(count, n)
		}
	}
	measure(reengagement.MeasureReactivation90d, &r.Reactivation90d, one(o.Reactivation90d))
	measure(reengagement.MeasureTeams, &r.Teams21d, one(o.Teams21d))
	measure(reengagement.MeasureCliTwoDevices, &r.CliTwoDevices21d, one(o.CliTwoDevices21d))
	measure(reengagement.MeasureTeammatesInvited, &r.TeammatesInvited21d, o.TeammatesInvited21d)
	measure(reengagement.MeasureAnswers, &r.AnswersMachines, one(o.Answer == reengagement.AnswerMachines))
	measure(reengagement.MeasureAnswers, &r.AnswersDomain, one(o.Answer == reengagement.AnswerDomain))
	measure(reengagement.MeasureAnswers, &r.AnswersAgents, one(o.Answer == reengagement.AnswerAgents))
	measure(reengagement.MeasureAnswers, &r.AnswersFiles, one(o.Answer == reengagement.AnswerFiles))
	measure(reengagement.MeasureAnswers, &r.AnswersSecurity, one(o.Answer == reengagement.AnswerSecurity))
	measure(reengagement.MeasureAnswers, &r.AnswersOther, one(o.Answer == reengagement.AnswerOther))
	measure(reengagement.MeasureBillAndLabs, &r.AnswersBill, one(o.Answer == reengagement.AnswerBill))
	measure(reengagement.MeasureBillAndLabs, &r.AnswersLabs, one(o.Answer == reengagement.AnswerLabs))
	measure(reengagement.MeasureBotReleased, &r.BotReleased, one(o.BotReleased))
}

// ReplaceReengagementResults replaces every row whose cohort day is in
// [from, to] with `rows`, in one transaction, so a recompute never leaves a
// dimension combination behind that no longer exists.
func ReplaceReengagementResults(ctx context.Context, from time.Time, to time.Time, rows []*ReengagementResultsRow, computedAt time.Time) (returnErr error) {
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); ok {
				returnErr = err
			} else {
				returnErr = fmt.Errorf("%v", r)
			}
		}
	}()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM reengagement_results_daily WHERE cohort_day >= $1 AND cohort_day <= $2`,
			onboarding.CohortDay(from),
			onboarding.CohortDay(to),
		))
		for _, r := range rows {
			values := []any{
				r.CohortDay, r.Experiment, r.Variant, r.Stream, r.Platform, r.Tier,
				r.Exposures, r.VirtualExposures, r.Sent, r.Delivered, r.LandingClicked,
				r.ReasonAnswers, r.Keeps, r.Reactivation7d, r.Reactivation30d,
				r.Retention90d, r.ProRestart30d, r.Unsubscribe, r.Complaint, r.HardBounce,
				r.MaturedDays, computedAt,
				r.Reactivation14d, r.TrialToPaid35d,
			}
			// a measure the row does not hold is a zero under an unset bit
			for _, column := range reengagementMeasureColumns() {
				n := 0
				if count := *column.count(r); count != nil {
					n = *count
				}
				values = append(values, n)
			}
			values = append(values, int(r.Measured()))
			server.RaisePgResult(tx.Exec(ctx, replaceReengagementResultsSql, values...))
		}
	})
	return
}

// ReengagementResultsFilter selects rows for the admin endpoint.
type ReengagementResultsFilter struct {
	// Experiment is one registry experiment, or "" for every row, the
	// episodes no experiment covered (experiment "") included
	Experiment string
	From       time.Time
	To         time.Time
	Stream     string
	Platform   string
	Tier       string
	// After is the keyset cursor: rows strictly after this key in
	// (cohort_day, experiment, variant, stream, platform, tier) order.
	After *reengagement.ResultsKey
	// MinExposures is the volume floor, held on the totals the readout sums:
	// an experiment's variant with fewer exposures than this over every row
	// the filter selects (cohort days and dimensions; the cursor aside) has
	// none of its rows returned, and one at or over it has all of them.
	MinExposures int
	Limit        int
}

// The columns a read and the write name, in order: the dimension tuple, which
// is the key, then the counts, the outbound campaigns' columns and the bits of
// the measures among them that the row holds.
func reengagementResultsColumnNames() []string {
	names := []string{
		"cohort_day", "experiment", "variant", "stream", "platform", "tier",
		"exposures", "virtual_exposures", "sent", "delivered", "landing_clicked",
		"reason_answers", "keeps", "reactivation_7d", "reactivation_30d",
		"retention_90d", "pro_restart_30d", "unsubscribe", "complaint", "hard_bounce",
		"matured_days", "computed_at",
		"reactivation_14d", "trial_to_paid_35d",
	}
	for _, column := range reengagementMeasureColumns() {
		names = append(names, column.name)
	}
	return append(names, "measured")
}

// How many of the columns are the key's.
func reengagementResultsKeyCount() int {
	return 6
}

var reengagementResultsColumns = strings.Join(reengagementResultsColumnNames(), ", ")

// The insert of one row, or the update of the row under its key.
var replaceReengagementResultsSql = func() string {
	names := reengagementResultsColumnNames()
	parameters := []string{}
	updates := []string{}
	for i, name := range names {
		parameter := "$" + itoa(i+1)
		parameters = append(parameters, parameter)
		if reengagementResultsKeyCount() <= i {
			updates = append(updates, name+" = "+parameter)
		}
	}
	return "INSERT INTO reengagement_results_daily (" + strings.Join(names, ", ") + ")" +
		" VALUES (" + strings.Join(parameters, ", ") + ")" +
		" ON CONFLICT (" + strings.Join(names[:reengagementResultsKeyCount()], ", ") + ") DO UPDATE" +
		" SET " + strings.Join(updates, ", ")
}()

func scanReengagementResultsRow(result pgx.Rows) *ReengagementResultsRow {
	r := &ReengagementResultsRow{}
	columns := reengagementMeasureColumns()
	counts := make([]int, len(columns))
	var measured int
	into := []any{
		&r.CohortDay, &r.Experiment, &r.Variant, &r.Stream, &r.Platform, &r.Tier,
		&r.Exposures, &r.VirtualExposures, &r.Sent, &r.Delivered, &r.LandingClicked,
		&r.ReasonAnswers, &r.Keeps, &r.Reactivation7d, &r.Reactivation30d,
		&r.Retention90d, &r.ProRestart30d, &r.Unsubscribe, &r.Complaint, &r.HardBounce,
		&r.MaturedDays, &r.ComputedAt,
		&r.Reactivation14d, &r.TrialToPaid35d,
	}
	for i := range counts {
		into = append(into, &counts[i])
	}
	server.Raise(result.Scan(append(into, &measured)...))
	for i, column := range columns {
		if reengagement.ResultsMeasures(measured).Has(column.measure) {
			addReengagementMeasure(column.count(r), counts[i])
		}
	}
	r.CohortDayStr = r.CohortDay.UTC().Format(cohortDayLayout)
	return r
}

// ListReengagementResults pages the aggregate. The volume floor
// (filter.MinExposures) holds on each experiment's variant totals over the
// selected rows, the sums the readout compares, never on a single row: the
// arms are made of a day's platform and tier cells of a few exposures each,
// and a per-row floor dropped most of them (the 2026-11-13 review: 159 of 272
// control and 162 of 250 holdout exposures of reengage_lapsed_1, every
// matured reactivation among them). The totals are taken before the cursor,
// so every page applies the same floor. Returns the rows and, when more
// remain, the key of the last row returned (the caller encodes it).
func ListReengagementResults(ctx context.Context, filter ReengagementResultsFilter) (rows []*ReengagementResultsRow, next *reengagement.ResultsKey) {
	settings := Reengagement().ResultsSettings()
	limit := filter.Limit
	if limit <= 0 || settings.MaxPageLimit < limit {
		limit = settings.PageLimit
	}
	server.Db(ctx, func(conn server.PgConn) {
		attemptRows := []*ReengagementResultsRow{}
		args := []any{onboarding.CohortDay(filter.From), onboarding.CohortDay(filter.To)}
		where := []string{"cohort_day >= $1", "cohort_day <= $2"}
		add := func(column string, value string) {
			if value == "" {
				return
			}
			args = append(args, value)
			where = append(where, column+" = $"+itoa(len(args)))
		}
		add("experiment", filter.Experiment)
		add("stream", filter.Stream)
		add("platform", filter.Platform)
		add("tier", filter.Tier)
		args = append(args, filter.MinExposures)
		outer := []string{"$" + itoa(len(args)) + " <= selected.arm_exposures"}
		if filter.After != nil {
			cohortDay, err := time.Parse(cohortDayLayout, filter.After.CohortDay)
			server.Raise(err)
			args = append(args, cohortDay, filter.After.Experiment, filter.After.Variant, filter.After.Stream, filter.After.Platform, filter.After.Tier)
			n := len(args)
			outer = append(outer, "(cohort_day, experiment, variant, stream, platform, tier) > ($"+itoa(n-5)+", $"+itoa(n-4)+", $"+itoa(n-3)+", $"+itoa(n-2)+", $"+itoa(n-1)+", $"+itoa(n)+")")
		}
		args = append(args, limit+1)
		query := "SELECT " + reengagementResultsColumns +
			" FROM (" +
			"SELECT *, SUM(exposures) OVER (PARTITION BY experiment, variant) AS arm_exposures" +
			" FROM reengagement_results_daily" +
			" WHERE " + strings.Join(where, " AND ") +
			") selected" +
			" WHERE " + strings.Join(outer, " AND ") +
			" ORDER BY cohort_day, experiment, variant, stream, platform, tier" +
			" LIMIT $" + itoa(len(args))
		result, err := conn.Query(ctx, query, args...)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				attemptRows = append(attemptRows, scanReengagementResultsRow(result))
			}
		})
		rows = attemptRows
	})
	if limit < len(rows) {
		rows = rows[:limit]
		key := rows[len(rows)-1].Key()
		next = &key
	}
	return
}

// ----- cohort episodes -----

// ReengagementCohortEpisode is one episode of a cohort day: its dimensions and
// its facts.
type ReengagementCohortEpisode struct {
	NetworkId server.Id
	// the first step's experiment and variant, which the step copies from
	// network_reengagement's experiment_id and variant ("" when no experiment
	// covered the episode). The step's copy, not the row: a later episode
	// reuses the row.
	Experiment string
	Variant    string
	// the stream of the episode's start ("" when it was not recorded)
	Stream string
	// the first step's flow step (r1, r2, n1, f1, w1)
	FlowStep string
	// the platform the step was sent with, and the price tier the network's
	// network_reengagement row kept ("" when unknown): the row keeps no
	// country (owner, 2026-12-10)
	Platform  string
	PriceTier string
	Facts     reengagement.EpisodeFacts
}

// reengagementCohortSql loads the episodes whose first step fell in [$1, $2)
// with their facts, in one statement bounded by the cohort day: the day's sends
// come from the (name, at) index, and every other read is one network's range
// of the (network_id, at) index (the row comparisons keep the planner on it, as
// in insertConnectDayInTx), its network_reengagement row, or its
// subscription_renewal rows by start. A paid start is a supporter window with
// revenue that the network bought: a redeemed gift year (market gift) carries
// its giver's payment and is no conversion of the network's. A paid period
// start (trial_to_paid_35d) applies the subscription metrics' paid rule on top,
// over the network's few supporter rows: no store trial window, and a Google
// Play charge at its purchase's previous expiry.
//
// An episode begins at its start: the network's latest reengage.episode.started
// at or before the send, or its network_reengagement row's started_at when that
// is later (the current episode, should its event be missing). A send is the
// episode's first step when no other send of the network falls between that
// start and it. The episode's own events run from the first step, less the
// webhook's one-second rounding, to the next episode's start.
var reengagementCohortSql = `
	WITH step AS MATERIALIZED (
		SELECT
			s.network_id,
			s.at,
			s.name = $4 AS is_virtual,
			s.experiment,
			s.variant,
			s.platform,
			COALESCE(s.props->>'flow_step', '') AS flow_step
		FROM network_onboarding_event s
		WHERE s.name IN ($3, $4) AND s.at >= $1 AND s.at < $2
	),
	episode AS MATERIALIZED (
		SELECT
			step.*,
			COALESCE(started.stream, '') AS stream
		FROM step
		LEFT JOIN LATERAL (
			SELECT starts.at, starts.stream
			FROM (
				(
					SELECT e.at, e.props->>'stream' AS stream
					FROM network_onboarding_event e
					WHERE
						e.network_id = step.network_id AND
						(e.network_id, e.at) <= (step.network_id, step.at) AND
						e.name = $5
					ORDER BY e.network_id DESC, e.at DESC
					LIMIT 1
				)
				UNION ALL
				(
					SELECT current_episode.started_at, current_episode.stream
					FROM network_reengagement current_episode
					WHERE current_episode.network_id = step.network_id AND current_episode.started_at <= step.at
				)
			) starts
			ORDER BY starts.at DESC
			LIMIT 1
		) started ON true
		WHERE NOT EXISTS (
			SELECT 1
			FROM network_onboarding_event earlier
			WHERE
				earlier.network_id = step.network_id AND
				(earlier.network_id, earlier.at) >= (step.network_id, COALESCE(started.at, '-infinity'::timestamp)) AND
				(earlier.network_id, earlier.at) < (step.network_id, step.at) AND
				earlier.name IN ($3, $4)
		)
	)
	SELECT
		episode.network_id,
		episode.at,
		episode.is_virtual,
		episode.experiment,
		episode.variant,
		episode.stream,
		episode.flow_step,
		episode.platform,
		COALESCE(state.price_tier, '') AS price_tier,
		COALESCE(state.country, '') AS legacy_country,
		facts.sent,
		facts.delivered,
		facts.landing_clicked,
		facts.answered,
		facts.kept,
		facts.unsubscribed,
		facts.complained,
		facts.bounced,
		facts.outbound_answer,
		COALESCE(connects.days, '{}') AS connect_days,
		COALESCE(paid.starts, '{}') AS paid_starts,
		COALESCE(paid_period.starts, '{}') AS paid_period_starts
	FROM episode
	LEFT JOIN network_reengagement state ON state.network_id = episode.network_id
	LEFT JOIN LATERAL (
		SELECT MIN(later.at) AS at
		FROM (
			(
				SELECT e.at
				FROM network_onboarding_event e
				WHERE
					e.network_id = episode.network_id AND
					(e.network_id, e.at) > (episode.network_id, episode.at) AND
					e.name = $5
				ORDER BY e.network_id, e.at
				LIMIT 1
			)
			UNION ALL
			(
				SELECT current_episode.started_at
				FROM network_reengagement current_episode
				WHERE current_episode.network_id = episode.network_id AND episode.at < current_episode.started_at
			)
		) later
	) ended ON true
	CROSS JOIN LATERAL (
		SELECT
			COALESCE(BOOL_OR(e.name = $3), false) AS sent,
			COALESCE(BOOL_OR(e.name = $6), false) AS delivered,
			COALESCE(BOOL_OR(e.name = $7), false) AS landing_clicked,
			COALESCE(BOOL_OR(e.name = $8), false) AS answered,
			COALESCE(BOOL_OR(e.name = $9), false) AS kept,
			COALESCE(BOOL_OR(e.name = $10), false) AS unsubscribed,
			COALESCE(BOOL_OR(e.name = $11), false) AS complained,
			COALESCE(BOOL_OR(e.name = $12), false) AS bounced,
			-- the one-tap answer saved last: a later press replaces an earlier one
			COALESCE((array_agg(e.props->>'answer' ORDER BY e.at DESC, e.received_at DESC, e.event_id DESC)
				FILTER (WHERE e.name = $21 AND episode.at <= e.at))[1], '') AS outbound_answer
		FROM network_onboarding_event e
		WHERE
			e.network_id = episode.network_id AND
			(e.network_id, e.at) >= (episode.network_id, episode.at - make_interval(secs => $14)) AND
			(e.network_id, e.at) < (episode.network_id, COALESCE(ended.at, 'infinity'::timestamp)) AND
			e.name IN ($3, $6, $7, $8, $9, $10, $11, $12, $21)
	) facts
	CROSS JOIN LATERAL (
		SELECT array_agg(e.at ORDER BY e.at) AS days
		FROM network_onboarding_event e
		WHERE
			e.network_id = episode.network_id AND
			(e.network_id, e.at) >= (episode.network_id, date_trunc('day', episode.at)) AND
			(e.network_id, e.at) <= (episode.network_id, episode.at + make_interval(secs => $15)) AND
			e.name = $13
	) connects
	CROSS JOIN LATERAL (
		-- the network's own purchases: a redeemed gift year carries its
		-- giver's payment, not a purchase of the network's. A plan counts from
		-- its payment, since it can start later
		SELECT array_agg(purchase.credit_time ORDER BY purchase.credit_time) AS starts
		FROM (
			SELECT ` + renewalCreditTimeSql("renewal") + ` AS credit_time
			FROM subscription_renewal renewal
			WHERE
				renewal.network_id = episode.network_id AND
				renewal.subscription_type = $17 AND
				renewal.start_time >= episode.at AND
				0 < renewal.net_revenue_nano_cents AND
				renewal.market <> $18
		) purchase
		WHERE
			episode.at <= purchase.credit_time AND
			purchase.credit_time <= episode.at + make_interval(secs => $16)
	) paid
	CROSS JOIN LATERAL (
		-- when the network's paid periods began, by the subscription metrics'
		-- paid rule: a store trial window carries a placeholder revenue and is
		-- never one, and every window of a Google Play purchase starts at the
		-- purchase's start, so its charge begins at the previous expiry, the
		-- trial's end
		SELECT array_agg(period.paid_at ORDER BY period.paid_at) AS starts
		FROM (
			SELECT
				CASE
					WHEN w.market = $19 THEN COALESCE(w.previous_expiry_time, w.start_time)
					ELSE w.start_time
				END AS paid_at
			FROM (
				SELECT
					renewal.market,
					renewal.start_time,
					renewal.transaction_id,
					renewal.net_revenue_nano_cents,
					renewal.end_time - interval '24 hours' AS expiry_time,
					lag(renewal.end_time - interval '24 hours') OVER (
						PARTITION BY renewal.purchase_token
						ORDER BY renewal.end_time
					) AS previous_expiry_time
				FROM subscription_renewal renewal
				WHERE
					renewal.network_id = episode.network_id AND
					renewal.subscription_type = $17 AND
					0 < renewal.net_revenue_nano_cents AND
					renewal.market <> $18
			) w
			LEFT JOIN apple_subscription_transaction ledger
				ON w.market = $20 AND ledger.transaction_id = w.transaction_id
			WHERE
				(
					w.market = $19 AND
					w.start_time + interval '27 days' <= w.expiry_time AND
					(w.previous_expiry_time IS NULL OR w.previous_expiry_time + interval '20 days' <= w.expiry_time)
				) OR (
					w.market = $20 AND
					COALESCE(0 < ledger.price_milliunits, 10000000 < w.net_revenue_nano_cents)
				) OR (
					w.market <> $19 AND w.market <> $20
				)
		) period
		WHERE
			episode.at <= period.paid_at AND
			period.paid_at <= episode.at + make_interval(secs => $16)
	) paid_period
	ORDER BY episode.at, episode.network_id
`

// ListReengagementCohortEpisodes is every episode whose first step fell on the
// UTC day `cohortDay`, with its facts, oldest first; an outbound episode's own
// too (reengagement_results_outbound_model.go).
func ListReengagementCohortEpisodes(ctx context.Context, cohortDay time.Time) (episodes []*ReengagementCohortEpisode) {
	cfg := Reengagement()
	settings := cfg.ResultsSettings()
	day := onboarding.CohortDay(cohortDay)
	server.Db(ctx, func(conn server.PgConn) {
		attemptEpisodes := []*ReengagementCohortEpisode{}
		result, err := conn.Query(
			ctx,
			reengagementCohortSql,
			day,
			day.Add(24*time.Hour),
			EventReengageEmailSent,
			EventReengageVirtualSend,
			EventReengageEpisodeStarted,
			EventReengageEmailDelivered,
			EventReengageLandingClicked,
			EventReengageReason,
			EventReengageKeep,
			EventReengageEmailUnsubscribed,
			EventReengageEmailComplained,
			EventReengageEmailBounced,
			EventConnectDay,
			settings.EventSlack.Seconds(),
			settings.ConnectHorizon().Seconds(),
			settings.PaidHorizon().Seconds(),
			SubscriptionTypeSupporter,
			SubscriptionMarketGift,
			SubscriptionMarketGoogle,
			SubscriptionMarketApple,
			EventReengageOutboundAnswerSaved,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				e := &ReengagementCohortEpisode{}
				f := &e.Facts
				var answer string
				// kept only by a row the release before wrote, which has no tier
				var legacyCountry string
				server.Raise(result.Scan(
					&e.NetworkId,
					&f.FirstStepAt,
					&f.Virtual,
					&e.Experiment,
					&e.Variant,
					&e.Stream,
					&e.FlowStep,
					&e.Platform,
					&e.PriceTier,
					&legacyCountry,
					&f.Sent,
					&f.Delivered,
					&f.LandingClicked,
					&f.Answered,
					&f.Kept,
					&f.Unsubscribed,
					&f.Complained,
					&f.Bounced,
					&answer,
					&f.ConnectDays,
					&f.PaidStarts,
					&f.PaidPeriodStarts,
				))
				if e.PriceTier == "" {
					_, e.PriceTier = MailOutcomesForCountry(legacyCountry)
				}
				if campaign := reengagement.OutboundStepCampaign(e.FlowStep); campaign != "" {
					f.Outbound = &reengagement.OutboundResultsFacts{Campaign: campaign, Answer: answer}
				}
				attemptEpisodes = append(attemptEpisodes, e)
			}
		})
		loadReengagementOutboundResultsInConn(ctx, conn, cfg, settings, attemptEpisodes)
		episodes = attemptEpisodes
	})
	return
}
