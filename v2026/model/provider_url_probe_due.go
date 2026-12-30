// Durable URL cycles admit bounded work before any provider tunnel opens.
package model

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// A durable admission token and trailing-four-hour measured-run deficit travel with
// the existing provider place. OutcomeCount is a monotonic receipt ordinal.
type ProviderUrlProbeDue struct {
	ClientId       server.Id `json:"client_id"`
	CountryCode    string    `json:"country_code,omitempty"`
	Region         string    `json:"region,omitempty"`
	CycleStartedAt time.Time `json:"cycle_started_at"`
	RunsNeeded     int       `json:"runs_needed"`
	// Deprecated wire alias for rolling upgrades; capability v2 defines both
	// fields as the measured-run deficit, including accepted failures.
	SuccessesNeeded      int                        `json:"successes_needed"`
	OutcomeCount         int                        `json:"outcome_count"`
	ClaimOrdinal         int64                      `json:"claim_ordinal"`
	ClaimedAt            time.Time                  `json:"claimed_at"`
	CompletedRunCount    *int64                     `json:"completed_run_count,omitempty"`
	SecurityDestinations []egresshealth.Destination `json:"security_destinations,omitempty"`
	// The provider's network, set on every claim. One network's providers
	// share an operator and often one failure, so the prober's URL common-mode
	// guard counts one turn per network.
	NetworkId *server.Id `json:"network_id,omitempty"`
	// The IP families the provider advertises (ProviderIpFamilyOfProven over
	// its reliability row's proven families), the category find-providers2
	// serves for it: dualstack, v4-only, or v6-only, which the claim never
	// issues. The prober makes its URL loads over each family it names
	// (qualityprobe/egresshealth url_family.go); a prober that predates it
	// ignores it and probes IPv4.
	IpFamily connect.IpFamily `json:"ip_family,omitempty"`
	// The turn measures post-quantum: its tunnel opens an opportunistic
	// end-to-end session with the provider and reports its outcome as e2e
	// evidence (provider_url_probe_post_quantum.go). A prober that predates
	// it ignores it and opens none.
	PostQuantum bool `json:"post_quantum,omitempty"`
	// The turn makes the full test once its URL's result is fixed: a real
	// download and the app's speed test, in the tunnel it already has, stored
	// as full_test evidence (qualityprobe/egresshealth url_fulltest.go). A
	// prober that predates it ignores it.
	FullTest bool `json:"full_test,omitempty"`
	// The turn may load a site of the provider's country that is not scored
	// yet, beside its own load and once that one's result is fixed. The claim
	// leaves it unset: whoever serves the claim marks the turns once it is
	// complete (provider_url_probe_country_check_turns.go). A prober that
	// predates it ignores it.
	CountryCheck bool `json:"country_check,omitempty"`
}

// A stable provider slot belongs to one logical shard, independently of the
// taskworker host. Power-of-two geometries preserve the old hash mapping.
const ProviderUrlProbeSlotCount = 1024

// Replace measurements before they leave the four-hour window. This covers
// the default 259-second URL turn (a dual-stack provider's, its HTTP/3 and
// IPv6 legs included, measuring post-quantum, its seal waits included) plus
// 90 seconds for control/publication and 11 seconds of scheduling margin. It
// is not extra quota credit or a promise that a stalled worker finishes.
// Admission still owns one 15-minute claim.
const ProviderUrlProbeRenewalHeadroom = 6 * time.Minute

// Owner decision 2026-10-15 (task #57, option A): a quota-full renewal is due
// at the earlier of its replacement horizon, the oldest counted run plus
// RefreshAge-RenewalHeadroom (3h54m), and the latest accepted result plus this
// spacing, a tenth of RefreshAge (24 minutes). Anchoring every renewal to the
// oldest run alone kept a cohort measured together, such as an outage catch-up
// at the one-minute recovery pace, due together in every later cycle: its ten
// runs were replaced in one burst every 3h54m. The spacing pulls renewals into
// the gap that follows such a cluster, so the cluster dissolves within one
// cycle, with no timer, random draw or setting.
//
// Bounds, with latest the newest accepted result and oldest the oldest of the
// latest ten runs:
//   - never later than oldest+3h54m, the deadline before this change, so no
//     deadline moves later and the six-minute RenewalHeadroom is untouched;
//   - never earlier than latest+24m unless that horizon is earlier still, so a
//     quota-full provider is not admitted again within 24 minutes of its
//     latest result.
//
// With no turn latency no run expires before its renewal. A provider has one
// claim at a time, though, so the renewals that the horizon decides back to
// back at the tail of a cluster, in the first cycle after it, land a turn
// latency apart, and the last of them can land a few minutes after the run it
// replaces expired. Under the oldest-run anchor all ten renewals of a cluster
// queued that way, every cycle.
//
// Once a provider is spread, its ten gaps are at most 24 minutes plus a turn
// latency and sum to 3h54m plus one, so both bounds meet and each renewal is
// again due at its horizon: the steady-state rate is the rate before this
// change. A per-provider offset would have no room there, and in the
// transient it only slows the spread.
//
// A row without a latest result (NULL) keeps the horizon alone.
const ProviderUrlProbeRenewalSpacing = ProviderEgressProbeRefreshAge / ProviderUrlProbeRunTarget

// The one quota-full renewal deadline. Its readers take it with the second look
// a failure after a good record calls for (providerUrlProbeQuotaFullDueAtSql);
// the census reads only the stored deadline, so all of them agree on dueness.
// LEAST ignores a NULL latest result.
func providerUrlProbeRenewalAtSql(oldestRunExpression, latestResultExpression string) string {
	return fmt.Sprintf("LEAST(%s + interval '%d seconds', %s + interval '%d seconds')",
		oldestRunExpression, int((ProviderEgressProbeRefreshAge-ProviderUrlProbeRenewalHeadroom)/time.Second),
		latestResultExpression, int(ProviderUrlProbeRenewalSpacing/time.Second))
}

// The latest ten accepted measurements suffice to decide whether at least ten
// will remain at the replacement horizon; any older measurements expire first.
// Full cohorts before their renewal deadline, and before a second look, do not
// receive another measured turn.
func providerUrlProbeMeasuredWorkDueSql(recentAlias, clientIdExpression, latestResultExpression, nowExpression, targetExpression string) string {
	return fmt.Sprintf("(%s.run_count < %s OR %s <= %s::timestamp)", recentAlias, targetExpression,
		providerUrlProbeQuotaFullDueAtSql(clientIdExpression, recentAlias+".oldest_run_at", latestResultExpression, nowExpression), nowExpression)
}

// Compatibility readers share the exact slot-to-shard mapping with indexed
// admission. hashtext is signed, so normalize the stable slot before modulo.
func providerUrlProbeShardSql(clientExpression, shardCountExpression string) string {
	return fmt.Sprintf(`(((hashtext(%s::text) %% %d)+%d) %% %d) %% %s`,
		clientExpression, ProviderUrlProbeSlotCount, ProviderUrlProbeSlotCount, ProviderUrlProbeSlotCount, shardCountExpression)
}

// Stable per-provider jitter spreads recurring work without retaining a timer
// or tunnel. Quota-full scheduling is separately tied to the oldest counted run.
func providerUrlProbePacedAttemptSql(cycleAlias, measuredAtParam, acceptedSuccessesParam string, measuredDeficit ...string) string {
	rules := GetProviderEgressRules()
	defaults := DefaultProviderEgressRules()
	successSeconds, failureSeconds := rules.UrlSuccessIntervalSeconds, rules.UrlFailureIntervalSeconds
	if successSeconds == 0 {
		successSeconds = defaults.UrlSuccessIntervalSeconds
	}
	if failureSeconds == 0 {
		failureSeconds = defaults.UrlFailureIntervalSeconds
	}
	// A mature rolling deficit needs replenishment even when its latest
	// measurement succeeded. Waiting the warmup success interval can lose
	// additional retained measurements before that provider becomes due again.
	// Only the accepted-history writer supplies this measured deficit; setup
	// completion keeps its existing independent pacing contract.
	recovery := "false"
	if len(measuredDeficit) != 0 {
		recovery = fmt.Sprintf("(%s) AND %s.cycle_started_at <= %s::timestamp - interval '%d seconds'",
			measuredDeficit[0], cycleAlias, measuredAtParam, int(ProviderEgressProbeRefreshAge/time.Second))
	}
	paced := fmt.Sprintf(`%[2]s::timestamp + ((CASE WHEN %[3]s > 0 AND NOT (%[6]s) THEN %[4]d ELSE %[5]d END)
		* (0.9 + (((hashtext(%[1]s.client_id::text) %% 2001) + 2001) %% 2001)::double precision / 10000)
		* interval '1 second')`, cycleAlias, measuredAtParam, acceptedSuccessesParam,
		successSeconds, failureSeconds, recovery)
	if len(measuredDeficit) == 0 {
		return paced
	}
	// Only an accepted warm success can reserve beyond its cycle's maturity.
	// Cap that deficit's pace; active claims and setup completion stay unchanged.
	maturity := fmt.Sprintf("%s.cycle_started_at + interval '%d seconds'", cycleAlias, int(ProviderEgressProbeRefreshAge/time.Second))
	return fmt.Sprintf(`CASE WHEN (%s) AND %s > 0 AND %s::timestamp < (%s)
		THEN LEAST((%s), (%s)) ELSE (%s) END`, measuredDeficit[0], acceptedSuccessesParam,
		measuredAtParam, maturity, paced, maturity, paced)
}

// The pace of a provider with a finding still pending or judged its own
// (providerHasUrlSecurityRecheckSql): never faster than a fully measured
// provider is renewed, ProviderUrlProbeRenewalSpacing (24 minutes) after its
// receipt, with the same stable per-provider jitter as every paced attempt.
// Such a provider is claimable past its quota and half of its turns are
// rechecks, so without this cap a failed recheck re-paced it at the failure
// interval (one minute): a site fault that left one finding on every provider
// probing a site multiplied fleet probe load and aimed the rechecks at the
// broken site. At this pace a finding never makes a provider cost more turns
// than a fully measured one, so no TLS fault, however wide, raises probe load.
func providerUrlProbeSecurityPacedAttemptSql(cycleAlias, measuredAtParam, pacedExpression string) string {
	return fmt.Sprintf(`GREATEST((%s), %s::timestamp + (%d
		* (0.9 + (((hashtext(%s.client_id::text) %% 2001) + 2001) %% 2001)::double precision / 10000)
		* interval '1 second'))`,
		pacedExpression, measuredAtParam, int(ProviderUrlProbeRenewalSpacing/time.Second), cycleAlias)
}

// This success-only projection remains diagnostic. It cannot satisfy the
// measured-run quota by itself or change the separate eight-hour quality ratio.
func providerUrlProbeSuccessWindowSql(clientIdExpression, nowExpression string) string {
	return fmt.Sprintf(`SELECT COUNT(*)::integer AS success_count, MIN(measured_at) AS oldest_success_at
		FROM (SELECT measured_at FROM provider_egress_health_history
			WHERE client_id=%s AND url_probe AND url_probe_policy_version=%d AND ok_count=1
			AND measured_at > %s::timestamp - interval '%d seconds'
			AND measured_at <= %s::timestamp
			ORDER BY measured_at DESC LIMIT %d) AS recent_successes`, clientIdExpression, SelectedProviderUrlProbePolicyVersion(), nowExpression,
		int(ProviderEgressProbeRefreshAge/time.Second), nowExpression, ProviderUrlProbeRunTarget)
}

// One accepted, admitted, selected-policy measurement is either success or
// failure: E=total_count-ok_count. Setup/attempt-only and security-only reports
// have no measured row or total_count=0; grouped/legacy versions do not count.
// The partial index bounds reads to the latest ten runs, with strict expiry
// and no future credit. Immutable run_id identity deduplicates publication.
func providerUrlProbeRunWindowSql(clientIdExpression, nowExpression string, policies ...int) string {
	policy := 0
	if len(policies) == 0 {
		policy = SelectedProviderUrlProbePolicyVersion()
	} else {
		policy = policies[0]
	}
	return fmt.Sprintf(`SELECT COUNT(*)::integer AS run_count, MIN(measured_at) AS oldest_run_at
		FROM (SELECT measured_at FROM provider_egress_health_history
			WHERE client_id=%s AND url_probe AND url_probe_policy_version=%d
			AND total_count=1 AND (ok_count=0 OR ok_count=1)
			AND measured_at > %s::timestamp - interval '%d seconds'
			AND measured_at <= %s::timestamp
			ORDER BY measured_at DESC LIMIT %d) AS recent_runs`, clientIdExpression, policy, nowExpression,
		int(ProviderEgressProbeRefreshAge/time.Second), nowExpression, ProviderUrlProbeRunTarget)
}

// The rollup seeds never-probed providers once. Its ordered next-attempt index
// supplies a bounded candidate head; row locks prevent duplicate admission and
// advance the retry deadline atomically. Rejected stale hints leave the ordered
// head without changing progress. Accepted measured failures count; local
// setup and attempt-only reports do not. Runs expire individually; the
// admission token never resets.
func ClaimProviderUrlProbeDue(ctx context.Context, now time.Time, limit, shardIndex, shardCount int) []ProviderUrlProbeDue {
	return ClaimProviderUrlProbeDueWithStatus(ctx, now, limit, shardIndex, shardCount).Providers
}

// Readiness metadata prevents a bounded maintenance page from looking like an
// empty due cohort. The accepted writer epoch is operator-attested, not inferred.
type ProviderUrlProbeDueResult struct {
	Providers                  []ProviderUrlProbeDue `json:"providers"`
	PriorityMaintenancePending bool                  `json:"priority_maintenance_pending,omitempty"`
	CompletedRunPriorityReady  bool                  `json:"completed_run_priority_ready"`
	CompletedRunPrioritySince  *time.Time            `json:"completed_run_priority_since,omitempty"`
}

// Maintains owned counts before priority selection. Both legacy and priority
// order issue durable run identities, so receipt ingestion precedes activation.
func ClaimProviderUrlProbeDueWithStatus(ctx context.Context, now time.Time, limit, shardIndex, shardCount int) ProviderUrlProbeDueResult {
	return ClaimProviderUrlProbeDueWithObservation(ctx, now, limit, shardIndex, shardCount, nil)
}

// Observation is optional and request-local; it never changes the wire result
// or the transaction, statement, claim, and cleanup ordering.
func ClaimProviderUrlProbeDueWithObservation(ctx context.Context, now time.Time, limit, shardIndex, shardCount int, observation *ProviderUrlProbeDueObservation) (result ProviderUrlProbeDueResult) {
	observation.measure(ProviderUrlProbeDueModel, func() {
		result = claimProviderUrlProbeDue(ctx, now, limit, shardIndex, shardCount, observation)
	})
	return
}

func claimProviderUrlProbeDue(ctx context.Context, now time.Time, limit, shardIndex, shardCount int, observation *ProviderUrlProbeDueObservation) ProviderUrlProbeDueResult {
	result := ProviderUrlProbeDueResult{Providers: []ProviderUrlProbeDue{}}
	if limit <= 0 || shardCount < 1 || ProviderUrlProbeSlotCount < shardCount || shardIndex < 0 || shardIndex >= shardCount {
		return result
	}
	since := GetProviderEgressRules().UrlCompletedRunPrioritySince
	if !since.IsZero() {
		result.CompletedRunPrioritySince = &since
	}
	result.CompletedRunPriorityReady = providerUrlProbeCompletedPriorityReady(now)
	// Ordinary admission orders by due time alone, so it retires expired
	// completed runs once per shard interval rather than on every claim.
	ordinaryExpiry := !result.CompletedRunPriorityReady && providerUrlProbeOrdinaryExpiryDue(ctx, now, shardIndex, shardCount)
	ordinaryExpiryComplete := false
	observation.measure(ProviderUrlProbeDueClaimTransaction, func() {
		server.Tx(ctx, func(tx server.PgTx) {
			observation.measure(ProviderUrlProbeDueClaimBody, func() {
				// A serialization/deadlock retry must discard the rolled-back result.
				result.Providers = []ProviderUrlProbeDue{}
				result.PriorityMaintenancePending = false
				ordinaryExpiryComplete = false
				// Retry admission once after a bounded repair of an old, idle,
				// completed quota deadline. Never widen the ordinary due cutoff.
				for pass := 0; pass < 2; pass++ {
					if result.CompletedRunPriorityReady || ordinaryExpiry {
						maintained, expired := maintainProviderUrlProbeCompletedPriority(ctx, tx, now, shardIndex, shardCount, result.CompletedRunPriorityReady, observation)
						if result.CompletedRunPriorityReady && !maintained {
							result.PriorityMaintenancePending = true
							return
						}
						ordinaryExpiryComplete = ordinaryExpiry && expired < providerUrlProbeExpiryClients
					}
					observation.measure(ProviderUrlProbeDueClaimQueryRows, func() {
						claimSql := providerUrlProbeDueSql(shardIndex, shardCount, result.CompletedRunPriorityReady)
						// only the sharded statement, one branch per owned slot,
						// costs more to plan than to run
						genericPlan := 1 < shardCount
						if genericPlan {
							for _, setting := range providerUrlProbeClaimPlanSettings {
								server.RaisePgResult(tx.Exec(ctx, setting))
							}
						}
						rows, err := tx.Query(ctx, claimSql,
							now.UTC(), ProvideModePublic, limit, shardCount, shardIndex,
							ProviderUrlProbeRunTarget, now.Add(ProviderEgressProbeAttemptBackoff).UTC())
						server.WithPgResult(rows, err, func() {
							for rows.Next() {
								var provider ProviderUrlProbeDue
								var securityDestinations []byte
								var networkId server.Id
								var ipv4Proven, ipv6Proven bool
								server.Raise(rows.Scan(&provider.ClientId, &provider.CycleStartedAt, &provider.RunsNeeded, &provider.OutcomeCount,
									&provider.CountryCode, &provider.Region, &securityDestinations,
									&provider.ClaimOrdinal, &provider.ClaimedAt, &provider.CompletedRunCount, &networkId,
									&ipv4Proven, &ipv6Proven))
								server.Raise(json.Unmarshal(securityDestinations, &provider.SecurityDestinations))
								provider.NetworkId = &networkId
								provider.IpFamily = ProviderIpFamilyOfProven(ipv4Proven, ipv6Proven)
								provider.SuccessesNeeded = provider.RunsNeeded
								result.Providers = append(result.Providers, provider)
							}
						})
						if genericPlan {
							for _, setting := range providerUrlProbeClaimPlanRestore {
								server.RaisePgResult(tx.Exec(ctx, setting))
							}
						}
						if Testing_ProviderUrlProbeClaimSession != nil {
							Testing_ProviderUrlProbeClaimSession(ctx, tx, claimSql)
						}
					})
					if pass != 0 || len(result.Providers) != 0 || repairProviderUrlProbeLegacyDeadlines(ctx, tx, now, limit, shardIndex, shardCount) == 0 {
						return
					}
				}
			})
		}, observation.database(false))
	})
	// Only a committed partial page closes the interval: a full page may leave
	// more, and a failed write also leaves the next admission to sweep.
	if ordinaryExpiryComplete {
		_ = writeProviderUrlProbeOrdinaryExpiry(ctx, providerUrlProbeOrdinaryExpiryKey(shardIndex, shardCount), now)
	}
	// which issued turns measure post-quantum, decided after the claim's
	// transaction so its row locks are not held for the reads
	markProviderUrlProbePostQuantumTurns(ctx, now, result.Providers, DefaultProviderUrlProbePostQuantumSettings())
	// and which carry a full test
	markProviderUrlProbeFullTestTurns(ctx, now, result.Providers, DefaultProviderFullTestSettings())
	// Two-day receipt storage cleanup has a durable Taskworker owner. Current
	// completion expiry above and measured-history clock predicates retain all
	// admission authority even when that independent cleanup is delayed;
	// ordinary admission reads neither completed counts nor their expiry.
	return result
}

// A sharded claim runs on one generic plan, built once for each session that
// prepares it and reused by every later claim there. The sharded statement is
// a union of one ordered branch per owned slot (256 at the production 4
// shards), and planning it takes 30-55 ms on Main (12-18), against 0.3 ms to
// reuse a built plan; on a 100k local fleet, custom planning took 8-10 ms and
// ran longer than the executor's own start and end (2-4 ms), and the generic
// plan executed as fast as the custom one (10-27 ms both). Each execution that
// planned a custom plan paid that, and the claims spent about one backend of
// Main's CPU (15-17 ms a call) outside their executions. The generic plan is
// the one the 100k-fleet plan tests check for the ordinary and the priority
// claim at 3, 4 and 256 shards (TestUrlProbeDueEmptyShardPlan,
// TestUrlCompletedPriority100kGenericClaimPlans), and on Main its estimated
// cost is below the custom plan's. The single-shard claim keeps the planner's
// choice: it plans in 1-2.5 ms, and its generic plan executed 5-7 times slower
// than its custom one on the same fleet. The setting is transaction-local and
// is put back after the claim, so the transaction's other statements
// (maintenance, the legacy repair) plan as before.
var providerUrlProbeClaimPlanSettings = []string{
	`SET LOCAL plan_cache_mode = force_generic_plan`,
}

// Back to the session's own setting for the rest of the claim's transaction.
var providerUrlProbeClaimPlanRestore = []string{
	`SET LOCAL plan_cache_mode = DEFAULT`,
}

// Testing_ProviderUrlProbeClaimSession, when set, runs right after the claim's
// statement (claimSql) on the session that ran it, inside the claim's
// transaction, so a test can read how the session planned it. Test only, and
// never set in production.
var Testing_ProviderUrlProbeClaimSession func(ctx context.Context, query server.PgCanQuery, claimSql string)

// One shared statement is exercised by admission and its query-plan regression.
func providerUrlProbeDueSql(shardIndex, shardCount int, priorities ...bool) string {
	priority := len(priorities) > 0 && priorities[0]
	predicate := ""
	cycleOrder := "cycle.next_attempt_at,cycle.client_id"
	mergeOrder := "next_attempt_at,client_id"
	slotOrder := "slot_candidates.next_attempt_at,slot_candidates.client_id"
	resultOrder := "candidates.next_attempt_at,claimed.client_id"
	countProjection := "NULL::bigint"
	if priority {
		predicate = " AND cycle.completed_priority_ready"
		cycleOrder = "cycle.completed_run_count," + cycleOrder
		mergeOrder = "completed_run_count," + mergeOrder
		slotOrder = "slot_candidates.completed_run_count," + slotOrder
		resultOrder = "candidates.completed_run_count," + resultOrder
		countProjection = "candidates.completed_run_count"
	}
	head := fmt.Sprintf(`WITH head AS MATERIALIZED (
				SELECT cycle.client_id, cycle.next_attempt_at, cycle.completed_run_count, cycle.latest_result_at
				FROM provider_egress_probe_cycle AS cycle
				WHERE cycle.eligible AND cycle.next_attempt_at <= $1%s
				AND $4=1 AND $5=0
				ORDER BY %s
				LIMIT $3
				FOR UPDATE OF cycle SKIP LOCKED
			)`, predicate, cycleOrder)
	if shardCount > 1 {
		// Ordered UNION branches permit Merge Append to advance only the slot
		// holding the next oldest row. A lateral join followed by Sort would
		// eagerly read owned_slots*limit rows even for one small admission.
		branches := []string{}
		for slot := shardIndex; slot < ProviderUrlProbeSlotCount; slot += shardCount {
			branches = append(branches, fmt.Sprintf(`(SELECT cycle.client_id,cycle.next_attempt_at,cycle.completed_run_count
				FROM provider_egress_probe_cycle AS cycle
				WHERE cycle.eligible AND cycle.slot_id=%d AND cycle.next_attempt_at<=$1%s
				ORDER BY %s LIMIT $3)`, slot, predicate, cycleOrder))
		}
		head = fmt.Sprintf(`WITH slot_candidates AS MATERIALIZED (
				%s ORDER BY %s LIMIT $3
			), head AS MATERIALIZED (
				SELECT cycle.client_id,cycle.next_attempt_at,cycle.completed_run_count,cycle.latest_result_at
				FROM slot_candidates CROSS JOIN LATERAL (
					SELECT cycle.client_id,cycle.next_attempt_at,cycle.completed_run_count,cycle.latest_result_at
					FROM provider_egress_probe_cycle AS cycle
					WHERE cycle.client_id=slot_candidates.client_id
					AND cycle.eligible AND cycle.next_attempt_at<=$1%s AND $4=%d AND $5=%d
					OFFSET 0 FOR UPDATE OF cycle SKIP LOCKED
				) AS cycle
				ORDER BY %s LIMIT $3
			)`, strings.Join(branches, " UNION ALL "), mergeOrder, predicate, shardCount, shardIndex, slotOrder)
	}
	// Generic plans cannot estimate a parameterized LIMIT's actual head size.
	// Keep admission lookups parameterized by each head row, and give UPDATE
	// targets explicit bounded key arrays as well as their exact identity joins.
	return fmt.Sprintf(head+`, candidates AS MATERIALIZED (
				SELECT head.*, provider.country_location_id, provider.region_location_id, provider.network_id,
					provider.ipv4_proven, provider.ipv6_proven
				FROM head
				CROSS JOIN LATERAL (
					SELECT provider.country_location_id, provider.region_location_id, client.network_id,
						provider.ipv4_proven, provider.ipv6_proven
					FROM network_client_location_reliability AS provider
					JOIN network_client AS client USING (client_id)
					WHERE provider.client_id=head.client_id
					AND provider.connected AND provider.valid
					AND (provider.ipv4_proven OR NOT provider.ipv6_proven)
					AND client.active AND client.source_client_id IS NULL
					AND EXISTS (SELECT 1 FROM provide_key AS key
						WHERE key.client_id=head.client_id AND key.provide_mode=$2)
					AND %s
					OFFSET 0
				) AS provider
			), ineligible_head AS (
				UPDATE provider_egress_probe_cycle AS cycle SET eligible = false
				FROM head WHERE cycle.client_id = head.client_id
				AND cycle.client_id=ANY(ARRAY(SELECT client_id FROM head))
				AND NOT EXISTS (SELECT 1 FROM candidates WHERE candidates.client_id = head.client_id)
				RETURNING cycle.client_id
			), measured AS MATERIALIZED (
				SELECT candidates.*, recent.run_count, recent.oldest_run_at, successes.success_count,
					`+providerUrlProbeMeasuredWorkDueSql("recent", "candidates.client_id", "candidates.latest_result_at", "$1", "$6")+` AS measured_work_due,
					security.security_exception
				FROM candidates CROSS JOIN LATERAL (%s) AS recent
				CROSS JOIN LATERAL (%s) AS successes
				CROSS JOIN LATERAL (SELECT (%s) AS security_exception OFFSET 0) AS security
			), claimed AS (
				UPDATE provider_egress_probe_cycle AS cycle SET
					success_count = measured.success_count,
					completed_priority_ready = false,
					claim_ordinal = cycle.claim_ordinal + CASE WHEN measured.measured_work_due OR measured.security_exception THEN 1 ELSE 0 END,
					next_attempt_at = CASE WHEN NOT measured.measured_work_due AND NOT measured.security_exception
						THEN %s ELSE $7 END
				FROM measured WHERE cycle.client_id=measured.client_id
				AND cycle.client_id=ANY(ARRAY(SELECT client_id FROM measured))
				RETURNING cycle.client_id, cycle.cycle_started_at, cycle.success_count, cycle.outcome_count, cycle.claim_ordinal,
					measured.security_exception, measured.run_count, measured.measured_work_due
			), issued AS (
				INSERT INTO provider_url_probe_run(client_id,claim_ordinal,claimed_at)
				SELECT client_id,claim_ordinal,$1 FROM claimed
				WHERE claimed.measured_work_due OR claimed.security_exception
				RETURNING client_id,claim_ordinal,claimed_at
			)
			SELECT claimed.client_id, claimed.cycle_started_at, GREATEST(0, $6-claimed.run_count),
				claimed.outcome_count,
				COALESCE(country.country_code, ''), COALESCE(region.location_name, ''),
				COALESCE((SELECT jsonb_agg(security.destination ORDER BY security.url_key)
					FROM provider_egress_url_security AS security
					WHERE security.client_id=claimed.client_id AND `+providerUrlSecurityRechecksSql("security")+`), '[]'::jsonb),
				claimed.claim_ordinal, issued.claimed_at, %s, candidates.network_id,
				candidates.ipv4_proven, candidates.ipv6_proven
			FROM claimed JOIN issued USING(client_id,claim_ordinal)
			JOIN candidates USING (client_id)
			LEFT JOIN LATERAL (SELECT country_code FROM location
				WHERE location_id=candidates.country_location_id OFFSET 0) AS country ON true
			LEFT JOIN LATERAL (SELECT location_name FROM location
				WHERE location_id=candidates.region_location_id OFFSET 0) AS region ON true
			WHERE claimed.measured_work_due OR claimed.security_exception
			ORDER BY %s
		`, providerUrlProbeAdmissionSql("provider"), providerUrlProbeRunWindowSql("candidates.client_id", "$1"),
		providerUrlProbeSuccessWindowSql("candidates.client_id", "$1"),
		providerHasUrlSecurityRecheckSql("candidates.client_id"), providerUrlProbeQuotaFullDueAtSql("measured.client_id", "measured.oldest_run_at", "measured.latest_result_at", "$1"),
		countProjection, resultOrder)
}
