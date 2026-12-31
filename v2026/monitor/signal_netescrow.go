package monitor

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// SIGNALS.md §5.11 maps to signal_netescrow.go and signal_netescrow_test.go.
// This root-cause probe watches authoritative active, failed, and completed
// task durations, detached database pages, and aggregate drift corrections;
// log-errors independently reports negative aftermath.
func NewNetEscrowSignal() Signal {
	return &signalAdapter{
		number: "5.11",
		key:    "netescrow",
		name:   "Net-escrow reconciliation freshness",
		probe:  &netEscrowProbe{},
	}
}

type netEscrowStatementCounters struct {
	reservationCalls          int64
	reservationTotalMs        float64
	reservationMaxMs          float64
	legacyReservationCalls    int64
	boundedReservationCalls   int64
	unsettledReservationCalls int64
	balanceCalls              int64
	balanceTotalMs            float64
	balanceMaxMs              float64
}

type netEscrowStatementProfile struct {
	netEscrowStatementCounters
	// This projection has no per-entry stats_since/eviction identity. Family
	// sums with rising counters cannot establish adjacent-window continuity.
	intervalQualified bool
}

type netEscrowProbe struct{}

var netEscrowAggregateRe = regexp.MustCompile(
	`(?i)\[sm\]reconcile net escrow: ([0-9]+) balances, ([0-9]+) networks drifted, over-reserved ([0-9]+(?:\.[0-9]+)?)([kmgt]?i?b), under-reserved ([0-9]+(?:\.[0-9]+)?)([kmgt]?i?b)\s*$`,
)

const (
	// A healthy run starts pages for seven minutes, and its last page may take
	// its two-minute statement timeout (server/model NetEscrowReconcileSettings).
	netEscrowReconcileRunLimit = 9 * time.Minute
	// A run that failed is an incident well before a healthy one has ended.
	netEscrowFailedRunLimit                = 2 * time.Minute
	netEscrowReservationPageLimit          = 2 * time.Minute
	netEscrowTaskAttemptLimit              = 10 * time.Minute
	netEscrowCompletionCompatibilityWindow = 2 * time.Minute
	netEscrowIncidentLookback              = 45 * time.Minute
	netEscrowDriftLogLookback              = 15 * time.Minute
	netEscrowLargeDriftBytes               = int64(256) << 30
)

type netEscrowAggregate struct {
	unobservable bool
	balances     int
	networks     int
	overText     string
	underText    string
	overBytes    int64
	underBytes   int64
	identity     warpLogIdentity
}

func (*netEscrowProbe) id() string             { return "pg/netescrow-reconcile-overrun" }
func (*netEscrowProbe) tier() string           { return tierWarn }
func (*netEscrowProbe) cadence() time.Duration { return time.Minute }

func (self *netEscrowProbe) observeStatementProfile(current netEscrowStatementCounters) netEscrowStatementProfile {
	return netEscrowStatementProfile{netEscrowStatementCounters: current, intervalQualified: false}
}

func (self *netEscrowProbe) statementProfile(ctx context.Context, env *probeEnv) (netEscrowStatementProfile, error) {
	rows, err := env.runner.pg(ctx, `
		WITH statements AS (
			SELECT calls, total_exec_time, max_exec_time,
			       query ILIKE '%transfer_escrow.balance_id = ANY%'
			         AND query ILIKE '%transfer_contract.outcome IS NULL%' AS legacy_reservation_page,
			       query ILIKE '%FROM unnest(%'
			         AND query ILIKE '%CROSS JOIN LATERAL%'
			         AND query ILIKE '%requested_balance.balance_id%'
			         AND query ILIKE '%transfer_contract.outcome IS NULL%' AS bounded_reservation_page,
			       query ILIKE '%FROM unnest(%'
			         AND query ILIKE '%CROSS JOIN LATERAL%'
			         AND query ILIKE '%requested_balance.balance_id%'
			         AND query ILIKE '%transfer_escrow.settled%'
			         AND query ILIKE '%transfer_contract.outcome IS NULL%' AS unsettled_reservation_page,
			       query ILIKE '%FROM transfer_balance%'
			         AND query ILIKE '%balance_id >%'
			         AND query ILIKE '%ORDER BY balance_id%'
			         AND query ILIKE '%LIMIT%' AS balance_page
			FROM pg_stat_statements
			WHERE dbid=(SELECT oid FROM pg_database WHERE datname=current_database())
          AND query NOT ILIKE '%FROM pg_stat_statements%'
			  AND query NOT ILIKE 'EXPLAIN%'
		)
		SELECT coalesce(sum(calls) FILTER (WHERE legacy_reservation_page OR bounded_reservation_page),0),
		       coalesce(sum(total_exec_time) FILTER (WHERE legacy_reservation_page OR bounded_reservation_page),0),
		       coalesce(max(max_exec_time) FILTER (WHERE legacy_reservation_page OR bounded_reservation_page),0),
		       coalesce(sum(calls) FILTER (WHERE balance_page),0),
		       coalesce(sum(total_exec_time) FILTER (WHERE balance_page),0),
		       coalesce(max(max_exec_time) FILTER (WHERE balance_page),0),
		       coalesce(sum(calls) FILTER (WHERE legacy_reservation_page),0),
		       coalesce(sum(calls) FILTER (WHERE bounded_reservation_page),0),
		       coalesce(sum(calls) FILTER (WHERE unsettled_reservation_page),0)
		FROM statements;
	`)
	if interrupted := pgGroupedInterruptedSourceError(ctx, err); interrupted != nil {
		return netEscrowStatementProfile{}, interrupted
	}
	if err != nil {
		return netEscrowStatementProfile{}, err
	}
	if len(rows) != 1 || len(rows[0]) != 9 {
		return netEscrowStatementProfile{}, fmt.Errorf("invalid response: net-escrow statement profile shape")
	}
	row := rows[0]
	current := netEscrowStatementCounters{}
	for _, field := range []struct {
		column int
		value  *int64
	}{
		{column: 0, value: &current.reservationCalls},
		{column: 3, value: &current.balanceCalls},
		{column: 6, value: &current.legacyReservationCalls},
		{column: 7, value: &current.boundedReservationCalls},
		{column: 8, value: &current.unsettledReservationCalls},
	} {
		value, ok := pgGroupedInteger(row.str(field.column), 64, 0)
		if !ok {
			return netEscrowStatementProfile{}, fmt.Errorf("invalid response: net-escrow statement count")
		}
		*field.value = value
	}
	for _, field := range []struct {
		column int
		value  *float64
	}{
		{column: 1, value: &current.reservationTotalMs},
		{column: 2, value: &current.reservationMaxMs},
		{column: 4, value: &current.balanceTotalMs},
		{column: 5, value: &current.balanceMaxMs},
	} {
		value, ok := pgGroupedFloat(row.str(field.column))
		if !ok {
			return netEscrowStatementProfile{}, fmt.Errorf("invalid response: net-escrow statement time")
		}
		*field.value = value
	}
	if current.reservationCalls < current.legacyReservationCalls ||
		current.reservationCalls < current.boundedReservationCalls ||
		current.reservationCalls-current.legacyReservationCalls > current.boundedReservationCalls ||
		current.boundedReservationCalls < current.unsettledReservationCalls ||
		current.reservationTotalMs < current.reservationMaxMs || current.balanceTotalMs < current.balanceMaxMs ||
		(current.reservationCalls == 0 && current.reservationTotalMs != 0) ||
		(current.balanceCalls == 0 && current.balanceTotalMs != 0) {
		return netEscrowStatementProfile{}, fmt.Errorf("invalid response: net-escrow statement counters disagree")
	}
	return self.observeStatementProfile(current), nil
}

func (self *netEscrowProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	target := pgTarget(env)
	lifecycleLog, lifecycleLogSource, lifecycleLogErr := readTaskLifecycleLogIds(
		ctx,
		env,
		"ReconcileNetEscrow",
		netEscrowIncidentLookback,
		5000,
	)
	if interrupted := pgGroupedInterruptedSourceError(ctx, lifecycleLogErr); interrupted != nil {
		return nil, interrupted
	}
	activeRun := parseTaskActiveRun(lifecycleLog, "ReconcileNetEscrow")
	terminalRun := parseTaskTerminalRunAtLeast(
		lifecycleLog,
		"ReconcileNetEscrow",
		netEscrowFailedRunLimit,
	)
	retryActiveRun := parseTaskActiveRunForID(lifecycleLog, "ReconcileNetEscrow", terminalRun.taskID)

	// taskIDLiteral writes an id only in taskRunIDRe's fixed hexadecimal
	// shape, so it is a safe SQL literal. Selecting both identities prevents
	// later fast successors from pushing an exact retry completion out of the
	// bounded set.
	activeTaskIDLiteral := taskIDLiteral(activeRun.taskID)
	terminalTaskIDLiteral := taskIDLiteral(terminalRun.taskID)
	rows, err := env.runner.pg(ctx, fmt.Sprintf(`
		WITH recent AS (
			SELECT task_id::text AS task_id,
			       round(extract(epoch FROM run_end_time-run_start_time))::int AS duration_s,
			       round(extract(epoch FROM now()-run_end_time))::int AS age_s,
			       extract(epoch FROM run_end_time)::bigint AS completed_unix_s,
			       run_end_time,
			       run_end_time-run_start_time >= interval '%d seconds' AS is_overrun
			FROM finished_task
			WHERE split_part(function_name,'.',3) = 'ReconcileNetEscrow'
			  AND run_end_time > now() - interval '45 minutes'
		), ranked AS (
			SELECT recent.*,
			       row_number() OVER (ORDER BY run_end_time DESC) AS latest_rank,
			       row_number() OVER (PARTITION BY is_overrun ORDER BY run_end_time DESC) AS band_rank
			FROM recent
		), completed_runs AS (
			SELECT 'completed'::text AS phase,
			       duration_s,
			       age_s,
			       task_id,
			       completed_unix_s
			FROM ranked
			WHERE latest_rank = 1
			   OR (is_overrun AND band_rank = 1)
			   OR task_id = %s
			   OR task_id = %s
		), active_reservation_pages AS (
			SELECT count(*)::int AS active_count,
			       coalesce(max(round(extract(epoch FROM clock_timestamp()-query_start))::int),0) AS oldest_s
			FROM pg_stat_activity
			WHERE backend_type='client backend'
			  AND state='active'
			  AND query ILIKE '%%FROM unnest(%%'
			  AND query ILIKE '%%CROSS JOIN LATERAL%%'
			  AND query ILIKE '%%requested_balance.balance_id%%'
			  AND query ILIKE '%%transfer_contract.outcome IS NULL%%'
			  AND query NOT ILIKE '%%FROM pg_stat_activity%%'
		)
		SELECT phase, duration_s, age_s, task_id, completed_unix_s
		FROM completed_runs
		UNION ALL
		SELECT 'reservation-page'::text, active_count, oldest_s, ''::text, 0::bigint
		FROM active_reservation_pages
		WHERE oldest_s >= 120;
	`, int(netEscrowReconcileRunLimit/time.Second), activeTaskIDLiteral, terminalTaskIDLiteral))
	if interrupted := pgGroupedInterruptedSourceError(ctx, err); interrupted != nil {
		return nil, interrupted
	}
	runQueryErr := err
	if runQueryErr != nil {
		rows = nil
	}

	aggregateLog, aggregateLogErr := env.runner.warpctl(
		ctx,
		"logs", env.cfg.env, "taskworker",
		fmt.Sprintf("--since=%dm", int(netEscrowDriftLogLookback/time.Minute)),
		"--limit=100", "--query=[sm]reconcile net escrow", "--utc",
	)
	if interrupted := pgGroupedInterruptedSourceError(ctx, aggregateLogErr); interrupted != nil {
		return nil, interrupted
	}
	aggregates, aggregateCoverageComplete := netEscrowAggregates(aggregateLog)
	if aggregateLogErr != nil {
		aggregates = nil
	}

	type completion struct {
		taskID          string
		durationSeconds int
		ageSeconds      int
		unixSeconds     int64
	}
	latestCompletion := completion{}
	hasLatestCompletion := false
	completedOverrun := completion{}
	hasCompletedOverrun := false
	activeCompletion := completion{}
	hasActiveCompletion := false
	terminalCompletion := completion{}
	hasTerminalCompletion := false
	activeReservationPages := 0
	oldestReservationPageSeconds := 0
	completionCounts := map[string]int{}
	reservationRows := 0
	for _, row := range rows {
		if row.str(0) == "completed" {
			completionCounts[row.str(3)]++
		} else if row.str(0) == "reservation-page" {
			reservationRows++
		}
	}
	completionCoverageComplete := runQueryErr == nil
	rowsIncomplete := false
	for _, row := range rows {
		if len(row) != 5 {
			rowsIncomplete = true
			completionCoverageComplete = false
			continue
		}
		switch row.str(0) {
		case "completed":
			duration, age, clock, ok := pgGroupedCompletionValues(row, 3, 1, 2, 4)
			if !ok || len(completionCounts) > 4 || completionCounts[row.str(3)] != 1 {
				rowsIncomplete = true
				completionCoverageComplete = false
				continue
			}
			candidate := completion{
				durationSeconds: duration,
				ageSeconds:      age,
				taskID:          row.str(3),
				unixSeconds:     clock,
			}
			if !hasLatestCompletion || latestCompletion.unixSeconds < candidate.unixSeconds {
				latestCompletion = candidate
				hasLatestCompletion = true
			}
			if candidate.durationSeconds >= int(netEscrowReconcileRunLimit/time.Second) &&
				(!hasCompletedOverrun || completedOverrun.unixSeconds < candidate.unixSeconds) {
				completedOverrun = candidate
				hasCompletedOverrun = true
			}
			if activeRun.taskID != "" && candidate.taskID == activeRun.taskID &&
				(!hasActiveCompletion || activeCompletion.unixSeconds < candidate.unixSeconds) {
				activeCompletion = candidate
				hasActiveCompletion = true
			}
			if terminalRun.taskID != "" && candidate.taskID == terminalRun.taskID &&
				(!hasTerminalCompletion || terminalCompletion.unixSeconds < candidate.unixSeconds) {
				terminalCompletion = candidate
				hasTerminalCompletion = true
			}
		case "reservation-page":
			count, countOk := pgGroupedInteger(row.str(1), 32, 1)
			oldest, oldestOk := pgGroupedInteger(row.str(2), 32, 120)
			if !countOk || !oldestOk || reservationRows != 1 || row.str(3) != "" || row.str(4) != "0" {
				rowsIncomplete = true
				continue
			}
			activeReservationPages = int(count)
			oldestReservationPageSeconds = int(oldest)
		default:
			rowsIncomplete = true
			completionCoverageComplete = false
		}
	}
	findings := []finding{}
	if runQueryErr != nil {
		issue := cannotObserveFinding(target, runQueryErr)
		issue.frame = "netescrow-runs"
		findings = append(findings, issue)
	} else if rowsIncomplete {
		findings = append(findings, pgGroupedCoverageFinding(target, "netescrow-runs"))
	}
	if aggregateLogErr != nil {
		issue := cannotObserveFinding("taskworker", aggregateLogErr)
		issue.frame = "netescrow-drift-aggregates"
		findings = append(findings, issue)
	} else if !aggregateCoverageComplete {
		issue := cannotObserveFinding("taskworker", fmt.Errorf("invalid response: net-escrow aggregate projection"))
		issue.frame = "netescrow-drift-aggregates"
		findings = append(findings, issue)
	}
	completionForHeartbeat := latestCompletion
	hasCompletionForHeartbeat := hasLatestCompletion
	// only a real id names a completion; a token no task's matched, or the
	// marker, leaves the latest one (completedTaskSupersedesHeartbeat)
	if taskUuidRe.MatchString(activeRun.taskID) {
		completionForHeartbeat = activeCompletion
		hasCompletionForHeartbeat = hasActiveCompletion
	}
	completionSupersedesHeartbeat := hasCompletionForHeartbeat && completedTaskSupersedesHeartbeat(
		completionForHeartbeat.taskID,
		completionForHeartbeat.durationSeconds,
		completionForHeartbeat.ageSeconds,
		activeRun,
		netEscrowCompletionCompatibilityWindow,
	)

	phase := ""
	taskID := ""
	durationSeconds := 0
	ageSeconds := 0
	identity := warpLogIdentity{}
	errorClass := ""
	failedAt := time.Time{}
	activeAttemptEnded := !activeRun.observedAt.IsZero() &&
		!terminalRun.observedAt.IsZero() &&
		!terminalRun.observedAt.Before(activeRun.observedAt)
	terminalIsNewestIncident := terminalRun.seconds >= int(netEscrowFailedRunLimit/time.Second) &&
		(!hasCompletedOverrun || terminalRun.observedAt.IsZero() || completedOverrun.unixSeconds == 0 ||
			completedOverrun.unixSeconds <= terminalRun.observedAt.Unix())
	failedPrecursorToActive := terminalIsNewestIncident &&
		!terminalRun.observedAt.IsZero() &&
		!activeRun.observedAt.IsZero() &&
		terminalRun.observedAt.Before(activeRun.observedAt)
	if completionCoverageComplete && activeRun.seconds >= int(netEscrowReconcileRunLimit/time.Second) &&
		!activeAttemptEnded &&
		!completionSupersedesHeartbeat {
		phase = "active"
		taskID = activeRun.taskID
		durationSeconds = activeRun.seconds
		identity = activeRun.identity
	} else if terminalIsNewestIncident {
		phase = "failed"
		taskID = terminalRun.taskID
		durationSeconds = terminalRun.seconds
		identity = terminalRun.identity
		errorClass = terminalRun.errorClass
		failedAt = terminalRun.observedAt
	} else if hasCompletedOverrun {
		phase = "completed"
		taskID = completedOverrun.taskID
		durationSeconds = completedOverrun.durationSeconds
		ageSeconds = completedOverrun.ageSeconds
	} else if lifecycleLogErr != nil {
		findings = append(findings, cannotObserveFinding(target, lifecycleLogErr))
	}

	if int(netEscrowReservationPageLimit/time.Second) <= oldestReservationPageSeconds {
		probeID := "pg/netescrow-reservation-overrun"
		class := "netescrow-reservation-overrun"
		mechanism := "The database page exceeded the two-minute server execution fence target. While it remains within the enclosing 10-minute task attempt, this sample proves an access-path or missing-fence overrun but does not by itself prove the page is detached from its task."
		context := "The 2026-09-08 recurrence established the access-path defect that made these pages slow. A page under the task deadline can still have an active owner, so retain the lifecycle distinction while repairing the query and enforcing the database timeout."
		if int(netEscrowTaskAttemptLimit/time.Second) < oldestReservationPageSeconds {
			probeID = "pg/netescrow-reservation-detached"
			class = "netescrow-reservation-detached"
			mechanism = "Task cancellation is not a PostgreSQL execution fence. This page is older than the enclosing 10-minute task attempt, proving that its task can no longer own the original execution; each scheduled retry can add another detached copy."
			context = "The 2026-09-08 recurrence retained multiple copies for hours after the enclosing task attempts ended. The access-path defect caused load; missing server-side cancellation let abandoned work accumulate."
		}
		findings = append(findings, finding{
			probeId: probeID, tier: tierWarn,
			class: class, target: target, frame: "bounded-lateral reservation page", sustain: 1,
			symptom:   fmt.Sprintf("%d NetEscrow reservation pages remain active; oldest is %ds (safe band < %ds)", activeReservationPages, oldestReservationPageSeconds, int(netEscrowReservationPageLimit/time.Second)),
			mechanism: mechanism,
			baseline:  "Reservation pages normally complete below one second; after the fenced Taskworker deploy, PostgreSQL cancels every page before 120 seconds.",
			observed:  fmt.Sprintf("active_reservation_pages=%d oldest_reservation_page_s=%d server_timeout_s=%d task_attempt_limit_s=%d", activeReservationPages, oldestReservationPageSeconds, int(netEscrowReservationPageLimit/time.Second), int(netEscrowTaskAttemptLimit/time.Second)),
			evidence:  "The current pg_stat_activity query text matches the bounded-lateral NetEscrow reservation shape and excludes the monitor query itself. Correlate its plan with §2.3 before attributing the original slowdown.",
			context:   context,
			action:    "Repair the §2.3 access path, then deploy Taskworker with the transaction-local two-minute statement_timeout. Let existing copies drain after planner recovery; do not raise the task deadline or blindly terminate backends.",
			verify:    "No new bounded-lateral reservation page exceeds 120 seconds after every Taskworker block runs the fenced build, old copies drain without replacement, and recurring reconciliation runs end within nine minutes.",
			playbook:  "SIGNALS.md §5.11",
		})
	}
	if aggregate, previous, direction, windowBoundary, ok := latestLargeNetEscrowDrift(aggregates); ok {
		observed := fmt.Sprintf(
			"balances=%d networks_drifted=%d over_reserved=%s under_reserved=%s threshold_bytes=%d lookback_s=%d",
			aggregate.balances,
			aggregate.networks,
			aggregate.overText,
			aggregate.underText,
			netEscrowLargeDriftBytes,
			int(netEscrowDriftLogLookback/time.Second),
		)
		if aggregate.identity.host != "" {
			observed += fmt.Sprintf(
				" source_host=%s source_generation=%s source_container=%s",
				aggregate.identity.host,
				aggregate.identity.generation,
				aggregate.identity.container,
			)
		}
		mechanism := "A correction at least 256GiB is far outside the healthy tens-of-GiB band. It can be a lost large mirror write. If the adjacent pass moves nearly the same quantity in the opposite direction, reconciliation wrote a stale reservation view; exact executor and statement-shape evidence must distinguish the legacy fleet-wide absolute snapshot from the current page-local additive race."
		evidence := "Follow the adjacent scheduled aggregate, exact source executor, reservation-page statement profile, and all three negative-counter emitters. A matched opposite-direction correction identifies a reconciliation-created stale write but does not by itself identify which reconciler version caused it; a one-direction event instead requires tracing the affected durable reservation before attribution."
		if previous != nil && direction != "" {
			observed += fmt.Sprintf(
				" previous_over_reserved=%s previous_under_reserved=%s matched_reversal=true reversal_direction=%s",
				previous.overText,
				previous.underText,
				direction,
			)
			if previous.identity.host != "" {
				observed += fmt.Sprintf(
					" previous_source_host=%s previous_source_generation=%s previous_source_container=%s",
					previous.identity.host,
					previous.identity.generation,
					previous.identity.container,
				)
			}
			mechanism = "Adjacent scheduled passes moved nearly the same >=256GiB quantity in opposite directions. Independent lost writes do not repair as a matched inverse: one reconciliation wrote a stale reservation view and the next pass restored it. A legacy executor can do this with its fleet-wide absolute snapshot. On the current additive executor, each PostgreSQL statement fixes its page snapshot before running; live creates or settlements can update PostgreSQL and Redis while a slow reservation query is still executing, then the later Redis GET sees the newer mirror and the additive correction moves it back toward the older PostgreSQL snapshot. This can happen within the nominal duration band, although multi-second pages make the window much larger."
			evidence = "The adjacent aggregate pair identifies a reconciliation-created stale write. Exact source executor version plus legacy-ANY, historical bounded-lateral, or unsettled-partial statement timing identifies which race was possible. Negative counters can remain zero when no settlement decrements the overwritten mirror before the corrective successor runs."
		} else if windowBoundary && !aggregateCoverageComplete {
			observed += " matched_reversal=unknown_incomplete_source"
			mechanism = "A valid correction at least 256GiB remains outside the healthy band, but a neighboring aggregate is malformed or the bounded log result is incomplete. The missing pass cannot establish or exclude a matched reversal."
			evidence = "Retain the independently measured large correction and the separate coverage finding. A rejected aggregate is not zero drift and cannot join two nonadjacent valid passes."
		} else if windowBoundary {
			observed += " matched_reversal=unknown_window_boundary"
			mechanism = "A correction at least 256GiB remains outside the healthy tens-of-GiB band, but it is now the oldest aggregate retained in the observation window. Its preceding scheduled aggregate is no longer observable, so later healthy passes cannot safely reclassify this event as a one-direction correction."
			evidence = "Do not replace an earlier matched-reversal attribution with an unmatched claim after its precursor ages out. Preserve the integrity incident until this large correction itself leaves the window; use retained alert history for the original adjacent pair."
		} else {
			observed += " matched_reversal=false"
		}
		findings = append(findings, finding{
			probeId: "logs/netescrow-large-drift", tier: tierWarn,
			class: "netescrow-large-drift", target: "taskworker", frame: "ReconcileNetEscrow", sustain: 1,
			symptom:   fmt.Sprintf("ReconcileNetEscrow corrected %s over-reserved and %s under-reserved in a recent pass", aggregate.overText, aggregate.underText),
			mechanism: mechanism,
			baseline:  "Scheduled aggregates normally remain in the tens-of-GiB band; alert when either direction reaches 256GiB, independent of task duration.",
			observed:  observed,
			evidence:  evidence,
			context:   "This is reservation-mirror integrity, not Redis capacity. A short task and zero negative-counter lines do not clear a large aggregate correction; the adjacent pass determines whether it is a matched reversal. Source host/generation/container identify the exact executor, so a fast pass elsewhere cannot erase this pass's evidence. Additive INCRBY preserves mirror writes after Redis GET; it cannot preserve a write that became visible before GET but was absent from the earlier PostgreSQL statement snapshot.",
			action:    "Do not manually re-run reconciliation. Confirm the exact source executor, reservation statement shape, page timing, and atomic release clamp. For a legacy absolute executor, deploy the page-local additive path. For a current additive executor with slow legacy-ANY or historical bounded-lateral pages, apply migration 601 and deploy the unsettled-partial query to shrink the PostgreSQL-snapshot-to-Redis-GET window. If matched reversals remain on fast unsettled-partial pages, treat the remaining cross-store window as a sequencing defect that requires durable per-balance fencing/versioning, not another blind rerun.",
			verify:    "Every active taskworker generation uses unsettled-partial reservation pages below 1s, scheduled reconciliation runs end within nine minutes, recurring aggregates stay below 256GiB in the tens-of-GiB band, already-correct mirrors receive no rewrite, and all negative-counter emitters remain at zero for a full interval.",
			playbook:  "SIGNALS.md §5.11",
		})
	}

	if phase == "" {
		if len(findings) == 0 {
			if aggregateLogErr != nil {
				return nil, fmt.Errorf("read ReconcileNetEscrow aggregate logs: %w", aggregateLogErr)
			}
			return []finding{healthyFinding(
				"pg/netescrow-reconcile-overrun",
				tierWarn,
				"netescrow-reconcile-overrun",
				target,
			)}, nil
		}
		return findings, nil
	}
	phaseWithArticle := "a " + phase
	runLimit := netEscrowReconcileRunLimit
	if phase == "failed" {
		runLimit = netEscrowFailedRunLimit
	}
	incidentContext := "A proven completed overrun remains visible for 45 minutes so a quick follow-up run cannot erase the incident precursor."
	evidence := "Taskworker eval-active is the live elapsed-time source; eval-error retains rescheduled failed attempts that never become a finished duration; finished_task retains completed duration. Correlate the exact run with its `[sm]reconcile net escrow` aggregate. A netescrow-negative line without matching aggregate drift remains separate aftermath evidence, not proof of the duration mechanism."
	if lifecycleLogSource == "host-journal-fallback" {
		evidence += " The fleet log gateway was unavailable, so the lifecycle came from bounded taskworker journals on configured service hosts."
	}
	observed := fmt.Sprintf(
		"phase=%s duration_s=%d lookback_s=%d lifecycle_log_source=%s",
		phase,
		durationSeconds,
		int(netEscrowIncidentLookback/time.Second),
		lifecycleLogSource,
	)
	if phase == "active" {
		phaseWithArticle = "an active"
		incidentContext = "Taskworker's eval-active heartbeat supplies this live elapsed time; it is not inferred from a scheduling timestamp."
		if hasCompletedOverrun {
			observed += fmt.Sprintf(" precursor_completed_duration_s=%d precursor_completed_age_s=%d", completedOverrun.durationSeconds, completedOverrun.ageSeconds)
			incidentContext += fmt.Sprintf(" The active successor follows a completed %ds overrun that ended %ds ago; retain both lifecycle points until the chain converges.", completedOverrun.durationSeconds, completedOverrun.ageSeconds)
			evidence += " Compare both consecutive reconcile aggregates; an active successor does not erase its completed overrun precursor."
		}
		if failedPrecursorToActive {
			observed += fmt.Sprintf(" precursor_failed_duration_s=%d precursor_failed_attempt_correlated=true", terminalRun.seconds)
			if terminalRun.errorClass != "" {
				observed += fmt.Sprintf(" precursor_failed_error_class=%q", terminalRun.errorClass)
			}
			observed += " precursor_failed_at=" + terminalRun.observedAt.UTC().Format(time.RFC3339Nano)
			if terminalRun.identity.host != "" {
				observed += fmt.Sprintf(
					" precursor_failed_host=%s precursor_failed_generation=%s precursor_failed_container=%s",
					terminalRun.identity.host,
					terminalRun.identity.generation,
					terminalRun.identity.container,
				)
			}
			incidentContext += " The precursor fields preserve the latest failed overrun beside its active successor; executor chronology does not uniquely identify the timeout mechanism."
		}
		if activeRun.taskID != "" {
			observed += " active_attempt_correlated=true"
		}
		if identity.host != "" {
			observed += fmt.Sprintf(
				" active_host=%s active_generation=%s active_container=%s",
				identity.host,
				identity.generation,
				identity.container,
			)
			incidentContext += fmt.Sprintf(
				" The live heartbeat is from %s/%s container %s; retain its lifecycle timestamps and executor identity when the fleet alternates fast and long runs, because one executor's fast pass does not prove the deployed algorithm is fixed.",
				identity.host,
				identity.generation,
				identity.container,
			)
		}
	} else if phase == "failed" {
		incidentContext = "A failed overrun remains visible for 45 minutes after its logs leave the former two-minute active window. A later short retry is recovery evidence, but it cannot identify which page or dependency consumed the failed attempt's budget."
		if taskID != "" {
			observed += " failed_attempt_correlated=true"
		}
		if errorClass != "" {
			observed += fmt.Sprintf(" failed_error_class=%q", errorClass)
		}
		if !failedAt.IsZero() {
			observed += " failed_at=" + failedAt.UTC().Format(time.RFC3339Nano)
		}
		if identity.host != "" {
			observed += fmt.Sprintf(
				" failed_host=%s failed_generation=%s failed_container=%s",
				identity.host,
				identity.generation,
				identity.container,
			)
		}
		retryHeartbeatObserved := retryActiveRun.taskID != "" &&
			!retryActiveRun.observedAt.IsZero() && !terminalRun.observedAt.IsZero() &&
			terminalRun.observedAt.Before(retryActiveRun.observedAt)
		retryCompleted := hasTerminalCompletion &&
			!terminalRun.observedAt.IsZero() && terminalRun.observedAt.Unix() < terminalCompletion.unixSeconds
		if retryCompleted {
			observed += fmt.Sprintf(
				" retry_phase=completed retry_duration_s=%d retry_completed_age_s=%d retry_completed_at=%s",
				terminalCompletion.durationSeconds,
				terminalCompletion.ageSeconds,
				time.Unix(terminalCompletion.unixSeconds, 0).UTC().Format(time.RFC3339),
			)
			incidentContext += " The exact durable attempt later completed; that is recovery for the retry, not permission to erase the retained failed precursor."
		} else if retryHeartbeatObserved {
			observed += fmt.Sprintf(
				" retry_phase=active retry_last_heartbeat_duration_s=%d retry_observed_at=%s",
				retryActiveRun.seconds,
				retryActiveRun.observedAt.UTC().Format(time.RFC3339Nano),
			)
			incidentContext += " The exact durable attempt has a newer retry heartbeat; a short retry is an A/B recovery control, not permission to erase the retained failed precursor."
		}
		if (retryCompleted || retryHeartbeatObserved) && retryActiveRun.identity.host != "" {
			observed += fmt.Sprintf(
				" retry_host=%s retry_generation=%s retry_container=%s",
				retryActiveRun.identity.host,
				retryActiveRun.identity.generation,
				retryActiveRun.identity.container,
			)
		}
	} else {
		if taskID != "" {
			observed += " completed_attempt_correlated=true"
		}
		observed += fmt.Sprintf(" completed_age_s=%d", ageSeconds)
	}

	mechanism := "Reconciliation has exceeded its freshness band. On the current page-local additive path, migration catch-up, index warmup, storage contention, or a large dirty page set can lengthen the bounded walk. On an older absolute-snapshot path, the same duration also expands stale-snapshot exposure and rewrites every mirror. Duration alone cannot identify which algorithm ran; correlate the exact executor version with the matching aggregate and negative-counter evidence."
	action := "Do not manually re-run reconciliation. Confirm the exact executor has the balance_id index and page-local additive reconciler. Retain those fixes where present and roll them out only where version or code evidence says they are absent; if they are present, treat repeated overruns as a page-walk or storage regression and profile that phase. Observe recurring scheduled runs because one fast run does not prove fleet convergence."
	verify := "Every active taskworker generation ends scheduled reconciliation runs within nine minutes, already-correct mirrors receive no rewrite, aggregate drift converges, and no new netescrow-negative lines appear for a full reconciliation interval."
	profile, profileErr := self.statementProfile(ctx, env)
	if interrupted := pgGroupedInterruptedSourceError(ctx, profileErr); interrupted != nil {
		return nil, interrupted
	}
	if profileErr != nil {
		issue := cannotObserveFinding(target, profileErr)
		issue.frame = "netescrow-statement-profile"
		findings = append(findings, issue)
		evidence += " PostgreSQL statement attribution was unavailable; error_class=" + classifyObservationError(profileErr) + "."
	} else if 0 < profile.reservationCalls {
		reservationLifetimeMeanMs := profile.reservationTotalMs / float64(profile.reservationCalls)
		balanceLifetimeMeanMs := 0.0
		if 0 < profile.balanceCalls {
			balanceLifetimeMeanMs = profile.balanceTotalMs / float64(profile.balanceCalls)
		}
		observed += fmt.Sprintf(
			" reservation_page_calls=%d reservation_page_lifetime_mean_ms=%.1f reservation_page_max_ms=%.1f reservation_page_legacy_any_calls=%d reservation_page_bounded_lateral_calls=%d reservation_page_unsettled_partial_calls=%d balance_page_calls=%d balance_page_lifetime_mean_ms=%.1f balance_page_max_ms=%.1f",
			profile.reservationCalls,
			reservationLifetimeMeanMs,
			profile.reservationMaxMs,
			profile.legacyReservationCalls,
			profile.boundedReservationCalls,
			profile.unsettledReservationCalls,
			profile.balanceCalls,
			balanceLifetimeMeanMs,
			profile.balanceMaxMs,
		)
		observed += " statement_interval_qualified=false"
		evidence += " Completed statement values are endpoint entry-lifetime aggregates only. Rising family counters do not prove continuity across query-entry eviction, recreation or selective reset; no adjacent-window rate or current executor/plan attribution is established."
		if reservationLifetimeMeanMs >= 1000 && (balanceLifetimeMeanMs == 0 || balanceLifetimeMeanMs < reservationLifetimeMeanMs/10) {
			evidence += " The historical reservation-page mean is at least 1s and over 10 times the keyset mean (or the keyset denominator is absent). This is a candidate for a current bounded activity/source and non-executing plan discriminator, not proof that the same statement caused this task overrun."
			action += " Preserve the partial covering index and authoritative outcome join where present. Resolve current source, cache state and bounded plan before changing page size or access path; do not use lifetime counters to prescribe an already-deployed migration."
		}

	}

	findings = append(findings, finding{
		probeId: "pg/netescrow-reconcile-overrun", tier: tierWarn,
		class: "netescrow-reconcile-overrun", target: target, frame: "ReconcileNetEscrow", sustain: 1,
		symptom: fmt.Sprintf(
			"ReconcileNetEscrow has %s run lasting %ds (safe band < %ds)",
			phaseWithArticle,
			durationSeconds,
			int(runLimit/time.Second),
		),
		mechanism: mechanism,
		baseline:  "A scheduled run starts pages for at most seven minutes and ends within nine. A round over the current balances may take several runs.",
		observed:  observed,
		evidence:  evidence,
		context:   incidentContext + " pending_task.run_at is only the due time, so it is deliberately not misreported as live execution duration.",
		action:    action,
		verify:    verify,
		playbook:  "SIGNALS.md §5.11",
	})
	return findings, nil
}

// Invalid matching records retain a gap in the sequence: removing them would
// manufacture adjacency and could falsely attribute a matched reversal.
func netEscrowAggregates(logOutput string) ([]netEscrowAggregate, bool) {
	aggregates := []netEscrowAggregate{}
	complete := true
	for _, line := range strings.Split(logOutput, "\n") {
		if !strings.Contains(strings.ToLower(line), "[sm]reconcile net escrow") {
			continue
		}
		match := netEscrowAggregateRe.FindStringSubmatch(line)
		if len(match) != 7 {
			complete = false
			aggregates = append(aggregates, netEscrowAggregate{unobservable: true})
			continue
		}
		balances, balancesOk := pgGroupedInteger(match[1], strconv.IntSize, 0)
		networks, networksOk := pgGroupedInteger(match[2], strconv.IntSize, 0)
		overBytes, overOk := parseNetEscrowBytes(match[3], match[4])
		underBytes, underOk := parseNetEscrowBytes(match[5], match[6])
		if !balancesOk || !networksOk || networks > balances || !overOk || !underOk ||
			(networks == 0 && (overBytes != 0 || underBytes != 0)) ||
			(networks > 0 && overBytes == 0 && underBytes == 0) {
			complete = false
			aggregates = append(aggregates, netEscrowAggregate{unobservable: true})
			continue
		}
		aggregates = append(aggregates, netEscrowAggregate{
			balances:   int(balances),
			networks:   int(networks),
			overText:   strings.ToLower(match[3] + match[4]),
			underText:  strings.ToLower(match[5] + match[6]),
			overBytes:  overBytes,
			underBytes: underBytes,
			identity:   parseWarpLogIdentity(line),
		})
	}
	// The existing --limit=100 cannot establish absence beyond a full result.
	if len(aggregates) >= 100 {
		complete = false
	}
	return aggregates, complete
}

// Convert the finite decimal text exactly before truncating fractional bytes.
// Float64 rounds MaxInt64 upward, so a float-to-int cast is not a range check.
func parseNetEscrowBytes(value, unit string) (int64, bool) {
	if len(value) > 32 || !pgGroupedDecimalRe.MatchString(value) || strings.ContainsAny(value, "eE") {
		return 0, false
	}
	multiplier := int64(1)
	switch strings.ToLower(unit) {
	case "b":
	case "kib":
		multiplier = 1024
	case "mib":
		multiplier = 1024 * 1024
	case "gib":
		multiplier = 1024 * 1024 * 1024
	case "tib":
		multiplier = 1024 * 1024 * 1024 * 1024
	default:
		return 0, false
	}
	amount, ok := new(big.Rat).SetString(value)
	if !ok || amount.Sign() < 0 {
		return 0, false
	}
	amount.Mul(amount, new(big.Rat).SetInt64(multiplier))
	maximum := new(big.Rat).SetInt64(int64(^uint64(0) >> 1))
	if amount.Cmp(maximum) > 0 {
		return 0, false
	}
	bytes := new(big.Int).Quo(amount.Num(), amount.Denom())
	return bytes.Int64(), bytes.IsInt64()
}

func latestLargeNetEscrowDrift(aggregates []netEscrowAggregate) (netEscrowAggregate, *netEscrowAggregate, string, bool, bool) {
	incidentIndex := -1
	for i := range aggregates {
		if !aggregates[i].unobservable && (aggregates[i].overBytes >= netEscrowLargeDriftBytes || aggregates[i].underBytes >= netEscrowLargeDriftBytes) {
			incidentIndex = i
		}
	}
	if incidentIndex < 0 {
		return netEscrowAggregate{}, nil, "", false, false
	}
	incident := aggregates[incidentIndex]
	for _, adjacentIndex := range []int{incidentIndex - 1, incidentIndex + 1} {
		if adjacentIndex < 0 || len(aggregates) <= adjacentIndex {
			continue
		}
		adjacent := &aggregates[adjacentIndex]
		if adjacent.unobservable {
			continue
		}
		if approximatelyEqualNetEscrowBytes(adjacent.underBytes, incident.overBytes) &&
			adjacent.underBytes >= netEscrowLargeDriftBytes && incident.overBytes >= netEscrowLargeDriftBytes {
			return incident, adjacent, "under-to-over", false, true
		}
		if approximatelyEqualNetEscrowBytes(adjacent.overBytes, incident.underBytes) &&
			adjacent.overBytes >= netEscrowLargeDriftBytes && incident.underBytes >= netEscrowLargeDriftBytes {
			return incident, adjacent, "over-to-under", false, true
		}
	}
	predecessorOutsideWindow := (incidentIndex == 0 && 1 < len(aggregates)) ||
		(incidentIndex > 0 && aggregates[incidentIndex-1].unobservable) ||
		(incidentIndex+1 < len(aggregates) && aggregates[incidentIndex+1].unobservable)
	return incident, nil, "", predecessorOutsideWindow, true
}

func approximatelyEqualNetEscrowBytes(a, b int64) bool {
	if a <= 0 || b <= 0 {
		return false
	}
	if a > b {
		a, b = b, a
	}
	return float64(a)/float64(b) >= 0.8
}
