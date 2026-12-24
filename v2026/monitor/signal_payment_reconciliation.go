package monitor

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

// The stores the hourly reconciler passes over (model.PaymentReconcileStores),
// sorted: the health reader expects a watermark from each and the repair
// reader accepts a repair from each.
var paymentReconciliationStores = slices.Sorted(slices.Values(model.PaymentReconcileStores))

// paymentReconciliationValuesSql renders the stores as the rows of a VALUES
// list: ('apple'), ('bitcoin'), ...
func paymentReconciliationValuesSql(stores []string) string {
	rows := make([]string, 0, len(stores))
	for _, store := range stores {
		rows = append(rows, "("+paymentFailuresSqlList([]string{store})+")")
	}
	return strings.Join(rows, ", ")
}

var paymentReconciliationHealthQuery = `
/* monitor-signal-2.21-payment-reconciliation-health */
WITH expected_store(store) AS (
    VALUES ` + paymentReconciliationValuesSql(paymentReconciliationStores) + `
), heartbeat AS (
    SELECT max(event_time) AS event_time
    FROM payment_reconciliation_event
    WHERE store = 'all' AND action = 'heartbeat' AND NOT dry_run
), task_state AS (
    SELECT count(*)::bigint AS task_count,
           count(*) FILTER (WHERE reschedule_error IS NOT NULL)::bigint AS task_error_count,
           count(*) FILTER (WHERE claim_time > now() - interval '2 minutes')::bigint AS task_claimed_count
    FROM pending_task
    WHERE function_name = 'github.com/urnetwork/server/taskworker/work.PaymentReconcile'
)
SELECT expected_store.store,
       COALESCE(extract(epoch FROM now() - heartbeat.event_time)::bigint, -1),
       COALESCE(extract(epoch FROM now() - watermark.update_time)::bigint, -1),
       (SELECT count(*) FROM payment_reconciliation_event event
        WHERE event.store = expected_store.store
          AND event.action = 'skipped_store'
          AND NOT event.dry_run
          AND event.event_time >= now() - interval '3 hours')::bigint,
       (SELECT count(*) FROM payment_reconciliation_event event
        WHERE event.store = expected_store.store
          AND event.action = 'error'
          AND NOT event.dry_run
          AND event.event_time >= now() - interval '3 hours')::bigint,
       COALESCE((SELECT extract(epoch FROM now() - max(event.event_time))::bigint
                 FROM payment_reconciliation_event event
                 WHERE event.store = expected_store.store AND NOT event.dry_run), -1),
       task_state.task_count,
       task_state.task_error_count,
       task_state.task_claimed_count
FROM expected_store
CROSS JOIN heartbeat
CROSS JOIN task_state
LEFT JOIN payment_reconciliation_watermark watermark
  ON watermark.store = expected_store.store
ORDER BY expected_store.store
`

const paymentReconciliationRepairQuery = `
/* monitor-signal-2.21-payment-reconciliation-repairs */
WITH reconciliation_run AS (
    SELECT DISTINCT run_id
    FROM payment_reconciliation_event
    WHERE store = 'all'
      AND action = 'heartbeat'
      AND NOT dry_run
      AND event_time >= now() - interval '24 hours'
)
SELECT event.store,
       event.action,
       count(*)::bigint,
       extract(epoch FROM now() - max(event.event_time))::bigint
FROM payment_reconciliation_event event
INNER JOIN reconciliation_run ON reconciliation_run.run_id = event.run_id
WHERE event.action IN ('credited', 'ended', 'entitlement_repaired')
  AND NOT event.dry_run
  AND event.event_time >= now() - interval '24 hours'
GROUP BY event.store, event.action
ORDER BY event.store, event.action
`

const paymentReconciliationUnfulfillableQuery = `
/* monitor-signal-2.21-payment-reconciliation-unfulfillable */
SELECT count(DISTINCT evidence)::bigint,
       count(*)::bigint,
       count(DISTINCT run_id)::bigint,
       count(*) FILTER (
           WHERE evidence IS NULL
              OR btrim(evidence) = ''
              OR COALESCE(details::jsonb ->> 'reason', '') NOT IN ('destination_deleted', 'destination_unresolved', 'credit_error')
              OR (details::jsonb ->> 'leg') IS DISTINCT FROM 'credit'
       )::bigint,
       COALESCE(extract(epoch FROM now() - max(event_time))::bigint, -1)
FROM payment_reconciliation_event
WHERE store = 'stripe'
  AND action = 'credit_unfulfillable'
  AND NOT dry_run
  AND event_time >= now() - interval '24 hours'
  -- The S11 webhook writer has a separate, valid audit contract. Its uncredited
  -- payment remains observable through payment-failures (§2.22).
  -- Exclude only the complete tuple; malformed webhook rows still page here.
  AND NOT (
      evidence IS NOT NULL
      AND btrim(evidence) <> ''
      AND COALESCE(details::jsonb ->> 'reason', '') = 'destination_unresolved'
      AND COALESCE(details::jsonb ->> 'leg', '') = 'webhook'
  )
`

const (
	paymentReconciliationHeartbeatMaximumAge = 150 * time.Minute
	paymentReconciliationWatermarkWarnAge    = 3 * time.Hour
	paymentReconciliationWatermarkPageAge    = 6 * time.Hour
)

// SIGNALS.md §2.21 maps to signal_payment_reconciliation.go and
// signal_payment_reconciliation_test.go.
func NewPaymentReconciliationSignal() Signal {
	return &signalAdapter{
		number: "2.21",
		key:    "payment-reconciliation",
		name:   "Payment reconciliation liveness and repair audit",
		probe:  paymentReconciliationProbe{},
	}
}

type paymentReconciliationProbe struct{}

func (paymentReconciliationProbe) id() string             { return "pg/payment-reconciliation" }
func (paymentReconciliationProbe) tier() string           { return tierPage }
func (paymentReconciliationProbe) cadence() time.Duration { return 5 * time.Minute }

type paymentReconciliationStoreState struct {
	store            string
	heartbeatAge     int64
	watermarkAge     int64
	skipped          int64
	errors           int64
	latestEventAge   int64
	taskCount        int64
	taskErrorCount   int64
	taskClaimedCount int64
}

// Each query owns its complete aggregate. A failed source cannot erase
// independently proven findings or make the remaining source look healthy.
func (paymentReconciliationProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	findings := []finding{}
	for _, source := range []struct {
		target string
		query  string
		reduce func([]pgRow) ([]finding, error)
	}{
		{
			target: "payment-reconciliation/health",
			query:  paymentReconciliationHealthQuery,
			reduce: func(rows []pgRow) ([]finding, error) {
				states, err := parsePaymentReconciliationStates(rows)
				if err != nil {
					return nil, err
				}
				return paymentReconciliationHealthFindings(states), nil
			},
		},
		{
			target: "payment-reconciliation/repairs",
			query:  paymentReconciliationRepairQuery,
			reduce: paymentReconciliationRepairFindings,
		},
		{
			target: "payment-reconciliation/unfulfillable",
			query:  paymentReconciliationUnfulfillableQuery,
			reduce: paymentReconciliationUnfulfillableFindings,
		},
	} {
		if err := ctx.Err(); err != nil {
			return findings, err
		}
		rows, err := env.runner.pg(ctx, source.query)
		if contextErr := ctx.Err(); contextErr != nil {
			if err != nil {
				return findings, err
			}
			return findings, contextErr
		}
		if err != nil {
			// Intentional host exclusion keeps the adapter's scope-policy warning.
			if hostScopeOnlyError(err) {
				return findings, err
			}
			findings = append(findings, cannotObserveFinding(source.target, err))
			continue
		}
		sourceFindings, err := source.reduce(rows)
		if err != nil {
			findings = append(findings, cannotObserveFinding(source.target, fmt.Errorf("invalid response: payment reconciliation aggregate")))
			continue
		}
		findings = append(findings, sourceFindings...)
	}
	return findings, nil
}

// Counts and ages must match their source domains, and the single heartbeat
// and task aggregates must repeat identically across the complete store set.
func parsePaymentReconciliationStates(rows []pgRow) ([]paymentReconciliationStoreState, error) {
	expected := make(map[string]bool, len(paymentReconciliationStores))
	for _, store := range paymentReconciliationStores {
		expected[store] = false
	}
	states := make([]paymentReconciliationStoreState, 0, len(expected))
	for _, row := range rows {
		if len(row) != 9 {
			return nil, fmt.Errorf("payment reconciliation health returned %d columns, want 9", len(row))
		}
		store := strings.TrimSpace(row.str(0))
		seen, ok := expected[store]
		if !ok {
			return nil, fmt.Errorf("payment reconciliation health returned an unknown store")
		}
		if seen {
			return nil, fmt.Errorf("payment reconciliation health repeated a store")
		}
		expected[store] = true
		values := make([]int64, 0, 8)
		for column := 1; column < 9; column++ {
			value, parseErr := parseStrictInt64(row.str(column))
			if parseErr != nil {
				return nil, fmt.Errorf("payment reconciliation health %s column %d: %w", store, column, parseErr)
			}
			values = append(values, value)
		}
		state := paymentReconciliationStoreState{
			store: store, heartbeatAge: values[0], watermarkAge: values[1], skipped: values[2],
			errors: values[3], latestEventAge: values[4], taskCount: values[5],
			taskErrorCount: values[6], taskClaimedCount: values[7],
		}
		if state.heartbeatAge < -1 || state.watermarkAge < -1 || state.latestEventAge < -1 {
			return nil, fmt.Errorf("payment reconciliation health returned an invalid age")
		}
		if state.skipped < 0 || state.errors < 0 || state.taskCount < 0 || state.taskErrorCount < 0 || state.taskClaimedCount < 0 {
			return nil, fmt.Errorf("payment reconciliation health returned a negative count")
		}
		if state.taskErrorCount > state.taskCount || state.taskClaimedCount > state.taskCount {
			return nil, fmt.Errorf("payment reconciliation health returned inconsistent task counts")
		}
		if len(states) > 0 {
			shared := states[0]
			if state.heartbeatAge != shared.heartbeatAge || state.taskCount != shared.taskCount ||
				state.taskErrorCount != shared.taskErrorCount || state.taskClaimedCount != shared.taskClaimedCount {
				return nil, fmt.Errorf("payment reconciliation health returned inconsistent shared aggregates")
			}
		}
		states = append(states, state)
	}
	for store, seen := range expected {
		if !seen {
			return nil, fmt.Errorf("payment reconciliation health omitted store %s", store)
		}
	}
	sort.Slice(states, func(i, j int) bool { return states[i].store < states[j].store })
	return states, nil
}

func paymentReconciliationHealthFindings(states []paymentReconciliationStoreState) []finding {
	if len(states) == 0 {
		return nil
	}
	findings := []finding{}
	// The parser established one shared tuple before any row supplies it.
	first := states[0]
	if first.heartbeatAge < 0 || first.heartbeatAge > int64(paymentReconciliationHeartbeatMaximumAge/time.Second) {
		findings = append(findings, finding{
			probeId: "pg/payment-reconciliation", tier: tierPage, class: "payment-reconciliation-stale", target: "payment-reconciliation", sustain: 1,
			symptom:   "The hourly payment-reconciliation safety net has no current heartbeat",
			mechanism: "The recurring task is absent, parked, blocked, or failing before it appends its run heartbeat. Lost store notifications can therefore leave paid accounts uncredited or revoked accounts active with no bounded repair path.",
			baseline:  "A non-dry-run reconciliation heartbeat is at most 150 minutes old.",
			observed:  fmt.Sprintf("heartbeat_age_seconds=%d task_count=%d task_error_count=%d task_claimed_count=%d", first.heartbeatAge, first.taskCount, first.taskErrorCount, first.taskClaimedCount),
			evidence:  "Only aggregate ages and task counts are selected; run IDs, network IDs, transaction IDs, evidence, details, and credential values never leave PostgreSQL.",
			action:    "Inspect the singleton PaymentReconcile task state and the last taskworker execution before rescheduling anything. Restore the recurring chain or unblock its dependency; preserve normal idempotency and do not manually credit an account from this aggregate signal.",
			verify:    "A natural PaymentReconcile run completes, appends one heartbeat, retains exactly one recurring task, and the heartbeat remains inside 150 minutes through two cadences.",
			playbook:  "SIGNALS.md §2.21",
		})
	}
	if first.taskCount != 1 || first.taskErrorCount != 0 {
		findings = append(findings, finding{
			probeId: "pg/payment-reconciliation", tier: tierWarn, class: "payment-reconciliation-task", target: "PaymentReconcile", sustain: 2,
			symptom:   "The payment-reconciliation recurring task is missing, duplicated, or carrying an error",
			mechanism: "The safety net is a RunOnce singleton whose Post step schedules its successor. Zero rows loses the chain, multiple rows violate singleton ownership, and a retained reschedule error means the next run is delayed by backoff even when service liveness is green.",
			baseline:  "Exactly one PaymentReconcile row exists and it has no reschedule error; claim state may be either zero or one while a run is active.",
			observed:  fmt.Sprintf("task_count=%d task_error_count=%d task_claimed_count=%d", first.taskCount, first.taskErrorCount, first.taskClaimedCount),
			evidence:  "The query reads only function-scoped aggregate counts from pending_task; task IDs, arguments, client identity, and error text are excluded.",
			action:    "Correlate the last finished PaymentReconcile result and taskworker logs. Repair the code/config/dependency error first; seed the singleton only if the chain is genuinely absent, and never create a second run_once owner.",
			verify:    "Exactly one clean recurring row remains, a natural run reaches finished_task, its Post schedules one successor, and the heartbeat advances.",
			playbook:  "SIGNALS.md §2.21",
		})
	}
	for _, state := range states {
		if state.skipped > 0 {
			skippedFinding := finding{
				probeId: "pg/payment-reconciliation", tier: tierPage, class: "payment-reconciliation-store-skipped", target: state.store, sustain: 1,
				symptom:   fmt.Sprintf("Payment reconciliation skipped %s because its credentials were unavailable", state.store),
				mechanism: "The global task still writes a healthy heartbeat after skipping one store, so task liveness alone masks the loss of that store's missed-notification safety net.",
				baseline:  "Zero skipped_store events for every expected store in the last three hours.",
				observed:  fmt.Sprintf("store=%s skipped_store_events_3h=%d watermark_age_seconds=%d", state.store, state.skipped, state.watermarkAge),
				evidence:  "The aggregate preserves only store, event count, and watermark age; no credential value, account, or provider object identifier is selected.",
				action:    "Run the credentials signal, provision or repair the named store credential through Vault, deploy that Vault generation, and allow the ordinary reconciliation overlap to recover missed work. Do not paste tokens into logs or manually fabricate renewal rows.",
				verify:    "The next two hourly runs contain no skipped_store event for this store, its watermark advances, and any resulting repair is audited exactly once.",
				playbook:  "SIGNALS.md §2.21 and §8.7",
			}
			if state.store == "x402" {
				skippedFinding.symptom = "The local x402 reconciliation leg unexpectedly recorded a skipped-store event"
				skippedFinding.mechanism = "The default x402 leg is always enabled and needs no external store credentials. A skipped-store audit is incompatible with that default source contract; the aggregate cannot identify the writer or configuration."
				skippedFinding.action = "Compare the executing Taskworker artifact and explicit store selection with the audit writer. Restore the local settled_not_granted retry path; do not provision external x402 store credentials or force its watermark."
			}
			findings = append(findings, skippedFinding)
		}
		if state.errors > 0 {
			tier := tierWarn
			if state.errors >= 2 {
				tier = tierPage
			}
			storeErrorFinding := finding{
				probeId: "pg/payment-reconciliation", tier: tier, class: "payment-reconciliation-store-error", target: state.store, sustain: 1,
				symptom:   fmt.Sprintf("Payment reconciliation recorded %d %s store error(s) in three hours", state.errors, state.store),
				mechanism: "The store recorded failures while listing, validating, applying, or persisting authoritative state. Provider listing may already have succeeded before a per-invoice credit or audit-write failure. The aggregate does not identify the failed stage. The run continues to other stores and still emits a heartbeat, but this store's watermark cannot safely advance.",
				baseline:  "Zero non-dry-run reconciliation error events for every store.",
				observed:  fmt.Sprintf("store=%s error_events_3h=%d watermark_age_seconds=%d", state.store, state.errors, state.watermarkAge),
				evidence:  "Only store-level counts and ages are selected. Provider responses, stored error details, credentials, accounts, and transaction identifiers are excluded.",
				action:    "Inspect the bounded taskworker error for this store, then distinguish authentication, provider availability, schema validation, and local persistence. Fix the cause without advancing the watermark or bypassing idempotency.",
				verify:    "A complete error-free run advances this store's watermark and no new error event appears through two hourly runs.",
				playbook:  "SIGNALS.md §2.21",
			}
			if state.store == "stripe" {
				storeErrorFinding.action += " For credit-leg failures, compare bounded reason counts with the executing Taskworker source. Verify both destination_deleted and destination_unresolved terminal classifications and mandatory audit persistence; deploy the correction if missing. Absent credit_unfulfillable events alone do not prove either capability or a clean payment cohort. Keep malformed or incomplete provider data, transport failures, and audit-write failures as errors. A per-invoice credit failure stays an error only through its bounded retry (about a day of hourly runs), after which it is recorded once as credit_unfulfillable with reason credit_error and stops pinning the watermark."
				// the gift leg's orders (controller/payment_reconcile_gift.go)
				storeErrorFinding.action += " Error rows with leg gift_checkout are one card gift order's own failure, with its reason and gift order in the restricted audit trail: they alert here but never hold the stripe watermark, so a fresh watermark beside them does not mean the order was checked."
			}
			if state.store == "x402" {
				storeErrorFinding.mechanism = "The always-enabled local x402 leg retries settled_not_granted grants without external store credentials. Recorded local validation, grant or persistence failures can hold its watermark while other stores and the global heartbeat remain current; this aggregate does not identify the failed stage."
				storeErrorFinding.action = "Inspect bounded local settled_not_granted validation, idempotent grant and audit/persistence diagnostics against the executing Taskworker artifact. Repair the established cause without advancing the watermark, inventing external credentials or manually granting from this aggregate."
			}
			findings = append(findings, storeErrorFinding)
		}
		if state.watermarkAge < 0 || state.watermarkAge > int64(paymentReconciliationWatermarkWarnAge/time.Second) {
			tier := tierWarn
			if state.watermarkAge < 0 || state.watermarkAge > int64(paymentReconciliationWatermarkPageAge/time.Second) {
				tier = tierPage
			}
			watermarkFinding := finding{
				probeId: "pg/payment-reconciliation", tier: tier, class: "payment-reconciliation-watermark-stale", target: state.store, sustain: 1,
				symptom:   fmt.Sprintf("The %s payment-reconciliation watermark is missing or stale", state.store),
				mechanism: "A watermark advances only after that store completes within its API budget without error. A stale value means no successful complete pass was recorded; provider listing may already have succeeded before a per-invoice credit, validation, or persistence failure. It does not identify the failed stage, and the global heartbeat may remain current.",
				baseline:  "Every expected store watermark is at most three hours old; six hours is page severity.",
				observed:  fmt.Sprintf("store=%s watermark_age_seconds=%d latest_store_event_age_seconds=%d", state.store, state.watermarkAge, state.latestEventAge),
				evidence:  "Only store-level timestamps reduced to ages are selected; no provider cursor, evidence, account, transaction, or credential value is returned.",
				action:    "Use same-window skipped/error events and taskworker diagnostics to find the failing store stage. Restore credentials or adapter correctness and retain the overlap lookback; never force the watermark forward.",
				verify:    "The store completes naturally, advances its watermark, and remains within three hours with zero skip/error events through two hourly runs.",
				playbook:  "SIGNALS.md §2.21",
			}
			if state.store == "stripe" {
				watermarkFinding.action += " For credit-leg failures, compare bounded reason counts with the executing Taskworker source. Verify both destination_deleted and destination_unresolved terminal classifications and mandatory audit persistence; converge the corrected Taskworker artifact if absent. A healthy heartbeat, fresh sibling stores, or no credit_unfulfillable events does not prove Stripe completion."
			}
			if state.store == "x402" {
				watermarkFinding.mechanism = "The always-enabled local x402 leg advances its watermark after a complete error-free pass, including a pass with no unresolved settled_not_granted events. A missing or stale watermark leaves completion unproved even when the global heartbeat and four sibling stores are fresh. It does not prove an external provider outage or financial loss."
				watermarkFinding.action = "Compare same-window local error/skip audits and the executing Taskworker artifact. Restore the local retry and persistence boundary; x402 requires no external store credentials. Retain idempotency and never force the watermark forward."
			}
			findings = append(findings, watermarkFinding)
		}
	}
	return findings
}

func paymentReconciliationRepairFindings(rows []pgRow) ([]finding, error) {
	allowedActions := map[string]bool{"credited": true, "ended": true, "entitlement_repaired": true}
	findings := make([]finding, 0, len(rows))
	seen := map[string]bool{}
	for _, row := range rows {
		if len(row) != 4 {
			return nil, fmt.Errorf("payment reconciliation repairs returned %d columns, want 4", len(row))
		}
		store, action := strings.TrimSpace(row.str(0)), strings.TrimSpace(row.str(1))
		if !slices.Contains(paymentReconciliationStores, store) || !allowedActions[action] {
			return nil, fmt.Errorf("payment reconciliation repairs returned an unknown group")
		}
		frame := store + "/" + action
		if seen[frame] {
			return nil, fmt.Errorf("payment reconciliation repairs repeated a group")
		}
		seen[frame] = true
		count, err := parseStrictInt64(row.str(2))
		if err != nil || count <= 0 {
			return nil, fmt.Errorf("payment reconciliation repairs returned an invalid count")
		}
		age, err := parseStrictInt64(row.str(3))
		if err != nil || age < 0 {
			return nil, fmt.Errorf("payment reconciliation repairs returned an invalid age")
		}
		repair := finding{
			probeId: "pg/payment-reconciliation", tier: tierWarn, class: "payment-reconciliation-repair", target: store, frame: "action=" + action, sustain: 1,
			symptom:   fmt.Sprintf("The payment reconciler repaired %d missed %s %s event(s) in 24 hours", count, store, action),
			mechanism: "The hourly safety net found authoritative store state that the ordinary notification/task path had not applied. The repair protects the account, but its existence is evidence of a lost, rejected, or incorrectly handled payment lifecycle event or missing Pro metadata.",
			baseline:  "Zero reconciler-originated credited, ended, or entitlement-metadata repairs; ordinary provider notifications apply each lifecycle event and its Pro metadata idempotently before reconciliation is needed.",
			observed:  fmt.Sprintf("store=%s action=%s repairs_24h=%d latest_age_seconds=%d", store, action, count, age),
			evidence:  "The query joins only run IDs that emitted a reconciliation heartbeat, then returns aggregate store/action counts and age. Run IDs, accounts, provider evidence, details, and credentials are excluded.",
			action:    "Validate the repaired account state, then trace the provider notification, verification, idempotency ledger, task, and database path for the same bounded time window. Keep the safety-net repair and fix the earlier missing stage rather than replaying provider events manually.",
			verify:    "The repaired entitlement matches authoritative store state exactly once, later notifications apply normally, and no new repair for this store/action appears through two complete reconciliation windows.",
			playbook:  "SIGNALS.md §2.21",
		}
		if store == "x402" && action == "credited" {
			repair.mechanism = "The local x402 safety net retried a retained settled_not_granted event and recorded a successful idempotent grant. This is local post-settlement recovery, not proof of a missing external store notification. Audit recording is best effort, so absent repair rows do not prove an empty recovery cohort."
			repair.action = "Validate the grant against the restricted settled_not_granted audit and idempotency state, then trace the original local grant failure. Preserve the successful repair; do not replay settlement, retarget a payment or manually grant from this aggregate."
			repair.verify = "The settled transaction grants its original entitlement exactly once and no new local grant error or repeated credited repair appears through two complete reconciliation windows. Audit aging alone does not prove financial disposition."
		}
		if store == "stripe" && action == "credited" {
			// two writers: the invoice listing and the gift leg
			// (controller/payment_reconcile_gift.go)
			repair.symptom = fmt.Sprintf("The payment reconciler applied %d Stripe payment(s) the webhook missed in 24 hours", count)
			repair.mechanism = "The hourly safety net found a Stripe payment the ordinary webhook had not applied and applied it through the webhook's own idempotent path: a paid subscription invoice whose invoice.paid credit never landed (the stripe_invoice ledger), or a card gift order still pending whose Checkout session Stripe reports paid, a missed checkout.session.completed or checkout.session.async_payment_succeeded (audit details leg gift_checkout; the order, its codes, its delivery and its sales notice are made once). The repair protects the customer, but its existence is evidence of a lost, rejected or failed webhook delivery, or of a disabled endpoint."
			repair.action = "Validate the repaired state from the restricted audit trail (the invoice's credit, or the gift order paid with its codes and its cards scheduled), then check the Stripe webhook endpoint's deliveries for the same window: failed or disabled deliveries, a rotated signing secret, non-2xx answers in the api log. Keep the safety-net repair and fix the delivery path rather than replaying Stripe events manually."
			repair.verify = "Each repaired invoice or gift order was applied exactly once, later webhooks apply normally, and no new stripe/credited repair appears through two complete reconciliation windows."
		}
		if store == "stripe" && action == "ended" {
			repair.symptom = fmt.Sprintf("The payment reconciler first applied %d terminal Stripe subscription state(s) in 24 hours", count)
			repair.mechanism = "Stripe reported an existing local subscription as already terminal, and the hourly reconciliation safety net ended its remaining local renewal and matching Pro window. The current Stripe webhook has no real-time subscription-lifecycle consumer, so reconciliation is the first implemented application path; this aggregate does not prove a lost delivery from an implemented handler."
			repair.baseline = "Zero terminal Stripe subscription states first applied by reconciliation; the local renewal and its matching Pro entitlement agree with authoritative provider state."
			repair.action = "Confirm the authoritative terminal subscription state and the corresponding local end, then inspect the exact deployed artifact before changing anything. Treat the absent real-time Stripe subscription-lifecycle consumer as the source gap; do not search for a lifecycle idempotency ledger that does not exist or replay an aggregate event manually."
			repair.verify = "Stripe still reports the subscription as terminal, the local renewal and matching Pro entitlement are ended, and no new stripe/ended repair appears through two complete reconciliation windows."
		}
		findings = append(findings, repair)
	}
	return findings, nil
}

// Preserve independent valid and invalid terminal incidents from one validated aggregate.
// Only the valid observation count is separable in a mixed cohort; evidence/run counts
// and latest age remain cohort-wide and do not identify distinct valid payments.
func paymentReconciliationUnfulfillableFindings(rows []pgRow) ([]finding, error) {
	terminal, err := paymentReconciliationUnfulfillableFinding(rows)
	if err != nil || terminal == nil {
		return nil, err
	}
	findings := []finding{*terminal}
	if terminal.class != "payment-reconciliation-credit-unfulfillable-invalid" {
		return findings, nil
	}
	distinctEvidence, _ := parseStrictInt64(rows[0].str(0))
	observations, _ := parseStrictInt64(rows[0].str(1))
	distinctRuns, _ := parseStrictInt64(rows[0].str(2))
	invalid, _ := parseStrictInt64(rows[0].str(3))
	latestAge, _ := parseStrictInt64(rows[0].str(4))
	validObservations := observations - invalid
	if validObservations == 0 {
		return findings, nil
	}
	if distinctEvidence == 0 || distinctRuns == 0 {
		return nil, fmt.Errorf("payment reconciliation unfulfillable returned a contradictory mixed aggregate")
	}
	valid := paymentReconciliationCreditFinding(distinctEvidence, observations, distinctRuns, latestAge)
	valid.symptom = "Stripe reconciliation recorded valid credit-unfulfillable observations alongside invalid terminal records"
	valid.observed = fmt.Sprintf("store=stripe action=credit_unfulfillable valid_observations_24h=%d invalid_observations_24h=%d cohort_distinct_evidence_24h=%d cohort_observations_24h=%d cohort_distinct_runs_24h=%d cohort_latest_age_seconds=%d", validObservations, invalid, distinctEvidence, observations, distinctRuns, latestAge)
	valid.evidence = "The SQL invalid predicate partitions the cohort: observations minus invalid observations counts valid credit-leg terminal records. Distinct evidence, run counts, and latest age cover the entire mixed cohort, not the valid subset. Exact valid payment cardinality, identities, and ages remain in the restricted audit store."
	return append(findings, *valid), nil
}

// Validate the complete aggregate before selecting its primary terminal finding.
func paymentReconciliationUnfulfillableFinding(rows []pgRow) (*finding, error) {
	if len(rows) != 1 || len(rows[0]) != 5 {
		return nil, fmt.Errorf("payment reconciliation unfulfillable returned %d rows with an invalid shape", len(rows))
	}
	values := make([]int64, 0, 5)
	for column := 0; column < 5; column++ {
		value, err := parseStrictInt64(rows[0].str(column))
		if err != nil {
			return nil, fmt.Errorf("payment reconciliation unfulfillable column %d: %w", column, err)
		}
		values = append(values, value)
	}
	distinctEvidence, observations, distinctRuns, invalid, latestAge := values[0], values[1], values[2], values[3], values[4]
	if distinctEvidence < 0 || observations < 0 || distinctRuns < 0 || invalid < 0 {
		return nil, fmt.Errorf("payment reconciliation unfulfillable returned a negative count")
	}
	if observations == 0 {
		if distinctEvidence != 0 || distinctRuns != 0 || invalid != 0 || latestAge != -1 {
			return nil, fmt.Errorf("payment reconciliation unfulfillable returned a contradictory empty aggregate")
		}
		return nil, nil
	}
	if invalid != 0 && distinctEvidence <= observations && distinctRuns <= observations && invalid <= observations && latestAge >= 0 {
		return &finding{
			probeId: "pg/payment-reconciliation", tier: tierPage, class: "payment-reconciliation-credit-unfulfillable-invalid", target: "stripe", frame: "action=credit_unfulfillable", sustain: 1,
			symptom:   fmt.Sprintf("Stripe reconciliation recorded %d credit-unfulfillable event(s) with an invalid terminal disposition", invalid),
			mechanism: "A reconciliation credit_unfulfillable event requires nonblank provider evidence plus a destination_deleted or destination_unresolved credit-leg disposition, or a credit_error credit-leg disposition, which the reconciler writes once for an invoice whose credit failed through its bounded retry. The separate webhook writer uses destination_unresolved with leg=webhook and nonblank evidence; that valid tuple remains a payment-credit-unfulfillable WARN under §2.22. Other tuples can reflect incompatible audit data or a writer-contract regression; they do not establish an authorized payment disposition.",
			baseline:  "Zero invalid non-dry-run credit_unfulfillable events; terminal records have provider evidence and an audited deleted or unresolved destination reason, or the credit_error reason of a spent credit retry.",
			observed:  fmt.Sprintf("store=stripe action=credit_unfulfillable invalid_observations_24h=%d distinct_evidence_24h=%d observations_24h=%d distinct_runs_24h=%d latest_age_seconds=%d", invalid, distinctEvidence, observations, distinctRuns, latestAge),
			evidence:  "Only aggregate validation counts and latest age are selected. Event details, provider evidence, run IDs, network IDs, accounts, and credentials remain in the restricted audit store.",
			action:    "Use the restricted audit trail to classify each invalid event as a historical schema/version mismatch or a current writer regression. Repair the writer or record an explicit authorized finance disposition; do not infer destination_deleted, retarget a payment, consume its evidence, or force the Stripe watermark.",
			verify:    "New API webhook and Taskworker records satisfy their respective audit contracts, the invalid aggregate remains zero through two natural hourly runs, and each affected payment has an explicit authorized restricted-audit disposition. A valid unresolved-webhook WARN still requires separate payment disposition; aging out does not prove resolution.",
			playbook:  "SIGNALS.md §2.21",
		}, nil
	}
	if distinctEvidence == 0 || distinctEvidence > observations || distinctRuns == 0 || distinctRuns > observations || invalid > observations || latestAge < 0 {
		return nil, fmt.Errorf("payment reconciliation unfulfillable returned an invalid nonempty aggregate")
	}
	return paymentReconciliationCreditFinding(distinctEvidence, observations, distinctRuns, latestAge), nil
}

// Build the valid terminal incident with its stable identity and finance safeguards.
func paymentReconciliationCreditFinding(distinctEvidence, observations, distinctRuns, latestAge int64) *finding {
	return &finding{
		probeId: "pg/payment-reconciliation", tier: tierPage, class: "payment-reconciliation-credit-unfulfillable", target: "stripe", frame: "action=credit_unfulfillable", sustain: 1,
		symptom:   fmt.Sprintf("Stripe reconciliation found %d paid invoice destination(s) that can no longer be credited", distinctEvidence),
		mechanism: "Stripe listed a paid subscription invoice whose destination was deleted before the ledger-gated credit, or whose complete metadata and checkout-reference resolution found no destination, or whose credit failed on every pass of its bounded retry (credit_error, about a day of hourly runs: a malformed network id, conflicting checkout references, or another failure that did not clear). The customer-email fallback is removed; an unresolved destination does not prove account deletion. The controller refused the Stripe ledger, renewal, and balance writes; this terminal business exception is not a provider-listing failure and does not pin the store watermark. Missing or malformed authority data, incomplete pages, conflicting destination references, and provider or database failures remain errors that pin the watermark, until the invoice's bounded credit retry is spent (about a day of hourly runs) and the reconciler records it once as credit_error.",
		baseline:  "Zero non-dry-run credit_unfulfillable events. Every paid invoice either credits its original live destination exactly once or receives an explicit authorized finance/operations disposition.",
		observed:  fmt.Sprintf("store=stripe action=credit_unfulfillable distinct_evidence_24h=%d observations_24h=%d distinct_runs_24h=%d latest_age_seconds=%d", distinctEvidence, observations, distinctRuns, latestAge),
		evidence:  "The aggregate validates destination_deleted, destination_unresolved or credit_error reasons and returns only distinct-evidence, observation, and run counts plus latest age. Provider evidence, run IDs, network IDs, accounts, details, and credentials remain in the restricted audit store.",
		action:    "Have authorized finance and operations staff disposition each exact provider payment from the restricted audit trail and its destination_deleted or destination_unresolved reason, or for credit_error the last credit error the record carries; once the cause is fixed, resend the invoice.paid event from Stripe so the ordinary ledger-gated credit runs. Do not recreate or retarget the deleted network, guess an unresolved recipient, credit another owner, insert a stripe_invoice row, consume the payment evidence, or force the Stripe watermark.",
		verify:    "The provider payment has an explicit authorized disposition and no compensating credit was assigned to another network. A later watermark advance, repeated overlap audit, or alert aging out is not disposition proof.",
		playbook:  "SIGNALS.md §2.21",
	}
}

func parseStrictInt64(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, fmt.Errorf("empty integer")
	}
	var parsed int64
	if _, err := fmt.Sscan(value, &parsed); err != nil {
		return 0, fmt.Errorf("invalid integer")
	}
	if fmt.Sprintf("%d", parsed) != value {
		return 0, fmt.Errorf("invalid integer")
	}
	return parsed, nil
}
