package monitor

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

// The markets whose in-window supporter renewal must carry a Pro window: every
// subscription market (model.SubscriptionMarkets), so each market the
// subscription dashboard counts is watched here too.
var paymentFailuresEntitlementMarkets = slices.Sorted(slices.Values(model.SubscriptionMarkets))

// The markets whose missing Pro window the hourly reconciler repairs
// (controller/payment_reconcile_controller.go, repairEntitlement). The other
// markets' credit writes the renewal and its Pro window in one transaction,
// and nothing restores a lost window.
var paymentFailuresRepairedEntitlementMarkets = []string{"apple", "google", "solana", "stripe"}

// The recurring markets, whose renewal can still bill once its account is
// deleted: the subscription markets but the one-time crypto ones, which are
// prepaid fixed windows. Each has its own disposition (paymentFailureFinding);
// a test holds this list to the model's markets.
var paymentFailuresOrphanMarkets = []string{"apple", "gamma", "google", "stripe"}

// paymentFailuresSqlList renders source-owned market names, never input, as
// the SQL string literals of an IN list. A name that is not plain lowercase
// letters, digits and underscores panics at package init instead of reaching
// SQL.
func paymentFailuresSqlList(names []string) string {
	quoted := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
			panic(fmt.Sprintf("payment failures: market %q is not a plain name", name))
		}
		quoted = append(quoted, "'"+name+"'")
	}
	return strings.Join(quoted, ", ")
}

// The query at the default settings, as the tests read it; the probe renders
// its own settings' (paymentFailuresQueryWith).
var paymentFailuresQuery = paymentFailuresQueryWith(DefaultPaymentFailuresSettings())

// The payment failures query at the given settings: every kind's aggregate,
// one row per kind and target.
func paymentFailuresQueryWith(settings *PaymentFailuresSettings) string {
	pendingAgeSql := paymentFailuresIntervalSql(settings.ReceivedPendingAge)
	heldAgeSql := paymentFailuresIntervalSql(settings.ReceivedHeldAge)
	return `
/* monitor-signal-2.22-payment-failures */
WITH active_supporter AS (
    SELECT DISTINCT renewal.network_id, renewal.market, min(renewal.start_time) OVER (PARTITION BY renewal.network_id, renewal.market) AS first_start
    FROM subscription_renewal renewal
    WHERE renewal.subscription_type = 'supporter'
      AND renewal.market IN (` + paymentFailuresSqlList(paymentFailuresEntitlementMarkets) + `)
      AND renewal.start_time <= now()
      AND now() < renewal.end_time
      AND EXISTS (
          SELECT 1 FROM network
          WHERE network.network_id = renewal.network_id
      )
), missing_entitlement AS (
    SELECT active_supporter.market AS target,
           count(DISTINCT active_supporter.network_id)::bigint AS issue_count,
           extract(epoch FROM now() - min(active_supporter.first_start))::bigint AS oldest_age,
           extract(epoch FROM now() - max(active_supporter.first_start))::bigint AS newest_age
    FROM active_supporter
    WHERE NOT EXISTS (
        SELECT 1
        FROM transfer_balance balance
        WHERE balance.network_id = active_supporter.network_id
          AND balance.pro
          AND balance.start_time <= now()
          AND now() < balance.end_time
    )
    GROUP BY active_supporter.market
), orphan_renewal AS (
    SELECT renewal.market AS target,
           count(DISTINCT renewal.network_id)::bigint AS issue_count,
           extract(epoch FROM now() - min(renewal.start_time))::bigint AS oldest_age,
           extract(epoch FROM now() - max(renewal.start_time))::bigint AS newest_age
    FROM subscription_renewal renewal
    WHERE renewal.subscription_type = 'supporter'
      AND renewal.market IN (` + paymentFailuresSqlList(paymentFailuresOrphanMarkets) + `)
      AND renewal.start_time <= now()
      AND now() < renewal.end_time
      AND NOT EXISTS (
          SELECT 1 FROM network
          WHERE network.network_id = renewal.network_id
      )
    GROUP BY renewal.market
), unfulfilled_solana AS (
    -- a payment the owner returned by hand (bringyourctl crypto return) is
    -- resolved: its row keeps the returned reason
    SELECT reason AS target,
           count(*)::bigint AS issue_count,
           extract(epoch FROM now() - min(record_time))::bigint AS oldest_age,
           extract(epoch FROM now() - max(record_time))::bigint AS newest_age
    FROM solana_unfulfilled_payment
    WHERE reason <> '` + model.SolanaUnfulfilledReasonReturned + `'
    GROUP BY reason
), payment_audit AS (
    SELECT event.store AS target,
           event.action AS kind,
           count(DISTINCT event.evidence)::bigint AS issue_count,
           extract(epoch FROM now() - min(event.event_time))::bigint AS oldest_age,
           extract(epoch FROM now() - max(event.event_time))::bigint AS newest_age
    FROM payment_reconciliation_event event
    WHERE (event.action = 'refund_unmatched'
           -- a card subscription credited beside another one that bills
           OR event.action = 'second_subscription'
           -- a renewal the server could not turn off after a coin plan's credit
           OR (event.action = 'other_renewal_left_on' AND event.store IN ('stripe', 'google', 'gamma', 'apple'))
           OR (event.action = 'credit_unfulfillable' AND event.store IN ('apple', 'google', 'stripe'))
           -- a gift order's Checkout payment that did not match its order's
           -- total in usd; no other gift record
           OR (event.action = 'credit_unfulfillable'
               AND event.store = 'gift'
               AND COALESCE(event.details::jsonb ->> 'reason', '') = 'gift_payment_mismatch'))
      AND NOT event.dry_run
      AND event.event_time >= now() - interval '24 hours'
      -- a store purchase recorded before its owner was known and credited
      -- later (an offer or promo code the app bound) is resolved
      AND NOT (
          event.store = 'apple'
          AND EXISTS (
              SELECT 1 FROM apple_subscription_transaction ledger
              WHERE ledger.transaction_id = event.evidence
          )
      )
      AND NOT (
          event.store = 'google'
          AND COALESCE(event.details::jsonb ->> 'reason', '') = 'destination_unresolved'
          AND EXISTS (
              SELECT 1 FROM play_purchase_binding binding
              WHERE binding.purchase_token = event.evidence
          )
      )
    GROUP BY event.store, event.action
), crypto_held AS (
    -- crypto invoices whose payment an operator holds: a sanctions match, a
    -- sender the screen could not read, a TAO transfer shape the rail does
    -- not credit, an amount no invoice of a shared address was quoted
    SELECT receipt.asset AS target,
           CASE receipt.review_reason
               WHEN 'sanctions_hold' THEN 'crypto_sanctions_hold'
               WHEN 'screening_unavailable' THEN 'crypto_screening_unavailable'
               ELSE 'crypto_payment_held'
           END AS kind,
           count(DISTINCT receipt.intent_id)::bigint AS issue_count,
           extract(epoch FROM now() - min(receipt.first_seen_at))::bigint AS oldest_age,
           extract(epoch FROM now() - max(receipt.first_seen_at))::bigint AS newest_age
    FROM crypto_payment_receipt receipt
    WHERE receipt.state = 'review'
      AND receipt.review_reason IN ('sanctions_hold', 'screening_unavailable', 'transfer_shape', 'amount_unmatched')
      AND receipt.intent_id IS NOT NULL
      AND receipt.first_seen_at <= now()
    GROUP BY 1, 2
), crypto_scanner AS (
    -- a coin's scanner that succeeded in the last week and has not for 15
    -- minutes: payments to its open invoices are not being read (a cursor
    -- left by a coin taken out of service stops paging after the week)
    SELECT scan.asset AS target,
           1::bigint AS issue_count,
           extract(epoch FROM now() - scan.last_success_at)::bigint AS oldest_age,
           extract(epoch FROM now() - scan.last_success_at)::bigint AS newest_age
    FROM crypto_scan_cursor scan
    WHERE scan.last_success_at IS NOT NULL
      AND scan.last_success_at < now() - interval '15 minutes'
      AND scan.last_success_at > now() - interval '7 days'
), crypto_received AS (
    -- a crypto rail payment received and never credited that no kind above
    -- reports. uncredited: one the scanner should have credited by itself,
    -- still in the mempool or in a block ` + pendingAgeSql + ` after it was first
    -- seen (a double spend counts only once mined), or held after its credit
    -- kept failing. held: one held for an operator or the customer's request
    -- (short or late of its invoice, a second payment, an address no invoice
    -- was given, a voided invoice, a payment that left the chain, a hold of
    -- no invoice), ` + heldAgeSql + ` after it was first seen
    SELECT receipt.asset AS target,
           CASE WHEN receipt.state = 'review' AND COALESCE(receipt.review_reason, '') <> 'credit_failed'
                THEN 'crypto_received_held'
                ELSE 'crypto_received_uncredited'
           END AS kind,
           count(*)::bigint AS issue_count,
           extract(epoch FROM now() - min(receipt.first_seen_at))::bigint AS oldest_age,
           extract(epoch FROM now() - max(receipt.first_seen_at))::bigint AS newest_age
    FROM crypto_payment_receipt receipt
    WHERE (
            receipt.state IN ('seen', 'confirmed')
            AND COALESCE(receipt.review_reason, '') <> 'double_spend'
            AND receipt.first_seen_at <= now() - interval '` + pendingAgeSql + `'
          ) OR (
            receipt.state = 'review'
            AND receipt.review_reason = 'credit_failed'
            AND receipt.first_seen_at <= now()
          ) OR (
            receipt.state = 'review'
            AND COALESCE(receipt.review_reason, '') <> 'credit_failed'
            AND NOT (
                receipt.review_reason IN ('sanctions_hold', 'screening_unavailable', 'transfer_shape', 'amount_unmatched')
                AND receipt.intent_id IS NOT NULL
            )
            AND receipt.first_seen_at <= now() - interval '` + heldAgeSql + `'
          )
    GROUP BY 1, 2
)
SELECT 'entitlement_missing' AS kind, target, issue_count, oldest_age, newest_age
FROM missing_entitlement
UNION ALL
SELECT 'orphan_renewal' AS kind, target, issue_count, oldest_age, newest_age
FROM orphan_renewal
UNION ALL
SELECT 'solana_unfulfilled' AS kind, target, issue_count, oldest_age, newest_age
FROM unfulfilled_solana
UNION ALL
SELECT kind, target, issue_count, oldest_age, newest_age
FROM payment_audit
UNION ALL
SELECT kind, target, issue_count, oldest_age, newest_age
FROM crypto_held
UNION ALL
SELECT 'crypto_scanner_stalled' AS kind, target, issue_count, oldest_age, newest_age
FROM crypto_scanner
UNION ALL
SELECT kind, target, issue_count, oldest_age, newest_age
FROM crypto_received
ORDER BY kind, target
`
}

// The payment failures probe's tunables.
type PaymentFailuresSettings struct {
	// How long a crypto rail payment the scanner credits by itself may wait in
	// the mempool or below its credit depth before it pages
	// (payment-received-uncredited).
	ReceivedPendingAge time.Duration
	// How long a received crypto payment held for an operator or the customer
	// waits before it warns (payment-received-held).
	ReceivedHeldAge time.Duration
}

// A new instance on every call.
func DefaultPaymentFailuresSettings() *PaymentFailuresSettings {
	return &PaymentFailuresSettings{
		// past the slowest coin's credit depth (one Bitcoin block can take an
		// hour), and past the scanner's own stall alert, so an outage pages
		// as a stall first
		ReceivedPendingAge: 2 * time.Hour,
		// the uncredited payments metric's own minimum age
		ReceivedHeldAge: model.DefaultSubscriptionMetricsSettings().UncreditedMinAge,
	}
}

// A source-owned duration as the text of a SQL interval literal, in whole
// seconds.
func paymentFailuresIntervalSql(age time.Duration) string {
	return fmt.Sprintf("%d seconds", int64(age/time.Second))
}

// The crypto rail's coins (model.CryptoAssets).
var paymentFailuresCryptoAssets = paymentFailuresNameSet(model.CryptoAssets)

func paymentFailuresNameSet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}

// SIGNALS.md §2.22 maps to signal_payment_failures.go and
// signal_payment_failures_test.go.
func NewPaymentFailuresSignal() Signal {
	return &signalAdapter{
		number: "2.22",
		key:    "payment-failures",
		name:   "Durable payment and entitlement failures",
		probe:  paymentFailuresProbe{settings: DefaultPaymentFailuresSettings()},
	}
}

// The payment failures probe, at its settings.
type paymentFailuresProbe struct {
	settings *PaymentFailuresSettings
}

func (paymentFailuresProbe) id() string             { return "pg/payment-failures" }
func (paymentFailuresProbe) tier() string           { return tierPage }
func (paymentFailuresProbe) cadence() time.Duration { return 5 * time.Minute }

func (self paymentFailuresProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	settings := self.settings
	if settings == nil {
		settings = DefaultPaymentFailuresSettings()
	}
	rows, err := env.runner.pg(ctx, paymentFailuresQueryWith(settings))
	if err != nil {
		return nil, err
	}
	findings := make([]finding, 0, len(rows))
	seen := map[string]bool{}
	for _, row := range rows {
		if len(row) != 5 {
			return nil, fmt.Errorf("payment failures returned %d columns, want 5", len(row))
		}
		kind, target := strings.TrimSpace(row.str(0)), strings.TrimSpace(row.str(1))
		identity := kind + "/" + target
		if seen[identity] {
			return nil, fmt.Errorf("payment failures repeated a group")
		}
		seen[identity] = true
		count, err := parseStrictInt64(row.str(2))
		if err != nil || count <= 0 {
			return nil, fmt.Errorf("payment failures returned an invalid count")
		}
		oldestAge, err := parseStrictInt64(row.str(3))
		if err != nil || oldestAge < 0 {
			return nil, fmt.Errorf("payment failures returned an invalid oldest age")
		}
		newestAge, err := parseStrictInt64(row.str(4))
		if err != nil || newestAge < 0 || newestAge > oldestAge {
			return nil, fmt.Errorf("payment failures returned an invalid newest age")
		}
		finding, err := paymentFailureFinding(kind, target, count, oldestAge, newestAge)
		if err != nil {
			return nil, err
		}
		findings = append(findings, finding)
	}
	return findings, nil
}

func paymentFailureFinding(kind, target string, count, oldestAge, newestAge int64) (finding, error) {
	common := finding{
		probeId: "pg/payment-failures", tier: tierPage, target: target, frame: "kind=" + kind, sustain: 1,
		baseline: "No durable paid-but-unfulfilled payment, paying-account entitlement mismatch, orphaned active renewal, unmatched refund, or paid Stripe invoice that names no account remains unresolved.",
		observed: fmt.Sprintf("kind=%s target=%s count=%d oldest_age_seconds=%d newest_age_seconds=%d", kind, target, count, oldestAge, newestAge),
		evidence: "Only aggregate kind/target counts and ages are selected. Network IDs, user identity, payment references, transaction signatures, provider evidence, stored details, and credentials never leave PostgreSQL.",
		playbook: "SIGNALS.md §2.22",
	}
	switch kind {
	case "entitlement_missing":
		if !slices.Contains(paymentFailuresEntitlementMarkets, target) {
			return finding{}, fmt.Errorf("payment failures returned an unknown entitlement market")
		}
		common.class = "payment-entitlement-missing"
		common.symptom = fmt.Sprintf("%d active %s paying account(s) have no current Pro entitlement", count, target)
		common.mechanism = "The authoritative local renewal window says the store is still billing, but no in-window transfer_balance with pro=true exists. Clients therefore receive free-tier behavior even though the account remains paid."
		common.action = "Confirm this store's reconciliation credentials and authoritative lookup are healthy, then allow the ordinary reconciler to validate the exact renewal and restore only its missing Pro metadata. Trace and fix the earlier write-path loss. Never grant from the local renewal alone or expose account identifiers in the alert."
		common.verify = "The provider-confirmed reconciliation records one entitlement_repaired event, the Pro cache and a refreshed client JWT report Pro, and the aggregate remains zero through two later reconciliation runs without changing purchased bytes or revenue."
		if !slices.Contains(paymentFailuresRepairedEntitlementMarkets, target) {
			common.mechanism = fmt.Sprintf("The %s credit writes the renewal and its Pro window (transfer_balance with pro=true) in one transaction, and the hourly reconciler repairs a Pro window only for Apple, Google Play, Stripe and Solana. A renewal still in its paid window with no Pro window means a later write ended or removed the window, and nothing restores it: the account is paid but gets free-tier behavior.", target)
			common.action = "Find and fix the write that ended or removed the Pro window. Restore the window only through an authorized repair with the owner's go; waiting for reconciliation does not restore it. Never grant from the local renewal alone or expose account identifiers in the alert."
			common.verify = "The account's Pro window covers its paid renewal again, a refreshed client JWT reports Pro, and the aggregate remains zero through two later runs without changing purchased bytes or revenue."
		}
	case "orphan_renewal":
		if !slices.Contains(paymentFailuresOrphanMarkets, target) {
			return finding{}, fmt.Errorf("payment failures returned an unknown orphan-renewal market")
		}
		common.tier = tierWarn
		common.class = "payment-renewal-orphan"
		common.symptom = fmt.Sprintf("%d deleted account(s) retain in-window local %s renewal history", count, target)
		common.mechanism = "Account deletion removed the owning network but retained one or more in-window local rows for a recurring subscription market. This is historical residue, not a paying account eligible for Pro repair. The aggregate counts distinct deleted owners rather than renewal rows, and local history alone cannot prove whether provider-side cancellation completed or which pre-fence write/delete ordering created it."
		common.observed = fmt.Sprintf("kind=%s target=%s deleted_owner_count=%d oldest_renewal_start_age_seconds=%d newest_renewal_start_age_seconds=%d", kind, target, count, oldestAge, newestAge)
		common.action = "Using authorized provider tooling, determine whether each deleted owner's provider subscription remains active and complete the supported cancellation or support workflow. Compare exact running artifacts with current-main Server commit 2b28387a, which adds the network-row deletion/credit fence plus provider-confirmed cancellation-before-delete for Stripe and failure propagation, and commit df2ea15b, which adds complete bounded Stripe subscription discovery. Deploy API and Taskworker only where those runtime capabilities are absent. Stripe subscriptions missing active local renewal metadata remain a separate discovery gap until df2ea15b is present. Apple and Google disposition is separate policy, not evidence that Stripe cancellation covered them. Retain financial history; do not recreate the network, grant Pro, or infer current billing from the local row alone."
		common.verify = "Every affected deleted owner has a provider-side disposition; a failed Stripe cancellation retains the network; delayed paid writers stop before consuming their ledger or intent; and no new deleted owner enters this aggregate through two reconciliation windows. Alert disappearance from natural expiry alone is not causal closure."
		if target == "google" {
			common.mechanism = "Account deletion removed the owner while its local Google renewal remains in the paid window. The aggregate counts distinct deleted owners rather than renewal rows. Google Play cancellation stops future payments without ending the paid local window, so successful cancellation before deletion can produce this same aggregate. Local history alone establishes neither current provider billing nor the deletion's artifact or ordering."
			common.action = "Establish each deleted owner's Google Play provider-side disposition with authorized tooling, including whether future payments are stopped. Compare the exact running API artifact with Server commit 1a67d9d3 (Google Play cancellation before deletion) and commit cd881b22 (one store snapshot plus renewal recheck under the deletion lock); repair or deploy only where those capabilities are absent. Verify the shared payment network-row fence from commit 2b28387a separately in API and Taskworker. A source checkout or renewal start age does not establish the historical deletion artifact or deletion time. Retain financial history; do not recreate the network, grant Pro, or infer current billing from the local row alone."
			common.verify = "Every affected deleted owner has a Google Play provider-side disposition; failed Play cancellation or a renewal outside the checked snapshot retains the network; and no new unresolved provider disposition appears through two reconciliation/deletion windows. Confirmed canceled paid-window history may remain in the aggregate until expiry. Alert disappearance from natural expiry alone is not causal closure."
		}
		if target == "gamma" {
			common.mechanism = "Account deletion removed the owner while its local gamma renewal is still in its paid window. The aggregate counts distinct deleted owners rather than renewal rows. A plan paid with gamma renews through our own biller, not a store. Before server commit 57f98311f, deletion neither refused nor cancelled it, the account's gamma_account row (automatic renewal, plan and deposit hotkey) survived it switched on, and the biller renewed from that row near the end of the term without reading the network, so it could charge the deposit for an account the credit can no longer reach: the credit stops on the missing network. From 57f98311f, deletion turns that row's renewal, top-up and seat upgrade off, voids the account's open intents and waits for a charge in flight to be credited, and the biller charges nothing whose network is gone; on such a build this is the paid term's history running out, as a store's is after a cancellation."
			common.action = "Compare the running taskworker and api artifacts with server commit 57f98311f. On an older build, stop the deleted owner's automatic gamma renewal with the owner's go before the term ends. On any build, check whether the biller made and charged a renew, top-up or seat intent for the deleted owner that was never credited (a gamma_alarm of kind credit_unfulfillable): that payment needs an authorized refund or support disposition, since gamma itself cannot be refunded on chain. Retain financial history; do not recreate the network, grant Pro, or credit another account from the local row."
			common.verify = "No intent is made or charged for a deleted owner (none open, no credit_unfulfillable alarm), and every affected deleted owner has a documented disposition. On a build with 57f98311f a deleted owner's paid term may stay in this aggregate until it expires; alert disappearance from natural expiry alone is not causal closure."
		}
	case "solana_unfulfilled":
		if target != "no_intent" && target != "underpaid" {
			return finding{}, fmt.Errorf("payment failures returned an unknown Solana reason")
		}
		common.class = "payment-solana-unfulfilled"
		common.symptom = fmt.Sprintf("%d received Solana payment(s) remain unfulfilled with reason %s", count, target)
		common.mechanism = "Helius delivered a confirmed transfer but the server could not match a live intent or the received amount was below the quoted amount. The webhook was acknowledged, so the durable row is the only bounded recovery source. A Shopify order paid with Solana Pay that its order record verifies is recorded as the order's payment instead (solana_shopify_order_payment) and never lands here; one no order verifies does, with why in its match note."
		common.action = "Validate the on-chain transfer and intent lookup through the supported reconciliation path. Credit only an exactly matched, sufficiently funded payment; otherwise route the durable row for an authorized refund/support decision. Once the owner has sent the coins back on the customer's request, record it with bringyourctl crypto return --usdc-tx: the row keeps the returned reason, which no alert counts. Never delete it to clear the alert."
		common.verify = "Every valid transfer is credited idempotently or receives a documented authorized resolution (a return is recorded by bringyourctl crypto return), the durable row clears through the supported path, and no duplicate grant is created."
	case "refund_unmatched":
		if target != "stripe" {
			return finding{}, fmt.Errorf("payment failures returned an unknown unmatched-refund store")
		}
		common.class = "payment-refund-unmatched"
		common.symptom = fmt.Sprintf("%d Stripe refund or dispute event(s) could not be mapped to a granted purchase in 24 hours", count)
		common.mechanism = "The processor withdrew or disputed funds, but the webhook could not find the idempotency ledger or purchase record that names what entitlement/data should be clawed back. Guessing would affect the wrong account."
		common.action = "Correlate the processor object with the immutable Stripe invoice/data-pack ledger using privileged tooling, repair the missing identity link, and apply the normal idempotent clawback. Do not guess from email or manually edit balances."
		common.verify = "Each unmatched event has an authorized resolution, future refunds resolve through immutable IDs, and the 24-hour aggregate returns to zero without duplicate clawback."
	case "second_subscription":
		if target != "stripe" {
			return finding{}, fmt.Errorf("payment failures returned an unknown second-subscription store")
		}
		common.tier = tierWarn
		common.class = "payment-second-subscription"
		common.symptom = fmt.Sprintf("%d free trial(s) of a card subscription started beside another card subscription of the same account, in 24 hours", count)
		common.mechanism = "The customer will pay two card plans that renew. A checkout is refused while another card subscription bills the account, but only when it is made, so two checkouts opened before either was finished can both be. The credit of the second one's first invoice finds the first (controller stripeRecordSecondSubscriptionInTx), credits the trial and records this. A second one that is paid records nothing: its days start after the other's, whose renewal is turned off."
		common.context = "The durable event (payment_reconciliation_event, store=stripe, action=second_subscription, evidence=the new subscription's first invoice) carries the new subscription and the market of the other one. Written once per invoice; a renewal or a plan switch writes none. A subscription that was canceled at once, with days left, is counted as the other one too. The count is distinct invoices."
		common.baseline = "An account is billed by one recurring subscription at a time."
		common.action = "Read at Stripe whether the other subscription still bills; if it was canceled, nothing is left to do. Bring each other one to the owner, who decides with the customer which subscription stays: the other is canceled where it was bought, and its unused payment is refunded only on the owner's go. Nothing is refunded or canceled by itself. If they come in number, check that the checkout's refusal (stripeNewSubscriptionRefusal) still runs."
		common.verify = "Each account has one subscription that renews, with the second payment refunded or kept by a documented decision. The 24-hour count can remain until its window expires; aging out does not prove disposition."
	case "other_renewal_left_on":
		switch target {
		case "stripe", "google", "gamma", "apple":
		default:
			return finding{}, fmt.Errorf("payment failures returned an unknown other-renewal store")
		}
		common.tier = tierWarn
		common.class = "payment-other-renewal-left-on"
		common.symptom = fmt.Sprintf("%d plan(s) at %s could not be read, turned off or given their next charge for an hour after a plan was credited beside another one, in 24 hours", count, target)
		common.mechanism = "A plan is credited beside a plan that renews, and a task then turns that renewal off (controller TurnOffOtherRenewals). A card plan credited beside days already paid for starts after them, and a task moves its next charge at Stripe to the end of its own period (controller MoveStripeRenewal). The store refused or did not answer every attempt of the first hour, so it may charge the customer again, or too early."
		common.context = "The durable event (payment_reconciliation_event, action=other_renewal_left_on, evidence=the network and the credit's day) is written once per day and store. The task goes on, at least hourly. urnetwork_crypto_pay_other_renewals_total counts the attempts by store and outcome. A plan in the App Store that only the customer can cancel records nothing."
		common.baseline = "Every plan the server can turn off is off, and every charge it moves is moved, within minutes of the payment."
		common.action = "Read the task's log lines ([cryptopay]could not turn off, could not read; [stripe]could not move the next charge) for the store's answer: a revoked key, a missing permission or an outage. Repair that; the next attempt does it. If the store has charged the customer meanwhile, bring it to the owner. Nothing is refunded by itself."
		common.verify = "The task's next run logs that it turned the renewal off, and the count of new events stops. The 24-hour count can remain until its window expires."
	case "credit_unfulfillable":
		if target == "gift" {
			// the gift store's only credit_unfulfillable record: a gift order's
			// Checkout payment that did not match its order
			common.tier = tierWarn
			common.class = "payment-gift-mismatch"
			common.symptom = fmt.Sprintf("%d gift order payment(s) did not match their order's amount or currency and were not fulfilled, in 24 hours", count)
			common.mechanism = "A gift order's Checkout session charges the order's total in usd, with adaptive pricing off, and the Stripe webhook fulfils a gift order only when the completed session paid exactly that amount in usd (controller/gift_checkout_controller.go). A session that paid another amount or currency fulfilled nothing: no codes, cards or emails, so the buyer paid and has nothing yet. The webhook recorded it once per session (store=gift, action=credit_unfulfillable, reason gift_payment_mismatch) and acknowledged Stripe. The session never asks for another amount or currency, so each one is a change in how Checkout priced the session or a defect, not a buyer's mistake."
			common.context = "The durable event (payment_reconciliation_event, store=gift, action=credit_unfulfillable, evidence=the Checkout session id) carries the gift order, the amount and currency paid and the order's total in cents. The count is distinct sessions."
			common.baseline = "Every completed gift Checkout session pays its order's total in usd and is fulfilled once."
			common.action = "An operator settles each payment with its buyer. Compare the session in the Stripe dashboard with its gift order, then refund the payment in Stripe (the refund webhook marks the unfulfilled order refunded) and let the buyer order again, or record another disposition with the owner's go. Find why Checkout charged another amount or currency and fix it before more gift sessions are made. Never fulfil an order from this record alone, and never make or edit codes by hand."
			common.verify = "Each recorded session has a refund or a documented disposition, new gift sessions pay their order's total in usd and are fulfilled, and no new gift_payment_mismatch record appears. The 24-hour count can remain until its window expires; aging out does not prove disposition."
			break
		}
		if !map[string]bool{"apple": true, "google": true, "stripe": true}[target] {
			return finding{}, fmt.Errorf("payment failures returned an unknown unfulfillable-credit store")
		}
		common.tier = tierWarn
		common.class = "payment-credit-unfulfillable"
		if target != "stripe" {
			storeName := map[string]string{"apple": "App Store", "google": "Google Play"}[target]
			common.symptom = fmt.Sprintf("%d paid %s purchase(s) were not credited because no live account can be credited for them, in 24 hours", count, storeName)
			common.mechanism = "The store confirmed a paid purchase that names no live network: an App Store transaction with no appAccountToken and no offer-code binding, or a token naming a deleted network; a Play purchase with no account identifiers and no binding, an account link naming a deleted network, or a purchase bound to a different network than the one it renewed for. The server credits nobody on a guess; the notification webhook or the payment reconciler recorded the purchase once. A purchase the app later binds and credits (an offer or promo code) drops out of this count. Family-shared App Store transactions are not the customer's own purchase and are not recorded."
			common.context = "The durable event (payment_reconciliation_event, store=apple or google, action=credit_unfulfillable, evidence=transaction id or purchase token) carries the reason (destination_unresolved, destination_deleted, bound_to_another_network, or credit_unknown_before_ledger for a plan that a restore moved to another account while nothing tells whether its period was ever credited), product and dates; Play events carry the order id on the customer's receipt. The count is distinct purchases."
			common.action = "Match the purchase to its payer with authorized store tooling (App Store Connect order lookup, Play Console order id) and the support thread. For a verified owner, have the customer restore or re-verify the purchase from the app while signed in to that network, or refund it in the store. For credit_unknown_before_ledger the account is known and another restore changes nothing: look up whether the period was ever credited, on this account or the one it moved from (the subscription_moved event names it), and only if it never was, grant the days that are left with bringyourctl upgrade-plan --given-back. Never credit a network on an email or name match, and never edit balances by hand."
			common.verify = "Each recorded purchase is credited once through its store ledger after the owner restores it, or has a documented refund or support disposition; for credit_unknown_before_ledger that is the lookup and, where due, the one grant by hand. The aggregate can remain until its 24-hour window expires; aging out does not prove disposition."
			break
		}
		common.symptom = fmt.Sprintf("%d paid Stripe invoice(s) were not credited because they name no live account, in 24 hours", count)
		common.mechanism = "invoice.paid resolves the account only from the subscription's network_id metadata or the checkout session's client_reference_id. The customer-email fallback is removed (UPGRADE.md S11). After complete authority reads find neither destination, the webhook durably records destination_unresolved with leg=webhook before acknowledging delivery. Reconciliation also records unresolved destinations, or destination_deleted when the named network is absent under the credit lifecycle lock, or credit_error for an invoice whose credit failed on every pass of its bounded retry (about a day of hourly runs), with the last error. This aggregate does not distinguish those reasons, establish account deletion, or prove a provider failure."
		common.context = "The durable event (payment_reconciliation_event, store=stripe, action=credit_unfulfillable, evidence=invoice id) retains the payment for support. Unresolved-webhook details carry the subscription, customer, customer email, amount and paid period. The count is distinct invoices; the webhook and the reconciler may both record one. The complete unresolved-webhook tuple belongs to this WARN; malformed records remain a separate §2.21 PAGE."
		common.action = "Using authorized read-only provider tooling and payment/support evidence, establish which account paid. For a verified mapping, set network_id metadata on the Stripe subscription, then resend the invoice.paid event from the Stripe dashboard so the ordinary ledger-gated credit runs; future renewals then resolve by metadata. Otherwise record an authorized refund or support disposition. Email alone is not safe write authority; never edit balances by hand."
		common.verify = "Each invoice is either credited once through the stripe_invoice ledger after its metadata repair or has a documented refund/support disposition, without a duplicate credit. The audit aggregate can remain until its 24-hour window expires; neither aging out nor a fresh reconciliation watermark proves disposition."
	case "crypto_sanctions_hold":
		if !paymentFailuresCryptoAssets[target] {
			return finding{}, fmt.Errorf("payment failures returned an unknown crypto asset")
		}
		common.class = "crypto-sanctions-hold"
		common.symptom = fmt.Sprintf("%d %s crypto invoice payment(s) are held because a sender is on OFAC's sanctioned addresses", count, target)
		common.mechanism = "Before a TAO, Bitcoin, ETH or SOL credit the scanner screens every sender the chain names against the newest config/all/crypto table (cryptosanctions.Match, BTCPAY.md §17.3, §17.5). A match moved the payment's receipts to review (sanctions_hold); nothing was credited, and the buyer sees only \"screening\"."
		common.action = "Do not credit and do not refund. Bring the invoice (bringyourctl crypto show) to the owner and counsel, who decide. Only a hold they cleared is credited, with bringyourctl crypto credit --sanctions-cleared, or returned, recorded with bringyourctl crypto return --sanctions-cleared once the owner has sent it; never move funds out of Coinbase for it without their go."
		common.verify = "Each held invoice has the owner's and counsel's documented disposition; a cleared one is credited once; the receipts leave review only through the operator tools."
	case "crypto_screening_unavailable":
		if !paymentFailuresCryptoAssets[target] {
			return finding{}, fmt.Errorf("payment failures returned an unknown crypto asset")
		}
		common.class = "crypto-screening-unavailable"
		common.symptom = fmt.Sprintf("%d %s crypto invoice payment(s) are held because their senders could not be screened", count, target)
		common.mechanism = "The sanctions table could not be read (no config/all/crypto/<release>/ table, or one that fails verification), or a sender's address cannot be read on its chain (a Bitcoin input with no address). The scanner never credits unscreened: the receipts are in review (screening_unavailable) and screened again each scan."
		common.action = "Check the deployed config/all/crypto/<release>/ table and the release's cryptoctl run (build/all/run.sh); restore the table rather than crediting by hand. A payment the table cannot screen at all (an unnamed input) goes to the owner, who may credit it with bringyourctl crypto credit after review."
		common.verify = "Once the table reads, the held payments screen clean and are credited by the scanner, or become sanctions_hold; the aggregate returns to zero."
	case "crypto_payment_held":
		if !paymentFailuresCryptoAssets[target] {
			return finding{}, fmt.Errorf("payment failures returned an unknown crypto asset")
		}
		common.tier = tierWarn
		common.class = "crypto-payment-held"
		common.symptom = fmt.Sprintf("%d %s crypto invoice payment(s) wait for an operator", count, target)
		common.mechanism = "A TAO transfer of a shape the rail does not credit by itself (a batch, a proxy or multisig call, an EVM precompile send, a stake transfer: transfer_shape), or a payment to a coin's one shared deposit address whose amount no open invoice was quoted (amount_unmatched). Coinbase publishes nothing on which TAO transfer shapes it credits."
		common.action = "Confirm in our Coinbase account that the funds arrived as the coin, then credit the invoice with bringyourctl crypto credit, or return the coins on the customer's request and the owner's go and record it with bringyourctl crypto return. Never credit on the chain's word alone for these shapes."
		common.verify = "Each held invoice is credited once or has a documented refund; the aggregate returns to zero."
	case "crypto_scanner_stalled":
		if !paymentFailuresCryptoAssets[target] {
			return finding{}, fmt.Errorf("payment failures returned an unknown crypto asset")
		}
		common.class = "crypto-scanner-stalled"
		common.symptom = fmt.Sprintf("the %s payment scanner has not completed a scan for %d minutes", target, oldestAge/60)
		common.mechanism = "The coin's scan chain fails every run (its chain source is down, refuses the key, lags or pauses on a runtime it cannot read, or its vault file is gone; for Bitcoin also a chain that changed below every block its scanner keeps, a reorg deeper than 24 blocks or a source on another chain): the coin is listed as unavailable, and payments to its open invoices are not read until it recovers. crypto_scan_cursor.last_error holds the reason."
		common.action = "Read crypto_scan_cursor.last_error for the coin and the taskworker log ([cryptopay]). Restore the chain source (Alchemy, Helius, snow's Finney node, the wallet daemon) or its vault file. For TAO on a new runtime, check that the reader decodes it before forcing anything. For a Bitcoin reorg deeper than the kept chain, check the chain on a second source first, then clear crypto_scan_cursor.recent_blocks for btc: the scan reads its reorg window again from the cursor. Never point the scanner at an older block range."
		common.verify = "The scanner succeeds again, the coin is listed as available, and payments made while it was down are credited from the chain."
	case "crypto_received_uncredited":
		if !paymentFailuresCryptoAssets[target] {
			return finding{}, fmt.Errorf("payment failures returned an unknown crypto asset")
		}
		common.class = "payment-received-uncredited"
		common.symptom = fmt.Sprintf("%d received %s payment(s) were never credited; the oldest arrived %d minutes ago", count, target, oldestAge/60)
		common.mechanism = fmt.Sprintf("The scanner recorded the payment (crypto_payment_receipt) but no credit consumed it: it is still in the mempool or below its credit depth past the probe's pending age after it was first seen, or its credit failed %d times in a row and it is held as credit_failed. The customer paid and has no Pro or data, and nothing else pages: the scanner itself is succeeding (crypto-scanner-stalled is clear for a stall).", model.CryptoPaymentCreditFailureLimit)
		common.context = "urnetwork_subscription_payments_uncredited{rail} on the subscriptions dashboard counts every received payment not credited after 30 minutes, held ones included; this kind is the part the rail should have credited by itself."
		common.action = "Read the taskworker log ([cryptopay]) for the invoice's credit errors and the receipt's state with bringyourctl crypto show. Fix the credit's cause (the database, a deleted network, the coin's config); the scanner credits it on its next scan once its cause is gone. A credit_failed receipt is credited with bringyourctl crypto credit after review. Never credit a payment twice, and never move funds out for it without the owner's go."
		common.verify = "Each payment is credited once (its receipt credited, the invoice's Pro or data granted), or has a documented disposition, and the aggregate returns to zero."
	case "crypto_received_held":
		if !paymentFailuresCryptoAssets[target] {
			return finding{}, fmt.Errorf("payment failures returned an unknown crypto asset")
		}
		common.tier = tierWarn
		common.class = "payment-received-held"
		common.symptom = fmt.Sprintf("%d received %s payment(s) are held uncredited for an operator or the customer; the oldest arrived %d minutes ago", count, target, oldestAge/60)
		common.mechanism = "The scanner held the payment for review instead of crediting it: short of its invoice at expiry (underpaid), late and short (late_underpaid), a second payment of a paid invoice (extra), a payment to an address no invoice was given (unknown_address), a payment to a voided invoice (voided), a credited payment that left the chain (orphaned), a late payment the rules would credit to an invoice past the retention unlink, whose network or gift order is forgotten (unlinked), or a sanctions or shape hold that names no invoice. A gift order's invoice that received a payment within its 30 days is not unlinked while that payment is unresolved, so a gift invoice reads unlinked only for a payment first seen after its unlink. The BTC, ETH, SOL and TAO scanners record a payment to any address an invoice was ever given, however old. The customer may have paid and have no Pro, and no other alert names these."
		common.context = "Crypto returns are held until the customer asks for one (owner, 2026-11-11); a held payment is never returned or offered back unprompted. urnetwork_subscription_payments_uncredited{rail} on the subscriptions dashboard shows the same backlog with the payments the rail still credits by itself."
		common.action = "Look the invoice up with bringyourctl crypto show and match it to its support thread. Credit a payment that covers what the customer bought with bringyourctl crypto credit after review, or keep it for the customer's request with a documented disposition. A gift invoice stays linked to its order while its payment is held, so crediting it delivers the order's cards at any age. Once the owner has sent a payment's coins back on the customer's request, record it with bringyourctl crypto return: the receipt is returned, which no alert or gauge counts, and the next retention unlink forgets a gift order it held; void an invoice whose payment is given up (bringyourctl crypto void). An unlinked invoice cannot be credited by the tool: grant or deliver by hand. Never credit on an address or amount match alone, and never return funds without the customer's request and the owner's go."
		common.verify = "Each held payment is credited once or has a documented disposition, and the aggregate returns to zero; a payment kept for the customer's request stays visible here."
	default:
		return finding{}, fmt.Errorf("payment failures returned an unknown kind")
	}
	return common, nil
}
