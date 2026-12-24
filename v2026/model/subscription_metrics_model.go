package model

// Privacy-safe aggregate inputs for the internal subscriptions dashboard.
//
// The dashboard deliberately starts from durable payment/entitlement ledgers
// instead of request counters. Store and window are closed label sets; no
// network, user, client, purchase, invoice, or transaction identifier leaves
// PostgreSQL.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
)

const (
	SubscriptionMetricsStoreDeduplicated = "deduplicated"

	SubscriptionMetricsWindow24Hours = "24h"
	SubscriptionMetricsWindow7Days   = "7d"
	SubscriptionMetricsWindow30Days  = "30d"
	SubscriptionMetricsWindowAll     = "all"

	SubscriptionMetricsDataPackBalanceCode  = "balance_code"
	SubscriptionMetricsDataPackDirect       = "direct_balance"
	SubscriptionMetricsDataPackDeduplicated = "deduplicated"

	// a trial whose product names no plan
	SubscriptionMetricsPlanUnknown = "unknown"
)

var subscriptionMetricsPlans = []string{
	PlanYearly,
	PlanMonthly,
	SubscriptionMetricsPlanUnknown,
}

func SubscriptionMetricsPlans() []string {
	return append([]string(nil), subscriptionMetricsPlans...)
}

type SubscriptionMetricsStorePlan struct {
	Store string
	Plan  string
}

// subscriptionMetricsStores is the closed store label set: every
// subscription market (SubscriptionMarkets). The queries' market and store
// lists are made from it, so a series is never published for a market the
// queries leave out. A market with no reconciliation leg (gamma) has no
// watermark, so the dashboard's reconciliation panels show it as no data.
var subscriptionMetricsStores = SubscriptionMarkets

// subscriptionMetricsStoresSql is subscriptionMetricsStores as the SQL string
// literals of an IN list: 'apple', 'google', ...
var subscriptionMetricsStoresSql = subscriptionMetricsSqlList(subscriptionMetricsStores)

// subscriptionMetricsSqlList renders source-owned market names, never input, as
// SQL string literals. A name that is not plain lowercase letters, digits and
// underscores panics at package init instead of reaching SQL.
func subscriptionMetricsSqlList(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" || strings.Trim(value, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
			panic(fmt.Sprintf("subscription metrics: market %q is not a plain name", value))
		}
		quoted = append(quoted, "'"+value+"'")
	}
	return strings.Join(quoted, ", ")
}

var subscriptionMetricsWindows = []string{
	SubscriptionMetricsWindow24Hours,
	SubscriptionMetricsWindow7Days,
	SubscriptionMetricsWindow30Days,
}

// The payment lifecycle actions of the reconciliation events, by tracked store.
var subscriptionMetricsReconciliationActions = []string{
	PaymentReconcileActionCredited,
	PaymentReconcileActionEnded,
	PaymentReconcileActionEntitlementRepaired,
	PaymentReconcileActionRefunded,
	PaymentReconcileActionDisputed,
	PaymentReconcileActionRevoked,
}

// The alarm actions of the reconciliation events, by alarm store: a paid
// store object no live network could be credited for (counted once per
// object still uncredited), and an error (counted per row).
var subscriptionMetricsReconciliationAlarmActions = []string{
	PaymentReconcileActionCreditUnfulfillable,
	PaymentReconcileActionError,
}

// The closed store label set of the alarm actions and of the error runs: the
// tracked stores, plus x402 (a reconcile leg of its own) and gift (card gift
// orders), which record paid sales they could not fulfil and errors in the
// same event stream.
var subscriptionMetricsReconciliationAlarmStores = slices.Concat(
	subscriptionMetricsStores,
	[]string{SubscriptionMarketX402, SubscriptionMarketGift},
)

func SubscriptionMetricsStores() []string {
	return append([]string(nil), subscriptionMetricsStores...)
}

func SubscriptionMetricsWindows() []string {
	return append([]string(nil), subscriptionMetricsWindows...)
}

func SubscriptionMetricsReconciliationActions() []string {
	return append([]string(nil), subscriptionMetricsReconciliationActions...)
}

func SubscriptionMetricsReconciliationAlarmActions() []string {
	return append([]string(nil), subscriptionMetricsReconciliationAlarmActions...)
}

func SubscriptionMetricsReconciliationAlarmStores() []string {
	return append([]string(nil), subscriptionMetricsReconciliationAlarmStores...)
}

type SubscriptionMetricsStoreWindow struct {
	Store  string
	Window string
}

type SubscriptionMetricsStoreActionWindow struct {
	Store  string
	Action string
	Window string
}

type SubscriptionMetricsDataPackWindow struct {
	Source string
	Window string
}

type SubscriptionMetricsStoreReasonWindow struct {
	Store  string
	Reason string
	Window string
}

// The closed store label set of the failed-renewal counts: the stores whose
// failed renewals the server records (stripe_invoice_payment_failure).
var subscriptionMetricsPaymentFailureStores = []string{SubscriptionMarketStripe}

// The closed reason label set of the resolved failed renewals.
var subscriptionMetricsPaymentFailureResolveReasons = []string{
	StripeInvoicePaymentFailureResolvePaid,
	StripeInvoicePaymentFailureResolveVoided,
	StripeInvoicePaymentFailureResolveUncollectible,
	StripeInvoicePaymentFailureResolveSubscriptionEnded,
}

func SubscriptionMetricsPaymentFailureStores() []string {
	return append([]string(nil), subscriptionMetricsPaymentFailureStores...)
}

func SubscriptionMetricsPaymentFailureResolveReasons() []string {
	return append([]string(nil), subscriptionMetricsPaymentFailureResolveReasons...)
}

type SubscriptionMetricsSnapshot struct {
	ActiveAccounts map[string]int64
	// networks whose current window has outlived its paid period (past due),
	// by store and deduplicated; they count in ActiveAccounts too
	InGraceAccounts map[string]int64
	// networks inside a free trial now, by store and plan; they count in
	// ActiveAccounts too
	TrialsActive map[SubscriptionMetricsStorePlan]int64
	// failed renewals still failing now, by store
	PaymentFailuresOpen map[string]int64
	// failed renewals resolved inside the rolling window, by store and reason
	PaymentFailuresResolved  map[SubscriptionMetricsStoreReasonWindow]int64
	NewPaidAccounts          map[SubscriptionMetricsStoreWindow]int64
	EngagedAccounts          map[SubscriptionMetricsStoreWindow]int64
	ChurnedAccounts          map[SubscriptionMetricsStoreWindow]int64
	ReconciliationEvents     map[SubscriptionMetricsStoreActionWindow]int64
	ReconciliationHeartbeat  *time.Time
	ReconciliationWatermarks map[string]time.Time
	DataPackFulfillments     map[SubscriptionMetricsDataPackWindow]int64
	DataPackBytes            map[SubscriptionMetricsDataPackWindow]int64
	// the distinct runs that recorded an error, by alarm store and window;
	// the error rows are in ReconciliationEvents
	// (subscriptionMetricsReconciliationQuery)
	ReconciliationErrorRuns map[SubscriptionMetricsStoreWindow]int64
	// payments received at least the minimum age ago that no credit
	// consumed, by rail (SubscriptionMetricsUncreditedRails), and the age of
	// the oldest, in seconds, for each rail that has one
	UncreditedPayments         map[string]int64
	UncreditedOldestAgeSeconds map[string]int64
	// expected dollars in, net USD (subscription_metrics_revenue_model.go):
	// the yearly net of the subscriptions that started inside the rolling
	// window, by store and deduplicated
	NewForecastRevenueUsd map[SubscriptionMetricsStoreWindow]float64
	// the net collected from renewals inside the rolling window, by store and
	// all stores
	RecurringRevenueUsd map[SubscriptionMetricsStoreWindow]float64
	// the trials running now at their expected conversion, by store and
	// deduplicated; the trial part of the 30-day forecast
	TrialExpectedRevenueUsd map[string]float64
	// the trials running now that the expected revenue values, by store and
	// deduplicated: TrialsActive less the Stripe trials only the reconcile
	// credited before the card check
	TrialsConvertible map[string]int64
	// the conversion rate each store's trials are valued at, and the pooled
	// rate (all)
	TrialConversionRates map[string]float64
	// the trials whose free period ended in the conversion rate's trailing
	// period, by store (and all) and outcome
	TrialConversionTrials map[SubscriptionMetricsStoreOutcome]int64
	// whether the revenue step read the revenue fields above. It is its own
	// step (loadSubscriptionMetricsRevenue): when it fails, the fields stay
	// empty and the rest of the snapshot is whole
	RevenueLoaded bool
	// App Store Family Sharing grants (apple_family_grant_model.go), apart
	// from every sale, subscriber and revenue series above: the networks
	// holding one now, and the grants that started inside each rolling window
	// (one per family member's transaction: its first period and each renewal
	// of the organizer's subscription)
	FamilyGrantAccounts int64
	FamilyGrantsStarted map[string]int64
	// the latest day of the daily free grant that every network got
	// (free_grant_day_model.go), nil before the first
	FreeGrantDay *FreeGrantDay
}

// The subscriptions snapshot's tunables.
type SubscriptionMetricsSettings struct {
	// How long a received payment may wait for its credit before it counts
	// as uncredited. Zero counts every uncredited payment at once.
	UncreditedMinAge time.Duration
	// The USDC amount under which a recorded Solana payment is dust, not a
	// purchase, and is not counted as uncredited: address poisoning transfers
	// and wallet tests, under every quote the server makes (the reconcile's
	// receiver and amount legs pass over the same dust, and support does not
	// list it). Zero counts every recorded payment.
	UncreditedSolanaDustUsd float64
	// The Pro price tiers the revenue values a plan at, the first the default
	// (for a window with no tier or one pro.yml no longer names). Nil reads
	// pro.yml.
	PriceTiers []SubscriptionMetricsPriceTier
	// The fee each store keeps of a price, as its credit path takes it off
	// when it records net revenue. Nil uses
	// DefaultSubscriptionMetricsStoreFeeFractions.
	StoreFeeFractions map[string]float64
	// The trailing period the trial conversion rate reads trials from: those
	// whose free period ended inside it.
	TrialConversionPeriod time.Duration
	// How long a trial's outcome takes to settle: a trial that ended more
	// recently is left out of the rate, and a paid window that starts later
	// than this after its trial ended is not its conversion.
	TrialConversionSettle time.Duration
	// The fewest ended trials a store needs for its own conversion rate; a
	// store with fewer uses the pooled rate of every store's trials.
	TrialConversionMinTrials int64
	// When the payment-sheet card check deployed: a $0 Stripe invoice the
	// reconcile credited before it is an abandoned payment sheet and is left
	// out of the revenue, one credited after it is a real trial. Nil (not
	// deployed) leaves every reconcile credit of a $0 Stripe invoice out.
	// The default is SubscriptionMetricsStripeTrialCardGate.
	StripeTrialCardGateTime *time.Time
	// The revenue step's own time bound, inside the task's. When it runs out
	// the revenue is left out of the snapshot and the rest is published.
	// Non-positive bounds it only by the caller's context.
	RevenueTimeout time.Duration
}

// A new instance on every call.
func DefaultSubscriptionMetricsSettings() *SubscriptionMetricsSettings {
	return &SubscriptionMetricsSettings{
		// the webhook, the scanner and the reconcile's legs have had their
		// turn
		UncreditedMinAge: 30 * time.Minute,
		// as the reconcile's Solana legs (DustUsd): every quote is more
		UncreditedSolanaDustUsd: 0.5,
		// six two-week trial cohorts: enough trials per store for a steady
		// rate, recent enough to follow the funnel's changes
		TrialConversionPeriod: 90 * 24 * time.Hour,
		// a trial's first charge lands up to a day after its period (the day
		// Play adds, the day a Stripe trial's window runs past it) and a
		// failed one is retried for days
		TrialConversionSettle: 7 * 24 * time.Hour,
		// a rate from fewer trials moves too much with each one
		TrialConversionMinTrials: 30,
		StripeTrialCardGateTime:  subscriptionMetricsParseStripeTrialCardGate(SubscriptionMetricsStripeTrialCardGate),
		// well inside the task's 5 minutes, after the other queries' share
		RevenueTimeout: 2 * time.Minute,
	}
}

// The gamma rail of the uncredited payments: Pay with Gamma's charges.
const SubscriptionMetricsRailGamma = "gamma"

// The x402 rail of the uncredited payments: x402 settlements the purchase
// could not grant (settled_not_granted, settlement_pending).
const SubscriptionMetricsRailX402 = SubscriptionMarketX402

// The closed rail label set of the uncredited payments: every crypto asset
// (USDC on Solana is usdc_solana), gamma and x402.
var subscriptionMetricsUncreditedRails = append(
	append([]string{}, CryptoAssets...),
	SubscriptionMetricsRailGamma,
	SubscriptionMetricsRailX402,
)

// The rails of the uncredited payments, a new slice on every call.
func SubscriptionMetricsUncreditedRails() []string {
	return append([]string(nil), subscriptionMetricsUncreditedRails...)
}

// Per rail, the payments that reached us at least the minimum age ago ($2)
// and that no credit consumed, with the age of the oldest at $1:
//   - usdc_solana: a USDC payment into a Solana receiver that bought nothing
//     (solana_unfulfilled_payment: no intent matched it, or it was short of
//     its quote), recorded by the webhook, the reconcile or its receiver leg,
//     aged from its on-chain time. Dust ($3, UncreditedSolanaDustUsd) is not
//     a purchase and is not counted: on Main a dust transfer recorded months
//     earlier kept the uncredited payments alert firing with nothing anyone
//     could credit. A payment the owner returned by hand (the returned
//     reason, bringyourctl crypto return) is not counted either;
//   - each crypto rail coin: a receipt not credited (in the mempool, in a
//     block, or held for review), aged from when the scanner first saw it. A
//     receipt the owner returned (returned) is not held;
//   - gamma: a charge our spend took whose intent is neither credited nor
//     voided, aged from the spend;
//   - x402: a settle transaction whose grant failed (settled_not_granted) or
//     that the facilitator broadcast and could not confirm
//     (settlement_pending), that no resolving event of the reconciler's
//     (PaymentReconcileSettledNotGrantedResolvingActions,
//     PaymentReconcileSettlementPendingResolvingActions) resolves yet, aged
//     from its first unresolved record. A pending one may not have moved the
//     money: the reconciler grants it once the chain confirms it, resolves it
//     when the chain fails it, and records it for support
//     (credit_unfulfillable) once the chain has not shown it for its max age,
//     which moves it to the unfulfillable count.
//
// Only rails and counts leave PostgreSQL.
var subscriptionMetricsUncreditedQuery = `
/* subscription-metrics-uncredited */
WITH received AS (
    SELECT 'usdc_solana'::text AS rail,
           COALESCE(unfulfilled.transaction_time, unfulfilled.record_time) AS received_at
    FROM solana_unfulfilled_payment unfulfilled
    WHERE $3 <= unfulfilled.token_amount_usd
      AND unfulfilled.reason <> '` + SolanaUnfulfilledReasonReturned + `'
    UNION ALL
    SELECT receipt.asset::text, receipt.first_seen_at
    FROM crypto_payment_receipt receipt
    WHERE receipt.state IN ('seen', 'confirmed', 'review')
    UNION ALL
    SELECT 'gamma'::text, charge.resolved_at
    FROM gamma_charge charge
    INNER JOIN gamma_payment_intent intent ON intent.intent_id = charge.intent_id
    WHERE charge.state = 'spent'
      AND charge.resolved_at IS NOT NULL
      AND intent.credited_at IS NULL
      AND intent.voided_at IS NULL
    UNION ALL
    SELECT ` + subscriptionMetricsSqlList([]string{SubscriptionMetricsRailX402}) + `::text, min(event.event_time)
    FROM payment_reconciliation_event event
    WHERE event.store = ` + subscriptionMetricsSqlList([]string{SubscriptionMarketX402}) + `
      AND event.action IN (` + subscriptionMetricsSqlList([]string{PaymentReconcileActionSettledNotGranted, PaymentReconcileActionSettlementPending}) + `)
      AND event.evidence IS NOT NULL
      AND NOT event.dry_run
      AND NOT EXISTS (
          SELECT 1
          FROM payment_reconciliation_event resolved
          WHERE resolved.store = event.store
            AND resolved.evidence = event.evidence
            AND NOT resolved.dry_run
            AND (
                (event.action = ` + subscriptionMetricsSqlList([]string{PaymentReconcileActionSettledNotGranted}) + `
                 AND resolved.action IN (` + subscriptionMetricsSqlList(paymentReconcileSettledNotGrantedResolvingActions) + `))
                OR (event.action = ` + subscriptionMetricsSqlList([]string{PaymentReconcileActionSettlementPending}) + `
                    AND resolved.action IN (` + subscriptionMetricsSqlList(paymentReconcileSettlementPendingResolvingActions) + `))
            )
      )
    GROUP BY event.evidence
)
SELECT rail,
       count(*)::bigint,
       greatest(0, extract(epoch FROM $1::timestamp - min(received_at)))::bigint
FROM received
WHERE received_at <= $2
  AND rail IN (` + subscriptionMetricsSqlList(subscriptionMetricsUncreditedRails) + `)
GROUP BY rail
ORDER BY rail
`

// subscriptionMetricsPaidEndSql is the end of the period a supporter renewal
// row (alias) paid for, without its grace, as the Pro cycles read it
// (proPaidPeriods): the paid end its credit recorded, or sooner when an end
// path cut the row; the start of an App Store or Play billing grace hold, which
// pays for no period (no revenue, no paid end); and on a row written before
// paid_end_time, its end less the grace it was credited with
// (legacyRenewalGrace): a day in the stores, the 30-day manual-payment grace
// elsewhere when taking it off leaves a plan's length.
func subscriptionMetricsPaidEndSql(alias string) string {
	planLengths := []string{}
	for _, span := range legacyPlanDurationSpans {
		planLengths = append(planLengths, fmt.Sprintf(
			"%[1]s.end_time - %[1]s.start_time - interval '%[2]d seconds' BETWEEN interval '%[3]d seconds' AND interval '%[4]d seconds'",
			alias,
			int64(legacyRenewalManualPaymentGrace/time.Second),
			int64(span[0]/time.Second),
			int64(span[1]/time.Second),
		))
	}
	storeMarkets := subscriptionMetricsSqlList([]string{SubscriptionMarketApple, SubscriptionMarketGoogle})
	return fmt.Sprintf(
		`CASE
            WHEN %[1]s.paid_end_time IS NOT NULL THEN LEAST(%[1]s.paid_end_time, %[1]s.end_time)
            WHEN %[1]s.market IN (%[2]s) AND %[1]s.net_revenue_nano_cents = 0 THEN %[1]s.start_time
            WHEN %[1]s.market IN (%[3]s) THEN %[1]s.end_time - interval '%[4]d seconds'
            WHEN %[5]s THEN %[1]s.end_time - interval '%[6]d seconds'
            ELSE %[1]s.end_time - interval '%[4]d seconds'
        END`,
		alias,
		storeMarkets,
		subscriptionMetricsSqlList([]string{SubscriptionMarketApple, SubscriptionMarketGoogle, SubscriptionMarketManual}),
		int64(legacyRenewalStoreGrace/time.Second),
		strings.Join(planLengths, " OR "),
		int64(legacyRenewalManualPaymentGrace/time.Second),
	)
}

// subscriptionMetricsAccountQuery defines the account semantics in one
// snapshot:
//   - active: distinct networks with an in-window supporter renewal;
//   - in grace (past due): active networks none of whose in-window renewals
//     still covers now with the period it paid for
//     (subscriptionMetricsPaidEndSql): a grace after a failed or cancelled
//     renewal, a store's billing grace hold, or the day after a free trial;
//   - new paid: the first supporter window per network/store, plus the first
//     such window across all tracked stores for the deduplicated total;
//   - engagement: an active paid network with an active top-level client whose
//     auth_time is inside the rolling window; and
//   - observed churn: the latest tracked supporter window ended inside the
//     rolling window and no later window remains in that store/any store.
//
// The per-store active/in-grace/engagement/churn series count a network once
// per store. The deduplicated series count a network once across the tracked
// stores: in grace there means no store's window covers now with a paid period.
// `network_client_network_id_top_level` makes each active-subscriber
// engagement EXISTS probe index-backed; starting from the much smaller active
// paid cohort avoids scanning the fleet-wide 30-day auth band.
//
// An App Store sandbox purchase (TestFlight, App Review) is credited so the
// tester keeps Pro, with no revenue (controller
// appleCreditSubscriptionTransactionInTx): it is not a subscription and is
// left out. An App Store grace period's hold records no revenue either, but
// beside the paid transaction it holds, whose id it carries, so it stays.
//
// The tracked stores are subscriptionMetricsStores.
var subscriptionMetricsAccountQuery = `
/* subscription-metrics-accounts */
WITH tracked_renewal AS MATERIALIZED (
    SELECT renewal.network_id, renewal.market, renewal.start_time, renewal.end_time,
           renewal.paid_end_time, renewal.net_revenue_nano_cents
    FROM subscription_renewal renewal
    WHERE renewal.subscription_type = 'supporter'
      AND renewal.market IN (` + subscriptionMetricsStoresSql + `)
      AND NOT (
          renewal.market = 'apple'
          AND renewal.net_revenue_nano_cents = 0
          AND NOT EXISTS (
              SELECT 1
              FROM subscription_renewal paid
              WHERE paid.network_id = renewal.network_id
                AND paid.subscription_type = 'supporter'
                AND paid.market = 'apple'
                AND paid.transaction_id = renewal.transaction_id
                AND 0 < paid.net_revenue_nano_cents
          )
      )
), metric_window(window_name, since_time) AS (
    VALUES ('24h', $2::timestamp), ('7d', $3::timestamp), ('30d', $4::timestamp)
), active_by_store AS (
    SELECT DISTINCT network_id, market
    FROM tracked_renewal
    WHERE start_time <= $1 AND $1 < end_time
), active_deduplicated AS (
    SELECT DISTINCT network_id
    FROM active_by_store
), paid_now_by_store AS (
    SELECT tracked.network_id, tracked.market,
           bool_or($1 < ` + subscriptionMetricsPaidEndSql("tracked") + `) AS paid_now
    FROM tracked_renewal tracked
    WHERE tracked.start_time <= $1 AND $1 < tracked.end_time
    GROUP BY tracked.network_id, tracked.market
), in_grace_by_store AS (
    SELECT network_id, market
    FROM paid_now_by_store
    WHERE NOT paid_now
), in_grace_deduplicated AS (
    SELECT network_id
    FROM paid_now_by_store
    GROUP BY network_id
    HAVING NOT bool_or(paid_now)
), first_paid_by_store AS (
    SELECT network_id, market, min(start_time) AS first_start_time
    FROM tracked_renewal
    WHERE start_time <= $1
    GROUP BY network_id, market
), first_paid_deduplicated AS (
    SELECT network_id, min(first_start_time) AS first_start_time
    FROM first_paid_by_store
    GROUP BY network_id
), latest_by_store AS (
    SELECT network_id, market, max(end_time) AS latest_end_time
    FROM tracked_renewal
    GROUP BY network_id, market
), latest_deduplicated AS (
    SELECT network_id, max(end_time) AS latest_end_time
    FROM tracked_renewal
    GROUP BY network_id
), metric AS (
    SELECT 'active'::text AS kind, market AS store, 'current'::text AS window_name,
           count(*)::bigint AS value
    FROM active_by_store
    GROUP BY market
    UNION ALL
    SELECT 'active', 'deduplicated', 'current', count(*)::bigint
    FROM active_deduplicated
    UNION ALL
    SELECT 'in_grace', market, 'current', count(*)::bigint
    FROM in_grace_by_store
    GROUP BY market
    UNION ALL
    SELECT 'in_grace', 'deduplicated', 'current', count(*)::bigint
    FROM in_grace_deduplicated
    UNION ALL
    SELECT 'new_paid', first_paid_by_store.market, metric_window.window_name, count(*)::bigint
    FROM metric_window
    INNER JOIN first_paid_by_store
      ON metric_window.since_time <= first_paid_by_store.first_start_time
     AND first_paid_by_store.first_start_time <= $1
    GROUP BY first_paid_by_store.market, metric_window.window_name
    UNION ALL
    SELECT 'new_paid', 'deduplicated', metric_window.window_name, count(*)::bigint
    FROM metric_window
    INNER JOIN first_paid_deduplicated
      ON metric_window.since_time <= first_paid_deduplicated.first_start_time
     AND first_paid_deduplicated.first_start_time <= $1
    GROUP BY metric_window.window_name
    UNION ALL
    SELECT 'engaged', active_by_store.market, metric_window.window_name,
           count(*)::bigint
    FROM active_by_store
    CROSS JOIN metric_window
    WHERE EXISTS (
        SELECT 1
        FROM network_client
        WHERE network_client.network_id = active_by_store.network_id
          AND network_client.active = true
          AND network_client.source_client_id IS NULL
          AND metric_window.since_time <= network_client.auth_time
          AND network_client.auth_time <= $1
    )
    GROUP BY active_by_store.market, metric_window.window_name
    UNION ALL
    SELECT 'engaged', 'deduplicated', metric_window.window_name, count(*)::bigint
    FROM active_deduplicated
    CROSS JOIN metric_window
    WHERE EXISTS (
        SELECT 1
        FROM network_client
        WHERE network_client.network_id = active_deduplicated.network_id
          AND network_client.active = true
          AND network_client.source_client_id IS NULL
          AND metric_window.since_time <= network_client.auth_time
          AND network_client.auth_time <= $1
    )
    GROUP BY metric_window.window_name
    UNION ALL
    SELECT 'churned', latest_by_store.market, metric_window.window_name,
           count(*)::bigint
    FROM latest_by_store
    CROSS JOIN metric_window
    WHERE metric_window.since_time <= latest_by_store.latest_end_time
      AND latest_by_store.latest_end_time <= $1
    GROUP BY latest_by_store.market, metric_window.window_name
    UNION ALL
    SELECT 'churned', 'deduplicated', metric_window.window_name, count(*)::bigint
    FROM latest_deduplicated
    CROSS JOIN metric_window
    WHERE metric_window.since_time <= latest_deduplicated.latest_end_time
      AND latest_deduplicated.latest_end_time <= $1
    GROUP BY metric_window.window_name
)
SELECT kind, store, window_name, value
FROM metric
ORDER BY kind, store, window_name
`

// subscriptionMetricsTrialQuery counts the networks inside a free trial now:
// a credited window, shorter than any paid period (27 days), whose store
// period has not ended. Trials are subscriptions (owner decision 2026-11-08)
// and count in the account query too; this splits them out.
//
//   - Google Play: a window with its credit's revenue (a grace period's hold
//     has none) from the purchase's start to an expiry 2 to 27 days later:
//     the 14-day trial, or a day Play added before the trial's first charge.
//     Every Play window starts at the purchase's start, so a paid window is
//     never that short. The trial's first charge usually lands inside the day
//     Play added, whose window stays current for up to a day after it: once
//     the purchase has a charged window (an expiry at least 27 days after its
//     start), none of its windows is a trial. Play sells the trial only on the
//     yearly base plan.
//   - Stripe: the trial's $0 invoice, inside its period: its paid end, or on a
//     row written before paid_end_time its end less the 30-day manual-payment
//     grace it was credited with (subscriptionMetricsPaidEndSql). A trial
//     window credited now runs a day past its period. Stripe starts a trial
//     only on the yearly plan.
//   - App Store: a free transaction (the ledger's price is 0) that is not a
//     sandbox purchase (one records no revenue), inside its period; its
//     product names the plan.
//
// Apple and Play windows end SubscriptionGracePeriod (24 hours) past the
// store's expiry.
var subscriptionMetricsTrialQuery = `
/* subscription-metrics-trials */
WITH trial AS (
    SELECT renewal.network_id, 'google'::text AS store, 'yearly'::text AS plan
    FROM subscription_renewal renewal
    WHERE renewal.subscription_type = 'supporter'
      AND renewal.market = 'google'
      AND 0 < renewal.net_revenue_nano_cents
      AND renewal.start_time <= $1
      AND $1 < renewal.end_time - interval '24 hours'
      AND renewal.start_time + interval '2 days' <= renewal.end_time - interval '24 hours'
      AND renewal.end_time - interval '24 hours' < renewal.start_time + interval '27 days'
      AND NOT EXISTS (
          SELECT 1
          FROM subscription_renewal paid
          WHERE paid.network_id = renewal.network_id
            AND paid.subscription_type = 'supporter'
            AND paid.market = 'google'
            AND paid.purchase_token = renewal.purchase_token
            AND 0 < paid.net_revenue_nano_cents
            AND paid.start_time + interval '27 days' <= paid.end_time - interval '24 hours'
      )
    UNION ALL
    SELECT stripe_trial.network_id, 'stripe'::text, 'yearly'::text
    FROM (
        SELECT renewal.network_id, renewal.start_time,
               ` + subscriptionMetricsPaidEndSql("renewal") + ` AS paid_end_time
        FROM subscription_renewal renewal
        WHERE renewal.subscription_type = 'supporter'
          AND renewal.market = 'stripe'
          AND renewal.net_revenue_nano_cents = 0
          AND renewal.start_time <= $1
          AND $1 < renewal.end_time
    ) stripe_trial
    WHERE $1 < stripe_trial.paid_end_time
      AND stripe_trial.paid_end_time < stripe_trial.start_time + interval '27 days'
    UNION ALL
    SELECT renewal.network_id, 'apple'::text,
           CASE
               WHEN ledger.product_id ILIKE '%year%' THEN 'yearly'
               WHEN ledger.product_id ILIKE '%month%' OR ledger.product_id = 'supporter' THEN 'monthly'
               ELSE 'unknown'
           END
    FROM subscription_renewal renewal
    INNER JOIN apple_subscription_transaction ledger
      ON ledger.transaction_id = renewal.transaction_id
    WHERE renewal.subscription_type = 'supporter'
      AND renewal.market = 'apple'
      AND 0 < renewal.net_revenue_nano_cents
      AND ledger.price_milliunits = 0
      AND renewal.start_time <= $1
      AND $1 < renewal.end_time - interval '24 hours'
      AND renewal.end_time - interval '24 hours' < renewal.start_time + interval '27 days'
), metric AS (
    SELECT store, plan, count(DISTINCT network_id)::bigint AS value
    FROM trial
    GROUP BY store, plan
    UNION ALL
    SELECT 'deduplicated', plan, count(DISTINCT network_id)::bigint
    FROM trial
    GROUP BY plan
)
SELECT store, plan, value
FROM metric
ORDER BY store, plan
`

// The non-dry-run payment audit events (payment_reconciliation_event) inside
// each rolling window, by store and action, with the distinct runs of the
// errors:
//   - the lifecycle actions (subscriptionMetricsReconciliationActions), by
//     tracked store: a row each;
//   - error, by alarm store: a row each, and the distinct runs that wrote
//     them. One run can write an error row for every store object it failed
//     on (a store API outage partway through a leg), so the runs tell a leg
//     that fails on every run from one bad run. A webhook's error row is a
//     run of its own;
//   - credit_unfulfillable, by alarm store: a paid store object no live
//     network could be credited for, once however many times it was
//     recorded (the Stripe leg records it on every run that lists it), in
//     the windows of its latest record, and only while the store's own
//     ledger has no credit for it: a Stripe invoice in stripe_invoice, an
//     App Store transaction in apple_subscription_transaction, a Google Play
//     purchase token in transfer_balance (every Play credit, data plans
//     included, writes its balance with the token, and the purchase_token
//     index makes that one probe; subscription_renewal has no index on it).
//     A credit made by hand outside the store's path (a manual grant) leaves
//     the object counted until its last record leaves the window. The x402
//     settlements and gift checkout sessions have no such ledger and count
//     while recorded. An x402 record is a settlement for a network that is
//     gone or named nowhere, or a settlement_pending transaction the chain
//     never showed within the reconciler's max age (reason
//     settlement_unconfirmed), recorded once for support: it may have moved
//     the money under another transaction.
//
// Every read of the event table is a range of its (store, action,
// event_time) index inside the 30-day window, and the credit probes run once
// per store object, on primary keys or the purchase_token index. Only
// stores, actions and counts leave PostgreSQL.
var subscriptionMetricsReconciliationQuery = `
/* subscription-metrics-reconciliation */
WITH metric_window(window_name, since_time) AS (
    VALUES ('24h', $2::timestamp), ('7d', $3::timestamp), ('30d', $4::timestamp)
), unfulfillable_record AS MATERIALIZED (
    SELECT event.store, event.evidence, max(event.event_time) AS latest_time
    FROM payment_reconciliation_event event
    WHERE event.store IN (` + subscriptionMetricsSqlList(subscriptionMetricsReconciliationAlarmStores) + `)
      AND event.action = 'credit_unfulfillable'
      AND NOT event.dry_run
      AND $4 <= event.event_time
      AND event.event_time <= $1
    GROUP BY event.store, event.evidence
), unfulfillable AS (
    SELECT record.store, record.latest_time
    FROM unfulfillable_record record
    WHERE NOT (
            record.store = 'stripe'
            AND EXISTS (
                SELECT 1 FROM stripe_invoice invoice
                WHERE invoice.invoice_id = record.evidence
            )
        )
      AND NOT (
            record.store = 'apple'
            AND EXISTS (
                SELECT 1 FROM apple_subscription_transaction ledger
                WHERE ledger.transaction_id = record.evidence
            )
        )
      AND NOT (
            record.store = 'google'
            AND EXISTS (
                SELECT 1 FROM transfer_balance balance
                WHERE balance.purchase_token = record.evidence
            )
        )
), metric AS (
    SELECT event.store::text AS store, event.action::text AS action, metric_window.window_name,
           count(*)::bigint AS value, 0::bigint AS runs
    FROM payment_reconciliation_event event
    CROSS JOIN metric_window
    WHERE event.store IN (` + subscriptionMetricsStoresSql + `)
      AND event.action IN ('credited', 'ended', 'entitlement_repaired', 'refunded', 'disputed', 'revoked')
      AND NOT event.dry_run
      AND $4 <= event.event_time
      AND metric_window.since_time <= event.event_time
      AND event.event_time <= $1
    GROUP BY event.store, event.action, metric_window.window_name
    UNION ALL
    SELECT event.store::text, 'error'::text, metric_window.window_name,
           count(*)::bigint, count(DISTINCT event.run_id)::bigint
    FROM payment_reconciliation_event event
    CROSS JOIN metric_window
    WHERE event.store IN (` + subscriptionMetricsSqlList(subscriptionMetricsReconciliationAlarmStores) + `)
      AND event.action = 'error'
      AND NOT event.dry_run
      AND $4 <= event.event_time
      AND metric_window.since_time <= event.event_time
      AND event.event_time <= $1
    GROUP BY event.store, metric_window.window_name
    UNION ALL
    SELECT unfulfillable.store::text, 'credit_unfulfillable'::text, metric_window.window_name,
           count(*)::bigint, 0::bigint
    FROM unfulfillable
    CROSS JOIN metric_window
    WHERE metric_window.since_time <= unfulfillable.latest_time
    GROUP BY unfulfillable.store, metric_window.window_name
)
SELECT store, action, window_name, value, runs
FROM metric
ORDER BY store, action, window_name
`

// The failed renewals of Stripe subscriptions (stripe_invoice_payment_failure):
// those still failing now (open, whatever their age: a failure whose resolving
// event never arrived stays visible), and those resolved inside each rolling
// window, by the reason they stopped failing. Only counts leave PostgreSQL.
var subscriptionMetricsPaymentFailureQuery = `
/* subscription-metrics-payment-failures */
WITH metric_window(window_name, since_time) AS (
    VALUES ('24h', $2::timestamp), ('7d', $3::timestamp), ('30d', $4::timestamp)
)
SELECT 'open'::text AS kind, ''::text AS reason, 'current'::text AS window_name, count(*)::bigint
FROM stripe_invoice_payment_failure failure
WHERE failure.resolve_time IS NULL
UNION ALL
SELECT 'resolved', failure.resolve_reason, metric_window.window_name, count(*)::bigint
FROM stripe_invoice_payment_failure failure
CROSS JOIN metric_window
WHERE failure.resolve_reason IN (` + subscriptionMetricsSqlList(subscriptionMetricsPaymentFailureResolveReasons) + `)
  AND metric_window.since_time <= failure.resolve_time
  AND failure.resolve_time <= $1
GROUP BY failure.resolve_reason, metric_window.window_name
ORDER BY kind, reason, window_name
`

// Each store's last successful reconciliation watermark.
var subscriptionMetricsWatermarkQuery = `SELECT store, update_time FROM payment_reconciliation_watermark WHERE store IN (` + subscriptionMetricsStoresSql + `) ORDER BY store`

// A balance code is the fulfillment ledger for the Stripe/Coinbase/manual
// code-backed paths. A paid non-Pro transfer_balance is a direct data grant;
// exclude every balance named by a redeemed code so redemption cannot be
// counted once as a code and again as a direct grant. The remaining direct
// set includes Solana and any other architecture-consistent direct paid data
// path. Existing schema does not retain a reliable processor/item dimension,
// so only these bounded ledger-source labels are exported.
// The App Store Family Sharing grants (the apple_family market, never a
// tracked store): the networks whose grant window covers now ($1), and the
// grants that started inside each rolling window ($2, $3, $4). Both read the
// supporter window index (end_time, start_time): a window that covers now
// ends after now, and one that started inside a window ends after its start.
// Only counts leave PostgreSQL.
var subscriptionMetricsFamilyGrantQuery = `
/* subscription-metrics-family-grants */
WITH metric_window(window_name, since_time) AS (
    VALUES ('` + SubscriptionMetricsWindow24Hours + `', $2::timestamp), ('` + SubscriptionMetricsWindow7Days + `', $3::timestamp), ('` + SubscriptionMetricsWindow30Days + `', $4::timestamp)
)
SELECT 'active'::text AS kind, ''::text AS window_name, count(DISTINCT renewal.network_id)::bigint AS value
FROM subscription_renewal renewal
WHERE renewal.subscription_type = 'supporter'
  AND renewal.market = '` + SubscriptionMarketAppleFamily + `'
  AND $1 < renewal.end_time
  AND renewal.start_time <= $1
UNION ALL
SELECT 'started'::text, metric_window.window_name, count(renewal.start_time)::bigint
FROM metric_window
LEFT JOIN subscription_renewal renewal
  ON renewal.subscription_type = 'supporter'
 AND renewal.market = '` + SubscriptionMarketAppleFamily + `'
 AND metric_window.since_time < renewal.end_time
 AND metric_window.since_time <= renewal.start_time
 AND renewal.start_time <= $1
GROUP BY metric_window.window_name
`

// The data packs fulfilled, by when each was made ($1 now, $2-$4 the rolling
// windows' starts, and all time): the paid data codes, and the paid data
// balances no code made (the ledgers of the balance code note further up). A
// refunded pack is no fulfilment: a code voided (by a refund, a dispute, or a
// payment that left the chain: its cancel_time), and a balance a crypto
// refund covers (its refunded_balance event, AddCryptoRefundMarkersInTx), a
// pack's own or a redeemed code's, whether the refund ended it or it was over
// already.
var subscriptionMetricsDataPackQuery = `
/* subscription-metrics-data-packs */
WITH refunded_balance AS MATERIALIZED (
    SELECT DISTINCT event.evidence AS refunded_balance_id
    FROM payment_reconciliation_event event
    WHERE event.store IN (` + subscriptionMetricsSqlList(SubscriptionOneTimeCryptoMarkets) + `)
      AND event.action = '` + PaymentReconcileActionRefundedBalance + `'
      AND NOT event.dry_run
      AND event.evidence IS NOT NULL
), fulfillment AS MATERIALIZED (
    SELECT 'balance_code'::text AS source,
           create_time AS fulfilled_at,
           balance_byte_count::bigint AS byte_count
    FROM transfer_balance_code
    WHERE 0 < net_revenue_nano_cents
      AND 0 < balance_byte_count
      AND purchase_event_id <> ''
      AND cancel_time IS NULL
      AND NOT EXISTS (
          SELECT 1
          FROM refunded_balance
          WHERE refunded_balance.refunded_balance_id = transfer_balance_code.redeem_balance_id::text
      )
    UNION ALL
    SELECT 'direct_balance',
           transfer_balance.start_time,
           transfer_balance.start_balance_byte_count::bigint
    FROM transfer_balance
    WHERE transfer_balance.paid
      AND NOT transfer_balance.pro
      AND 0 < transfer_balance.start_balance_byte_count
      AND NOT EXISTS (
          SELECT 1
          FROM transfer_balance_code
          WHERE transfer_balance_code.redeem_balance_id = transfer_balance.balance_id
      )
      AND NOT EXISTS (
          SELECT 1
          FROM refunded_balance
          WHERE refunded_balance.refunded_balance_id = transfer_balance.balance_id::text
      )
), metric_window(window_name, since_time) AS (
    VALUES
        ('24h', $2::timestamp),
        ('7d', $3::timestamp),
        ('30d', $4::timestamp),
        ('all', NULL::timestamp)
)
SELECT
    CASE WHEN GROUPING(fulfillment.source) = 1
         THEN 'deduplicated'
         ELSE fulfillment.source
    END AS source,
    metric_window.window_name,
    count(*)::bigint AS fulfillment_count,
    COALESCE(sum(fulfillment.byte_count), 0)::bigint AS byte_count
FROM fulfillment
CROSS JOIN metric_window
WHERE (metric_window.since_time IS NULL OR metric_window.since_time <= fulfillment.fulfilled_at)
  AND fulfillment.fulfilled_at <= $1
GROUP BY metric_window.window_name,
         GROUPING SETS ((fulfillment.source), ())
ORDER BY source, metric_window.window_name
`

func newSubscriptionMetricsSnapshot() *SubscriptionMetricsSnapshot {
	return &SubscriptionMetricsSnapshot{
		ActiveAccounts:             map[string]int64{},
		InGraceAccounts:            map[string]int64{},
		TrialsActive:               map[SubscriptionMetricsStorePlan]int64{},
		PaymentFailuresOpen:        map[string]int64{},
		PaymentFailuresResolved:    map[SubscriptionMetricsStoreReasonWindow]int64{},
		NewPaidAccounts:            map[SubscriptionMetricsStoreWindow]int64{},
		EngagedAccounts:            map[SubscriptionMetricsStoreWindow]int64{},
		ChurnedAccounts:            map[SubscriptionMetricsStoreWindow]int64{},
		ReconciliationEvents:       map[SubscriptionMetricsStoreActionWindow]int64{},
		ReconciliationErrorRuns:    map[SubscriptionMetricsStoreWindow]int64{},
		ReconciliationWatermarks:   map[string]time.Time{},
		DataPackFulfillments:       map[SubscriptionMetricsDataPackWindow]int64{},
		DataPackBytes:              map[SubscriptionMetricsDataPackWindow]int64{},
		UncreditedPayments:         map[string]int64{},
		UncreditedOldestAgeSeconds: map[string]int64{},
		NewForecastRevenueUsd:      map[SubscriptionMetricsStoreWindow]float64{},
		RecurringRevenueUsd:        map[SubscriptionMetricsStoreWindow]float64{},
		TrialExpectedRevenueUsd:    map[string]float64{},
		TrialsConvertible:          map[string]int64{},
		TrialConversionRates:       map[string]float64{},
		TrialConversionTrials:      map[SubscriptionMetricsStoreOutcome]int64{},
		FamilyGrantsStarted:        map[string]int64{},
	}
}

// LoadSubscriptionMetricsSnapshot computes one aggregate dashboard snapshot.
// Any database error aborts the caller before it can advance the Prometheus
// snapshot timestamp, so old exporter state becomes no-data rather than a
// current-looking zero.
func LoadSubscriptionMetricsSnapshot(ctx context.Context, now time.Time) *SubscriptionMetricsSnapshot {
	return LoadSubscriptionMetricsSnapshotWithSettings(ctx, now, DefaultSubscriptionMetricsSettings())
}

// One aggregate dashboard snapshot at the given settings.
func LoadSubscriptionMetricsSnapshotWithSettings(ctx context.Context, now time.Time, settings *SubscriptionMetricsSettings) *SubscriptionMetricsSnapshot {
	now = now.UTC()
	cutoff24Hours := now.Add(-24 * time.Hour)
	cutoff7Days := now.Add(-7 * 24 * time.Hour)
	cutoff30Days := now.Add(-30 * 24 * time.Hour)
	snapshot := newSubscriptionMetricsSnapshot()

	server.ReplicaDb(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			subscriptionMetricsAccountQuery,
			now,
			cutoff24Hours,
			cutoff7Days,
			cutoff30Days,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var kind string
				var store string
				var window string
				var value int64
				server.Raise(result.Scan(&kind, &store, &window, &value))
				switch kind {
				case "active":
					snapshot.ActiveAccounts[store] = value
				case "in_grace":
					snapshot.InGraceAccounts[store] = value
				case "new_paid":
					snapshot.NewPaidAccounts[SubscriptionMetricsStoreWindow{Store: store, Window: window}] = value
				case "engaged":
					snapshot.EngagedAccounts[SubscriptionMetricsStoreWindow{Store: store, Window: window}] = value
				case "churned":
					snapshot.ChurnedAccounts[SubscriptionMetricsStoreWindow{Store: store, Window: window}] = value
				}
			}
		})

		result, err = conn.Query(
			ctx,
			subscriptionMetricsTrialQuery,
			now,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var store string
				var plan string
				var value int64
				server.Raise(result.Scan(&store, &plan, &value))
				snapshot.TrialsActive[SubscriptionMetricsStorePlan{Store: store, Plan: plan}] = value
			}
		})

		result, err = conn.Query(
			ctx,
			subscriptionMetricsPaymentFailureQuery,
			now,
			cutoff24Hours,
			cutoff7Days,
			cutoff30Days,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var kind string
				var reason string
				var window string
				var value int64
				server.Raise(result.Scan(&kind, &reason, &window, &value))
				switch kind {
				case "open":
					snapshot.PaymentFailuresOpen[SubscriptionMarketStripe] = value
				case "resolved":
					snapshot.PaymentFailuresResolved[SubscriptionMetricsStoreReasonWindow{
						Store: SubscriptionMarketStripe, Reason: reason, Window: window,
					}] = value
				}
			}
		})

		result, err = conn.Query(
			ctx,
			subscriptionMetricsReconciliationQuery,
			now,
			cutoff24Hours,
			cutoff7Days,
			cutoff30Days,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var store string
				var action string
				var window string
				var value int64
				var runs int64
				server.Raise(result.Scan(&store, &action, &window, &value, &runs))
				snapshot.ReconciliationEvents[SubscriptionMetricsStoreActionWindow{
					Store: store, Action: action, Window: window,
				}] = value
				if action == PaymentReconcileActionError {
					snapshot.ReconciliationErrorRuns[SubscriptionMetricsStoreWindow{Store: store, Window: window}] = runs
				}
			}
		})

		result, err = conn.Query(
			ctx,
			`SELECT max(event_time) FROM payment_reconciliation_event WHERE store = 'all' AND action = 'heartbeat' AND NOT dry_run`,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&snapshot.ReconciliationHeartbeat))
			}
		})

		result, err = conn.Query(
			ctx,
			subscriptionMetricsWatermarkQuery,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var store string
				var updateTime time.Time
				server.Raise(result.Scan(&store, &updateTime))
				snapshot.ReconciliationWatermarks[store] = updateTime.UTC()
			}
		})

		result, err = conn.Query(
			ctx,
			subscriptionMetricsFamilyGrantQuery,
			now,
			cutoff24Hours,
			cutoff7Days,
			cutoff30Days,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var kind string
				var window string
				var value int64
				server.Raise(result.Scan(&kind, &window, &value))
				switch kind {
				case "active":
					snapshot.FamilyGrantAccounts = value
				case "started":
					snapshot.FamilyGrantsStarted[window] = value
				}
			}
		})

		result, err = conn.Query(
			ctx,
			subscriptionMetricsDataPackQuery,
			now,
			cutoff24Hours,
			cutoff7Days,
			cutoff30Days,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var source string
				var window string
				var fulfillmentCount int64
				var byteCount int64
				server.Raise(result.Scan(&source, &window, &fulfillmentCount, &byteCount))
				key := SubscriptionMetricsDataPackWindow{Source: source, Window: window}
				snapshot.DataPackFulfillments[key] = fulfillmentCount
				snapshot.DataPackBytes[key] = byteCount
			}
		})

		result, err = conn.Query(
			ctx,
			subscriptionMetricsUncreditedQuery,
			now,
			now.Add(-settings.UncreditedMinAge),
			settings.UncreditedSolanaDustUsd,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var rail string
				var count int64
				var oldestAgeSeconds int64
				server.Raise(result.Scan(&rail, &count, &oldestAgeSeconds))
				snapshot.UncreditedPayments[rail] = count
				snapshot.UncreditedOldestAgeSeconds[rail] = oldestAgeSeconds
			}
		})

		snapshot.FreeGrantDay = latestCompleteFreeGrantDay(ctx, conn)
	})

	// the revenue, as its own step: a failure there leaves the numbers above
	// current and publishes no revenue series
	snapshot.RevenueLoaded = loadSubscriptionMetricsRevenue(ctx, now, settings, snapshot)

	return snapshot
}
