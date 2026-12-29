package model

// Storage for the hourly payment reconciliation task (UPGRADE.md §8): the
// audit-event trail, the per-store listing watermark, and the read/repair
// helpers the reconcilers share. The crediting itself never lives here -- the
// reconcilers credit through the same idempotent controller paths the webhooks
// use.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/urnetwork/server"
)

// The reconciliation audit actions. Every run writes at least a heartbeat;
// every repair, skip, terminal exception, and per-object failure is its own
// row. A dry run (bringyourctl payments reconcile --dry-run) records the
// would_ forms instead of repairing; non-mutating terminal observations keep
// their action. Both carry the same bounded evidence/details as the real pass
// and are tagged dry_run = true.
const (
	PaymentReconcileActionCredited               = "credited"
	PaymentReconcileActionEnded                  = "ended"
	PaymentReconcileActionWouldCredit            = "would_credit"
	PaymentReconcileActionWouldEnd               = "would_end"
	PaymentReconcileActionEntitlementRepaired    = "entitlement_repaired"
	PaymentReconcileActionWouldRepairEntitlement = "would_repair_entitlement"
	PaymentReconcileActionSkippedStore           = "skipped_store"
	PaymentReconcileActionHeartbeat              = "heartbeat"
	PaymentReconcileActionError                  = "error"
	// Stripe listed a paid invoice whose destination is deleted or unresolved
	// after complete authority reads. This is a durable operator-disposition
	// event, not a provider/listing error and not a successful credit.
	PaymentReconcileActionCreditUnfulfillable = "credit_unfulfillable"
	// A Team contract another live contract already serves. Its subscription id
	// stays rejected across invoice retries, cancellation and future purchases.
	PaymentReconcileActionDuplicateTeamSubscription = "duplicate_team_subscription"
	PaymentReconcileActionDuplicateTeamStopped      = "duplicate_team_stopped"
	// The store said it does not know the store object a renewal names (the
	// App Store's TransactionIdNotFoundError in every environment the
	// deployment accepts) through the reconciler's whole bounded retry. A
	// durable operator disposition, written once per store object like
	// credit_unfulfillable: nothing is credited or ended from it, the store is
	// still asked every run, and the object no longer counts as a store error.
	PaymentReconcileActionUnknownToStore = "unknown_to_store"
	// A card gift order's Stripe Checkout session expired unpaid
	// (controller/payment_reconcile_gift.go). Nothing was paid, so nothing is
	// fulfilled, and the session can never be paid: the reconciler stops
	// reading it (ListPendingStripeGiftOrdersInConn). The order stays pending,
	// as an abandoned order of every rail does. Evidence is the session;
	// written once per session, under store stripe. Not an alarm: most are
	// checkouts the buyer left.
	PaymentReconcileActionCheckoutExpired = "checkout_expired"
	// A Google Play data plan with a data window open had no renewal poll
	// pending, and its poll was scheduled again at the expiry Play reports
	// (controller reconcilePlayDataPlans). A data plan writes no renewal row,
	// so nothing else checks it: its poll and its notifications are all that
	// credit its renewals. Evidence is the purchase token. The dry run records
	// would_rearm_poll.
	PaymentReconcileActionPollRearmed    = "poll_rearmed"
	PaymentReconcileActionWouldRearmPoll = "would_rearm_poll"
)

// Webhook-written operator events (UPGRADE.md §2 S7/S11) that join the
// reconciler's audit stream. Their run_id is a fresh provenance id, not a
// reconcile run: the store's REAL-TIME refund/revocation handlers write these
// as they happen. (The stripe invoice.paid webhook also writes
// credit_unfulfillable, above, for a paid invoice that names no network.)
const (
	// a store refund clawed back (or tried to claw back) what it granted
	PaymentReconcileActionRefunded = "refunded"
	// a dispute was opened -- the funds are withdrawn, treated like a refund
	PaymentReconcileActionDisputed = "disputed"
	// a dispute closed in our favor -- the funds are back. details say whether
	// the window its clawback cut was restored, and if not, why, and which
	// path found the close (source: the webhook, or the reconcile's
	// won-dispute pass when the webhook was missed)
	PaymentReconcileActionDisputeWon = "dispute_won"
	// The payment reconciliation's won-dispute pass read a clawed-back
	// dispute's close that gives nothing back (lost, or another terminal
	// status that is not won): the clawback stands. Evidence is the dispute;
	// details carry its status and charge. Written once per dispute
	// (controller payment_reconcile_stripe_dispute_won.go), so the pass reads
	// it no more (model.ListStripeDisputeClawbacksAwaitingCloseInConn).
	PaymentReconcileActionDisputeClosed = "dispute_closed"
	// A dry run of the won-dispute pass read a clawed-back dispute won and
	// would give back what its clawback took; nothing was written.
	PaymentReconcileActionWouldRestore = "would_restore"
	// The server canceled the subscription of a card payment that went back
	// whole and ended its plan (controller stripe_refund_cancel.go), or found it
	// canceled. Evidence is the subscription; written once per subscription.
	PaymentReconcileActionSubscriptionCanceled = "subscription_canceled"
	// a store revoked an entitlement (Apple REFUND/REVOKE, Play
	// SUBSCRIPTION_REVOKED) and the entitlement was ended
	PaymentReconcileActionRevoked = "revoked"
	// a refund/dispute whose charge could not be mapped to anything we
	// granted: recorded for the operator instead of guessing what to claw
	PaymentReconcileActionRefundUnmatched = "refund_unmatched"
	// X402Purchase settled the payment (the money moved) and the grant failed
	// (S9). Evidence is the settle transaction; details carry what was bought.
	// The reconciler retries the idempotent grant until a resolving event
	// (credited, already_credited or credit_unfulfillable) with the same
	// evidence exists.
	PaymentReconcileActionSettledNotGranted = "settled_not_granted"
	// the reconciler found a settled_not_granted or settlement_pending
	// transaction already granted (an agent retry got there first): resolved
	// without a new credit
	PaymentReconcileActionAlreadyCredited = "already_credited"
	// X402Purchase's settlement came back settlement_pending twice: the
	// facilitator broadcast the transaction and could not confirm it, so it
	// may still move the money (x402 v2 spec §9). Nothing was granted.
	// Evidence is the broadcast transaction; details carry what was bought.
	// The reconciler reads the transaction on its chain
	// (controller/payment_reconcile_x402_pending.go) until a resolving event
	// (credited, already_credited, credit_unfulfillable or settlement_failed)
	// with the same evidence exists: it grants a transaction the chain
	// confirms, through the same idempotent grant as settled_not_granted, and
	// records one the chain never shows for support (credit_unfulfillable,
	// reason settlement_unconfirmed).
	PaymentReconcileActionSettlementPending = "settlement_pending"
	// The chain finalized a settlement_pending transaction as failed: the
	// money did not move and nothing is granted. Written by the reconciler;
	// resolves the settlement_pending event with the same evidence.
	PaymentReconcileActionSettlementFailed = "settlement_failed"
	// A Stripe checkout paid with a delayed method (a bank debit or transfer)
	// completed, and its payment failed afterwards
	// (checkout.session.async_payment_failed). Nothing was fulfilled: a
	// checkout fulfils only once its payment clears. Evidence is the checkout
	// session; written once per session, for support.
	PaymentReconcileActionPaymentFailed = "payment_failed"
	// A verified App Store restore moved a subscription whose account is
	// deleted, or is a guest that nobody can reach, to the restoring account
	// (apple_subscription_move_model.go). Evidence is the subscription's
	// original transaction id; network_id is the account it moved to, and
	// details name the account it moved from and which of the two it is, the
	// restored transaction and whether a paid window credited to that account
	// moved with it.
	PaymentReconcileActionSubscriptionMoved = "subscription_moved"
	// Apple reversed a refund (REFUND_REVERSED), the way a won dispute gives
	// the money back (apple_refund_reversal_controller.go). Evidence is the
	// transaction; details say whether the paid window the refund ended came
	// back, and if not, why. Of a Team's payment it is written only when its
	// period runs again (team_store_model.go).
	PaymentReconcileActionRefundReversed = "refund_reversed"
	// A paid Stripe invoice was not credited because its payment went back
	// before its credit landed: the stripe_refund ledger holds a refund that
	// left none of the charge paid, or a dispute that withdrew the funds and
	// was not won, recorded as refund_unmatched (invoice_not_credited) because
	// nothing was credited yet. Evidence is the invoice; network_id is the
	// network the credit would have gone to, and details name the refund or
	// dispute. Written once per invoice by the credit path, for the webhook and
	// the reconciler alike (controller stripeCreditInvoicePaidInTx), for support.
	PaymentReconcileActionCreditWithheld = "credit_withheld"
	// A new Stripe subscription's free trial was credited while another one
	// covered the network, so the customer will pay twice. The checkout
	// refuses that when it is made, but two checkouts opened before either was
	// finished can both be. One that is paid records nothing: the other's renewal
	// is turned off. Evidence is the new subscription's first invoice;
	// network_id is the network; details name the new subscription and the
	// market of the other one. Written once per invoice by the credit
	// (controller stripeCreditInvoicePaidInTx). Nothing is refunded or canceled:
	// an operator settles it with the customer.
	PaymentReconcileActionSecondSubscription = "second_subscription"
	// PaymentReconcileActionOtherRenewalLeftOn: a plan was credited while a
	// Stripe, Google Play or Gamma plan of the network renewed, and the server
	// could not turn that renewal off for an hour, or could not move a new card
	// plan's next charge after the days it paid for, so the customer may be
	// charged again. Evidence is the network and the day of the credit; written
	// once per day and store (controller TurnOffOtherRenewals,
	// MoveStripeRenewal), which goes on trying.
	PaymentReconcileActionOtherRenewalLeftOn = "other_renewal_left_on"
)

// PaymentReconcileStoreAll is the store label for run-level rows (heartbeat).
const PaymentReconcileStoreAll = "all"

// PaymentReconcileStores are the stores the hourly payment reconciliation
// passes over, in the order it does, each with its own leg and watermark
// (controller/payment_reconcile_controller.go, which a test holds to this
// list). The payment monitor expects a fresh watermark from each and accepts
// a repair from each (monitor/signal_payment_reconciliation.go). gamma has no
// leg.
var PaymentReconcileStores = []string{
	SubscriptionMarketStripe,
	SubscriptionMarketApple,
	SubscriptionMarketGoogle,
	SubscriptionMarketSolana,
	SubscriptionMarketX402,
	SubscriptionMarketMonero,
	SubscriptionMarketZcash,
	SubscriptionMarketBittensor,
	SubscriptionMarketBitcoin,
	SubscriptionMarketEthereum,
}

type PaymentReconciliationEvent struct {
	EventId   server.Id
	RunId     server.Id
	Store     string
	NetworkId *server.Id
	Action    string
	// the store-object id the action acted on (invoice id, transaction id,
	// purchase token, tx signature); "" for run-level rows
	Evidence string
	// free-form context, stored as json
	Details map[string]any
	// true on every event a dry-run pass writes (including its heartbeat and
	// error rows), so operator queries over real repairs exclude dry runs by
	// the column's default false
	DryRun    bool
	EventTime time.Time
}

// AddPaymentReconciliationEvent appends one audit row. The audit trail must
// never turn a completed repair into a failed run, so callers log-and-continue
// on error rather than aborting. A failed insert rolls back this audit-only
// transaction and is returned as the error; it used to go on to a commit that
// postgres rolled back, which raised past the callers instead.
func AddPaymentReconciliationEvent(
	ctx context.Context,
	event *PaymentReconciliationEvent,
) (err error) {
	return AddPaymentReconciliationEventInConn(nil, ctx, event)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func AddPaymentReconciliationEventInConn(connOwner server.PgConn,
	ctx context.Context,
	event *PaymentReconciliationEvent,
) (err error) {
	server.HandleError(func() {
		server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
			server.Raise(AddPaymentReconciliationEventInTx(tx, ctx, event))
		})
	}, func(handledErr error) {
		err = handledErr
	})
	return
}

// AddPaymentReconciliationEventInTx is AddPaymentReconciliationEvent inside a
// caller-owned tx -- used by the refund/revocation webhook handlers so the
// operator event commits (or rolls back) atomically with the clawback and its
// idempotency-ledger row. A failed insert raises, which ends the caller's
// transaction at once with its own error, so the error result is always nil.
func AddPaymentReconciliationEventInTx(
	tx server.PgTx,
	ctx context.Context,
	event *PaymentReconciliationEvent,
) (err error) {
	var detailsJson *string
	if 0 < len(event.Details) {
		if detailsBytes, jsonErr := json.Marshal(event.Details); jsonErr == nil {
			details := string(detailsBytes)
			detailsJson = &details
		}
	}
	var evidence *string
	if event.Evidence != "" {
		evidence = &event.Evidence
	}

	event.EventId = server.NewId()
	event.EventTime = server.NowUtc()

	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO payment_reconciliation_event
		(event_id, run_id, store, network_id, action, evidence, details, dry_run, event_time)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		`,
		event.EventId,
		event.RunId,
		event.Store,
		event.NetworkId,
		event.Action,
		evidence,
		detailsJson,
		event.DryRun,
		event.EventTime,
	))
	return nil
}

// AddPaymentReconciliationEventOnce appends the event unless a non-dry-run row
// with the same store, action and evidence already exists. added is false when
// one does. Webhook redeliveries use this so one store object is one support
// row; two concurrent first deliveries can still both append, which is
// harmless (readers count distinct evidence). A failed statement rolls back
// the transaction and is returned as the error, like
// AddPaymentReconciliationEvent.
func AddPaymentReconciliationEventOnce(
	ctx context.Context,
	event *PaymentReconciliationEvent,
) (added bool, err error) {
	return AddPaymentReconciliationEventOnceInConn(nil, ctx, event)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func AddPaymentReconciliationEventOnceInConn(connOwner server.PgConn,
	ctx context.Context,
	event *PaymentReconciliationEvent,
) (added bool, err error) {
	server.HandleError(func() {
		server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
			added = AddPaymentReconciliationEventOnceInTx(tx, ctx, event)
		})
	}, func(handledErr error) {
		added = false
		err = handledErr
	})
	return
}

// AddPaymentReconciliationEventOnceInTx is AddPaymentReconciliationEventOnce
// inside a caller-owned tx, so the event commits (or rolls back) with the
// caller's writes. A failed statement raises and ends the caller's
// transaction.
func AddPaymentReconciliationEventOnceInTx(
	tx server.PgTx,
	ctx context.Context,
	event *PaymentReconciliationEvent,
) (added bool) {
	result, queryErr := tx.Query(
		ctx,
		`
		SELECT 1 FROM payment_reconciliation_event
		WHERE store = $1
		  AND action = $2
		  AND evidence = $3
		  AND NOT dry_run
		LIMIT 1
		`,
		event.Store,
		event.Action,
		event.Evidence,
	)
	exists := false
	server.WithPgResult(result, queryErr, func() {
		exists = result.Next()
	})
	if exists {
		return false
	}
	server.Raise(AddPaymentReconciliationEventInTx(tx, ctx, event))
	return true
}

// GetPaymentReconcileUnknownToStore reads the bounded-retry state of a store
// object the store says it does not know: whether its unknown_to_store
// disposition is recorded, and in how many distinct runs since `since` it got
// an error event whose details carry reason. Only real (non-dry-run) rows
// count, so a dry run never spends or stands in for a real run's retry.
func GetPaymentReconcileUnknownToStore(
	ctx context.Context,
	store string,
	evidence string,
	reason string,
	since time.Time,
) (recorded bool, errorRuns int) {
	return GetPaymentReconcileUnknownToStoreInConn(nil, ctx, store, evidence, reason, since)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetPaymentReconcileUnknownToStoreInConn(connOwner server.PgConn,
	ctx context.Context,
	store string,
	evidence string,
	reason string,
	since time.Time,
) (recorded bool, errorRuns int) {
	return GetPaymentReconcileRetryInConn(
		connOwner,
		ctx,
		store,
		evidence,
		PaymentReconcileActionUnknownToStore,
		reason,
		since,
	)
}

// GetPaymentReconcileRetryInConn reads the bounded-retry state of a store
// object whose reconcile step keeps failing: whether its terminal disposition
// (an event of action disposition, whatever its details) is recorded, and in
// how many distinct runs since `since` it got an error event whose details
// carry reason. Only real (non-dry-run) rows count, so a dry run never spends
// or stands in for a real run's retry.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetPaymentReconcileRetryInConn(connOwner server.PgConn,
	ctx context.Context,
	store string,
	evidence string,
	disposition string,
	reason string,
	since time.Time,
) (recorded bool, errorRuns int) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				EXISTS (
					SELECT 1 FROM payment_reconciliation_event
					WHERE store = $1
					  AND action = $2
					  AND evidence = $3
					  AND NOT dry_run
				),
				(
					SELECT count(DISTINCT run_id) FROM payment_reconciliation_event
					WHERE store = $1
					  AND action = $4
					  AND evidence = $3
					  AND NOT dry_run
					  AND $5 <= event_time
					  AND details::jsonb ->> 'reason' = $6
				)
			`,
			store,
			disposition,
			evidence,
			PaymentReconcileActionError,
			since,
			reason,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&recorded, &errorRuns))
			}
		})
	})
	return
}

// The actions that resolve a settled_not_granted event with the same
// evidence: the grant landed (credited, or already_credited when an agent
// retry got there first), or no live network can take it
// (credit_unfulfillable).
var paymentReconcileSettledNotGrantedResolvingActions = []string{
	PaymentReconcileActionCredited,
	PaymentReconcileActionAlreadyCredited,
	PaymentReconcileActionCreditUnfulfillable,
}

// The actions that resolve a settlement_pending event with the same
// evidence: those of settled_not_granted (credit_unfulfillable also records
// a transaction the chain never showed, for support), and settlement_failed.
var paymentReconcileSettlementPendingResolvingActions = append(
	append([]string{}, paymentReconcileSettledNotGrantedResolvingActions...),
	PaymentReconcileActionSettlementFailed,
)

// The actions that resolve a settled_not_granted event, a new slice on every
// call.
func PaymentReconcileSettledNotGrantedResolvingActions() []string {
	return append([]string(nil), paymentReconcileSettledNotGrantedResolvingActions...)
}

// The actions that resolve a settlement_pending event, a new slice on every
// call.
func PaymentReconcileSettlementPendingResolvingActions() []string {
	return append([]string(nil), paymentReconcileSettlementPendingResolvingActions...)
}

// GetUnresolvedSettledNotGrantedEvents reads the store's settled_not_granted
// events that no real (non-dry-run) credited, already_credited or
// credit_unfulfillable event with the same evidence resolves yet, one per
// evidence (its first record), oldest first, bounded by limit. Events without
// evidence (no settle transaction to key a retry on) are left to the operator.
func GetUnresolvedSettledNotGrantedEvents(
	ctx context.Context,
	store string,
	limit int,
) []*PaymentReconciliationEvent {
	return GetUnresolvedSettledNotGrantedEventsInConn(nil, ctx, store, limit)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetUnresolvedSettledNotGrantedEventsInConn(connOwner server.PgConn,
	ctx context.Context,
	store string,
	limit int,
) []*PaymentReconciliationEvent {
	return getUnresolvedPaymentReconcileEventsInConn(
		connOwner,
		ctx,
		store,
		PaymentReconcileActionSettledNotGranted,
		paymentReconcileSettledNotGrantedResolvingActions,
		limit,
	)
}

// GetUnresolvedSettlementPendingEvents reads the store's settlement_pending
// events that no real (non-dry-run) resolving event
// (PaymentReconcileSettlementPendingResolvingActions) with the same evidence
// resolves yet, one per evidence (its first record, from whose time the
// reconciler counts its delay and its max age), oldest first, bounded by
// limit. Events without evidence (no transaction to read) are left to the
// operator.
func GetUnresolvedSettlementPendingEvents(
	ctx context.Context,
	store string,
	limit int,
) []*PaymentReconciliationEvent {
	return GetUnresolvedSettlementPendingEventsInConn(nil, ctx, store, limit)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetUnresolvedSettlementPendingEventsInConn(connOwner server.PgConn,
	ctx context.Context,
	store string,
	limit int,
) []*PaymentReconciliationEvent {
	return getUnresolvedPaymentReconcileEventsInConn(
		connOwner,
		ctx,
		store,
		PaymentReconcileActionSettlementPending,
		paymentReconcileSettlementPendingResolvingActions,
		limit,
	)
}

// The store's events of action that no real (non-dry-run) event of one of
// resolvingActions with the same evidence resolves yet, one per evidence (its
// first record), oldest first, bounded by limit. One statement on the
// caller's session, outside any transaction, whose reads are ranges of the
// (store, action, event_time) index.
func getUnresolvedPaymentReconcileEventsInConn(connOwner server.PgConn,
	ctx context.Context,
	store string,
	action string,
	resolvingActions []string,
	limit int,
) []*PaymentReconciliationEvent {
	events := []*PaymentReconciliationEvent{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT event_id, run_id, network_id, evidence, details, event_time
			FROM (
				SELECT DISTINCT ON (e.evidence)
					e.event_id, e.run_id, e.network_id, e.evidence, e.details, e.event_time
				FROM payment_reconciliation_event e
				WHERE e.store = $1
				  AND e.action = $2
				  AND e.evidence IS NOT NULL
				  AND NOT e.dry_run
				  AND NOT EXISTS (
					SELECT 1
					FROM payment_reconciliation_event r
					WHERE r.store = e.store
					  AND r.evidence = e.evidence
					  AND r.action = ANY($3::text[])
					  AND NOT r.dry_run
				  )
				ORDER BY e.evidence, e.event_time ASC, e.event_id ASC
			) unresolved
			ORDER BY event_time ASC, event_id ASC
			LIMIT $4
			`,
			store,
			action,
			resolvingActions,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				event := &PaymentReconciliationEvent{
					Store:  store,
					Action: action,
				}
				var detailsJson *string
				server.Raise(result.Scan(
					&event.EventId,
					&event.RunId,
					&event.NetworkId,
					&event.Evidence,
					&detailsJson,
					&event.EventTime,
				))
				if detailsJson != nil {
					json.Unmarshal([]byte(*detailsJson), &event.Details)
				}
				events = append(events, event)
			}
		})
	})
	return events
}

// GetPaymentReconciliationEvents reads one run's audit rows back, oldest first.
func GetPaymentReconciliationEvents(
	ctx context.Context,
	runId server.Id,
) []*PaymentReconciliationEvent {
	events := []*PaymentReconciliationEvent{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT event_id, store, network_id, action,
			       COALESCE(evidence, ''), details, dry_run, event_time
			FROM payment_reconciliation_event
			WHERE run_id = $1
			ORDER BY event_time ASC, event_id ASC
			`,
			runId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				event := &PaymentReconciliationEvent{
					RunId: runId,
				}
				var detailsJson *string
				server.Raise(result.Scan(
					&event.EventId,
					&event.Store,
					&event.NetworkId,
					&event.Action,
					&event.Evidence,
					&detailsJson,
					&event.DryRun,
					&event.EventTime,
				))
				if detailsJson != nil {
					json.Unmarshal([]byte(*detailsJson), &event.Details)
				}
				events = append(events, event)
			}
		})
	})
	return events
}

// GetPaymentReconcileWatermark returns the store's incremental-listing
// watermark. ok = false means the store has never completed a run.
func GetPaymentReconcileWatermark(
	ctx context.Context,
	store string,
) (watermarkTime time.Time, ok bool) {
	return GetPaymentReconcileWatermarkInConn(nil, ctx, store)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetPaymentReconcileWatermarkInConn(connOwner server.PgConn,
	ctx context.Context,
	store string,
) (watermarkTime time.Time, ok bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT watermark_time FROM payment_reconciliation_watermark
			WHERE store = $1
			`,
			store,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&watermarkTime))
				ok = true
			}
		})
	})
	return
}

// SetPaymentReconcileWatermark advances (upserts) the store's watermark. Only
// called after a store's reconcile pass completes without error, so a failed
// pass re-examines the same window next run.
func SetPaymentReconcileWatermark(
	ctx context.Context,
	store string,
	watermarkTime time.Time,
) (err error) {
	return SetPaymentReconcileWatermarkInConn(nil, ctx, store, watermarkTime)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func SetPaymentReconcileWatermarkInConn(connOwner server.PgConn,
	ctx context.Context,
	store string,
	watermarkTime time.Time,
) (err error) {
	// a failed statement raises, which ends the transaction at once; the error
	// result is always nil. Its error used to be assigned to the result while
	// the transaction went on to a commit that server.Tx retried for a minute.
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO payment_reconciliation_watermark (store, watermark_time, update_time)
			VALUES ($1, $2, $3)
			ON CONFLICT (store) DO UPDATE
			SET watermark_time = $2, update_time = $3
			`,
			store,
			watermarkTime,
			server.NowUtc(),
		))
	})
	return
}

// ReconcileSubscriptionRenewal is one subscription_renewal row as the
// reconcilers iterate it: enough to name the store object (purchase token /
// transaction id) and the entitlement window it bought.
type ReconcileSubscriptionRenewal struct {
	NetworkId     server.Id
	StartTime     time.Time
	EndTime       time.Time
	PurchaseToken string
	TransactionId string
	// the end of the period the row's payment or trial covers, without its
	// grace (SubscriptionRenewal.PaidEndTime); nil for a row written before the
	// column and for a billing grace hold
	PaidEndTime *time.Time
}

// RepairReconciledProEntitlement restores only the Pro metadata for an exact,
// currently active supporter-renewal window that a caller has independently
// confirmed against its authoritative payment provider. It never grants data
// or revenue: the repair is a zero-byte, zero-revenue Pro marker with the same
// window as the renewal. That exact window lets the existing end/revocation
// path retire the marker with the subscription it represents.
//
// The provider confirmation deliberately does not live in this model helper;
// callers must invoke it only from an adapter's authoritative-active branch.
// Inside the transaction the renewal identity and owning network are re-read
// and row-locked, so a deleted network, an ended/replaced renewal, or
// mismatched store evidence cannot be repaired from stale local state. An
// advisory lock plus a ReadCommitted post-lock recheck makes concurrent and
// repeated calls idempotent, while the row locks serialize lifecycle updates.
// In dryRun mode repaired means "would repair" and no balance or cache changes.
func RepairReconciledProEntitlement(
	ctx context.Context,
	market SubscriptionMarket,
	renewal *ReconcileSubscriptionRenewal,
	now time.Time,
	dryRun bool,
) (repaired bool, err error) {
	return RepairReconciledProEntitlementInConn(nil, ctx, market, renewal, now, dryRun)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func RepairReconciledProEntitlementInConn(connOwner server.PgConn,
	ctx context.Context,
	market SubscriptionMarket,
	renewal *ReconcileSubscriptionRenewal,
	now time.Time,
	dryRun bool,
) (repaired bool, err error) {
	if renewal == nil {
		return false, nil
	}

	lockKey := fmt.Sprintf(
		"payment-entitlement-repair:%s:%s:%d:%d",
		renewal.NetworkId,
		market,
		renewal.StartTime.UnixMicro(),
		renewal.EndTime.UnixMicro(),
	)
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		// Tx may retry this callback after a serialization failure. Never retain
		// the outcome of an aborted attempt in the outer return value.
		repaired = false
		if !dryRun {
			server.RaisePgResult(tx.Exec(
				ctx,
				`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
				lockKey,
			))
		}

		var renewalExists bool
		var entitlementExists bool
		result, queryErr := tx.Query(
			ctx,
			`
			SELECT
				EXISTS (
					SELECT 1
					FROM network
					INNER JOIN subscription_renewal renewal
						ON renewal.network_id = network.network_id
					WHERE network.network_id = $1
					  AND renewal.subscription_type = $2
					  AND renewal.market = $3
					  AND renewal.start_time = $4
					  AND renewal.end_time = $5
					  AND COALESCE(renewal.purchase_token, '') = $6
					  AND COALESCE(renewal.transaction_id, '') = $7
					  AND renewal.start_time <= $8
					  AND $8 < renewal.end_time
					FOR UPDATE OF network, renewal
				),
				EXISTS (
					SELECT 1
					FROM transfer_balance balance
					WHERE balance.network_id = $1
					  AND balance.start_time = $4
					  AND balance.end_time = $5
					  AND balance.pro
				)
			`,
			renewal.NetworkId,
			SubscriptionTypeSupporter,
			market,
			renewal.StartTime,
			renewal.EndTime,
			renewal.PurchaseToken,
			renewal.TransactionId,
			now,
		)
		server.WithPgResult(result, queryErr, func() {
			if result.Next() {
				server.Raise(result.Scan(&renewalExists, &entitlementExists))
			}
		})
		if !renewalExists || entitlementExists {
			return
		}

		repaired = true
		if dryRun {
			return
		}
		AddTransferBalanceInTx(ctx, tx, &TransferBalance{
			NetworkId:             renewal.NetworkId,
			StartTime:             renewal.StartTime,
			EndTime:               renewal.EndTime,
			StartBalanceByteCount: 0,
			NetRevenue:            0,
			SubsidyNetRevenue:     0,
			BalanceByteCount:      0,
			PurchaseToken:         renewal.PurchaseToken,
			Pro:                   true,
		})
	}, server.TxReadCommitted)

	if repaired && !dryRun {
		// The marker is committed. Refreshing earlier could publish a value from
		// an uncommitted transaction or leave a rolled-back repair cached.
		UpdateProNetworkInConn(connOwner, ctx, renewal.NetworkId)
	}
	return repaired, nil
}

// GetReconcileSubscriptionRenewals returns the market's supporter renewals
// that are active now or ended after minEndTime (the ±48h reconcile window:
// recently-expired rows are where a missed renewal or missed revocation
// hides), newest window first, bounded by limit.
func GetReconcileSubscriptionRenewals(
	ctx context.Context,
	market SubscriptionMarket,
	minEndTime time.Time,
	limit int,
) []*ReconcileSubscriptionRenewal {
	return GetReconcileSubscriptionRenewalsInConn(nil, ctx, market, minEndTime, limit)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetReconcileSubscriptionRenewalsInConn(connOwner server.PgConn,
	ctx context.Context,
	market SubscriptionMarket,
	minEndTime time.Time,
	limit int,
) []*ReconcileSubscriptionRenewal {
	renewals := []*ReconcileSubscriptionRenewal{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT renewal.network_id, renewal.start_time, renewal.end_time,
			       COALESCE(renewal.purchase_token, ''), COALESCE(renewal.transaction_id, ''),
			       renewal.paid_end_time
			FROM subscription_renewal renewal
			INNER JOIN network ON network.network_id = renewal.network_id
			WHERE renewal.market = $1
			  AND renewal.subscription_type = $2
			  AND renewal.end_time > $3
			ORDER BY renewal.end_time DESC
			LIMIT $4
			`,
			market,
			SubscriptionTypeSupporter,
			minEndTime,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				renewal := &ReconcileSubscriptionRenewal{}
				server.Raise(result.Scan(
					&renewal.NetworkId,
					&renewal.StartTime,
					&renewal.EndTime,
					&renewal.PurchaseToken,
					&renewal.TransactionId,
					&renewal.PaidEndTime,
				))
				renewals = append(renewals, renewal)
			}
		})
	})
	return renewals
}

// renewalCreditTimeSql is when the payment of the aliased supporter renewal was
// credited. A term bought while paid days are still running starts after them
// (PaidProCoverEndInTx), so its start can be long after its payment. The term's
// Pro balance is inserted with the renewal, and a balance id leads with the
// millisecond it was made (server.ContractIdTime). A renewal without the
// balance of its window has its start.
func renewalCreditTimeSql(renewal string) string {
	return fmt.Sprintf(`LEAST(%[1]s.start_time, (
		SELECT min(to_timestamp(
			('x' || substr(replace(credit_balance.balance_id::text, '-', ''), 1, 12))::bit(48)::bigint / 1000.0
		) AT TIME ZONE 'UTC')
		FROM transfer_balance credit_balance
		WHERE credit_balance.network_id = %[1]s.network_id
		  AND credit_balance.pro
		  AND credit_balance.start_time = %[1]s.start_time
		  AND credit_balance.end_time = %[1]s.end_time
	))`, renewal)
}

// GetRenewalCreditTimeInConn is when the renewal's payment was credited, at
// most its start (renewalCreditTimeSql).
func GetRenewalCreditTimeInConn(
	connOwner server.PgConn,
	ctx context.Context,
	market SubscriptionMarket,
	renewal *ReconcileSubscriptionRenewal,
) time.Time {
	creditTime := renewal.StartTime
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT `+renewalCreditTimeSql("renewal")+`
			FROM subscription_renewal renewal
			WHERE renewal.network_id = $1
			  AND renewal.subscription_type = $2
			  AND renewal.market = $3
			  AND renewal.transaction_id = $4
			  AND renewal.start_time = $5
			  AND renewal.end_time = $6
			`,
			renewal.NetworkId,
			SubscriptionTypeSupporter,
			market,
			renewal.TransactionId,
			renewal.StartTime,
			renewal.EndTime,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&creditTime))
			}
		})
	})
	return creditTime
}

// GetOpenReconcileSubscriptionRenewalsForNetworkInConn is the network's
// supporter renewals of the market still open at now, latest end first: the
// rows an end of one of its transactions' windows chooses from.
func GetOpenReconcileSubscriptionRenewalsForNetworkInConn(connOwner server.PgConn,
	ctx context.Context,
	market SubscriptionMarket,
	networkId server.Id,
	now time.Time,
) []*ReconcileSubscriptionRenewal {
	renewals := []*ReconcileSubscriptionRenewal{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT network_id, start_time, end_time,
			       COALESCE(purchase_token, ''), COALESCE(transaction_id, ''),
			       paid_end_time
			FROM subscription_renewal
			WHERE network_id = $1
			  AND market = $2
			  AND subscription_type = $3
			  AND end_time > $4
			ORDER BY end_time DESC
			`,
			networkId,
			market,
			SubscriptionTypeSupporter,
			now,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				renewal := &ReconcileSubscriptionRenewal{}
				server.Raise(result.Scan(
					&renewal.NetworkId,
					&renewal.StartTime,
					&renewal.EndTime,
					&renewal.PurchaseToken,
					&renewal.TransactionId,
					&renewal.PaidEndTime,
				))
				renewals = append(renewals, renewal)
			}
		})
	})
	return renewals
}

// A Google Play data plan purchase with a data window open now.
type ActivePlayDataPlan struct {
	NetworkId     server.Id
	PurchaseToken string
	// the end of the purchase's latest data window, the store's expiry plus
	// the grace the credit added
	EndTime time.Time
}

// GetActivePlayDataPlansInConn is every Google Play data plan purchase with a
// data window open at now, on a network that still exists, latest window end
// first, bounded by limit. A data plan is a Play product that credits data
// only (controller playCreditWindowInTx): each paid window is a balance that
// carries the purchase token, no Pro, data bytes and no net revenue (its
// revenue is subsidy revenue), and it writes no renewal row, so the reconciler's
// renewal rows never name it. No other writer leaves that shape: a Pro period
// writes a renewal row, an x402 data grant records net revenue, and a code or
// gift grant carries no purchase token.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetActivePlayDataPlansInConn(connOwner server.PgConn,
	ctx context.Context,
	now time.Time,
	limit int,
) []*ActivePlayDataPlan {
	plans := []*ActivePlayDataPlan{}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			/* active-play-data-plans */
			SELECT balance.network_id, balance.purchase_token, max(balance.end_time)
			FROM transfer_balance balance
			INNER JOIN network ON network.network_id = balance.network_id
			WHERE balance.purchase_token IS NOT NULL
			  AND balance.purchase_token <> ''
			  AND NOT balance.pro
			  AND 0 < balance.start_balance_byte_count
			  AND balance.net_revenue_nano_cents = 0
			  AND balance.start_time <= $1
			  AND $1 < balance.end_time
			  AND NOT EXISTS (
			      SELECT 1
			      FROM subscription_renewal renewal
			      WHERE renewal.purchase_token = balance.purchase_token
			  )
			GROUP BY balance.network_id, balance.purchase_token
			ORDER BY max(balance.end_time) DESC
			LIMIT $2
			`,
			now,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				plan := &ActivePlayDataPlan{}
				server.Raise(result.Scan(
					&plan.NetworkId,
					&plan.PurchaseToken,
					&plan.EndTime,
				))
				plans = append(plans, plan)
			}
		})
	})
	return plans
}

// Whether the dispute's clawback ended a window: its disputed event in the
// operator stream says so. A dispute that found
// the window already over ended nothing, and has nothing to give back.
func DisputeEndedEntitlementInTx(tx server.PgTx, ctx context.Context, disputeId string) (ended bool) {
	for _, details := range disputedEventDetailsInTx(tx, ctx, disputeId) {
		var parsed struct {
			Ended bool `json:"ended"`
		}
		if json.Unmarshal([]byte(details), &parsed) == nil && parsed.Ended {
			return true
		}
	}
	return false
}

// The details of the dispute's disputed events in the operator stream, from
// the oldest.
func disputedEventDetailsInTx(tx server.PgTx, ctx context.Context, disputeId string) (disputed []string) {
	result, err := tx.Query(
		ctx,
		`
		SELECT details FROM payment_reconciliation_event
		WHERE store = $1
		  AND action = $2
		  AND evidence = $3
		  AND NOT dry_run
		ORDER BY event_time, event_id
		`,
		SubscriptionMarketStripe,
		PaymentReconcileActionDisputed,
		disputeId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var details *string
			server.Raise(result.Scan(&details))
			if details != nil {
				disputed = append(disputed, *details)
			}
		}
	})
	return
}

// The record of what a dispute's clawback of a checkout's balance codes took,
// which its disputed event keeps (details "clawback",
// ClawbackBalanceCodesForPurchaseEventWithRecordInTx); nil when it keeps none:
// the dispute found no codes to claw back, or it was clawed back before the
// record was kept.
func GetDisputeBalanceCodeClawbackInTx(tx server.PgTx, ctx context.Context, disputeId string) (clawback *BalanceCodeClawback) {
	for _, details := range disputedEventDetailsInTx(tx, ctx, disputeId) {
		var parsed struct {
			Clawback *BalanceCodeClawback `json:"clawback"`
		}
		if json.Unmarshal([]byte(details), &parsed) == nil && parsed.Clawback != nil {
			return parsed.Clawback
		}
	}
	return nil
}

// Gives back the paid window a dispute's clawback cut: the invoice's renewal on the network, starting at startTime, and
// the Pro balance it granted, matched by its cut window, get endTime. It returns
// the restored renewal, or nil when the renewal is gone or isn't cut (a
// redelivery, or a window that never ended). The caller has established that the
// dispute was won and that this window is the one its clawback ended, and refreshes
// the pro cache after commit. A balance that retention already removed is not
// recreated here; the caller's RepairReconciledProEntitlement adds its marker.
// The outer transaction must use OptNoRetry: an ownership refusal aborts it with
// its ledger receipt, so Stripe redelivers. ErrPaymentNetworkNotFound for a deleted
// network, which writes nothing.
//
// The Pro cycle the clawback ended with the period comes back only while the
// chain has not moved on (proCycleNotMovedOnSql): when a later cycle started
// since, such as the first cycle of a make-good the clawback slid up to the
// cut, that grant covers the month, and restoring this one beside it granted
// the month twice. A make-good the restored window now overlaps moves back
// after it, and the days without the window are added after everything the network has
// paid for (settleRestoredStorePeriodInTx): the network gets exactly the paid time and
// the make-good.
func RestoreDisputedStripeEntitlementInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	invoiceId string,
	startTime time.Time,
	paidEndTime time.Time,
	endTime time.Time,
	now time.Time,
) (*ReconcileSubscriptionRenewal, error) {
	if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
		return nil, err
	}

	var cutTime time.Time
	found := false
	result, err := tx.Query(
		ctx,
		`
		SELECT end_time FROM subscription_renewal
		WHERE network_id = $1
		  AND subscription_type = $2
		  AND market = $3
		  AND transaction_id = $4
		  AND start_time = $5
		ORDER BY end_time DESC
		LIMIT 1
		FOR UPDATE
		`,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketStripe,
		invoiceId,
		startTime,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&cutTime))
			found = true
		}
	})
	if !found || cutTime.After(now) || !cutTime.Before(endTime) {
		return nil, nil
	}

	// the period's balance, matched by its cut window; a Pro cycle grant has
	// its own window and comes back with its cycle, below
	balanceIds := []server.Id{}
	result, err = tx.Query(
		ctx,
		`
		SELECT balance_id FROM transfer_balance AS balance
		WHERE network_id = $1
		  AND pro
		  AND start_time = $2
		  AND end_time = $3
		  AND NOT EXISTS (
			SELECT 1 FROM pro_grant_cycle AS cycle
			WHERE cycle.network_id = balance.network_id
			  AND cycle.balance_id = balance.balance_id
		  )
		`,
		networkId,
		startTime,
		cutTime,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var balanceId server.Id
			server.Raise(result.Scan(&balanceId))
			balanceIds = append(balanceIds, balanceId)
		}
	})
	// the Pro cycle the clawback ended with the period
	// (endReconciledEntitlementInTx), whose grant comes back to its cycle's end,
	// unless a later cycle started since
	cycleBalanceIds := []server.Id{}
	result, err = tx.Query(
		ctx,
		`
		SELECT cycle.balance_id
		FROM pro_grant_cycle AS cycle
		INNER JOIN transfer_balance AS balance ON balance.balance_id = cycle.balance_id
		WHERE cycle.network_id = $1
		  AND cycle.ended_time IS NOT NULL
		  AND balance.end_time = $2
		  AND `+proCycleNotMovedOnSql+`
		`,
		networkId,
		cutTime,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var balanceId server.Id
			server.Raise(result.Scan(&balanceId))
			cycleBalanceIds = append(cycleBalanceIds, balanceId)
		}
	})
	admitted, ownershipErr := tryTransferBalanceOwnershipInTx(ctx, tx, append(slices.Clone(balanceIds), cycleBalanceIds...))
	server.Raise(ownershipErr)
	if !admitted {
		server.Raise(errTransferBalanceOwnershipBusy)
	}

	server.RaisePgResult(tx.Exec(
		ctx,
		`
		UPDATE subscription_renewal SET end_time = $1
		WHERE network_id = $2
		  AND subscription_type = $3
		  AND market = $4
		  AND transaction_id = $5
		  AND start_time = $6
		  AND end_time = $7
		`,
		endTime,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketStripe,
		invoiceId,
		startTime,
		cutTime,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
		UPDATE transfer_balance SET end_time = $1
		WHERE balance_id = ANY($2::uuid[])
		  AND end_time = $3
		`,
		endTime,
		balanceIds,
		cutTime,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
		WITH restored AS (
			UPDATE pro_grant_cycle AS cycle SET ended_time = NULL
			WHERE cycle.network_id = $1
			  AND cycle.balance_id = ANY($2::uuid[])
			  AND cycle.ended_time IS NOT NULL
			RETURNING cycle.balance_id, cycle.cycle_end_time
		)
		UPDATE transfer_balance AS balance SET end_time = restored.cycle_end_time + $4::interval
		FROM restored
		WHERE balance.balance_id = restored.balance_id
		  AND balance.end_time = $3
		`,
		networkId,
		cycleBalanceIds,
		cutTime,
		fmt.Sprintf("%d seconds", int64(ProGrantGrace/time.Second)),
	))
	settleRestoredStorePeriodInTx(tx, ctx, networkId, SubscriptionMarketStripe, invoiceId, startTime, paidEndTime, cutTime, now)
	// the window restored: a downgrade's grace ends in this transaction
	endPaidNetworkDowngradeGraceInTx(ctx, tx, networkId)
	return &ReconcileSubscriptionRenewal{
		NetworkId:     networkId,
		StartTime:     startTime,
		EndTime:       endTime,
		TransactionId: invoiceId,
	}, nil
}

// EndReconciledEntitlementForNetworkTransactions is the "store says it is
// already over" repair: refund, revocation, or an expiry the end-of-period
// task missed. It ends -- AT now, never retroactively -- the network's active
// supporter renewals in the market that the given store transactions paid
// for (Stripe invoice ids, App Store transaction ids, Solana references) and
// the pro transfer balances those renewals granted, then refreshes the pro
// cache. The balances are matched by their exact window end: every store
// crediting path writes the renewal and its balance with the SAME end_time,
// so this claws back only what the ended purchase granted and leaves
// balances from other purchases (other markets, data codes) untouched.
//
// The scope is the store object the store reported over, never the whole
// market: a network can hold more than one subscription in a market (two
// Stripe checkouts, two Apple IDs), and ending one must leave the others'
// paid windows alone. An empty scope ends nothing.
//
// Callers must apply the cancelled ≠ expired rule BEFORE calling: a
// cancel-at-period-end with time remaining is paid-through and is never
// ended here.
func EndReconciledEntitlementForNetworkTransactions(
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	transactionIds []string,
	now time.Time,
) (ended bool, err error) {
	return EndReconciledEntitlementForNetworkTransactionsInConn(nil, ctx, networkId, market, transactionIds, now)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func EndReconciledEntitlementForNetworkTransactionsInConn(connOwner server.PgConn,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	transactionIds []string,
	now time.Time,
) (ended bool, err error) {
	if len(transactionIds) == 0 {
		// an empty scope must never mean "every purchase on the network"
		return false, nil
	}
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		ended = 0 < len(endReconciledEntitlementInTx(tx, ctx, &networkId, market, transactionIds, "", now))
	}, server.TxReadCommitted, server.OptNoRetry())

	if ended {
		// the entitlement changed under the network -- refresh the pro cache so
		// the downgrade is visible immediately rather than after ProCacheTtl
		UpdateProNetworkInConn(connOwner, ctx, networkId)
	}
	return
}

// EndReconciledEntitlementForTransactions ends the market's active supporter
// renewals for the given store transaction ids (Stripe invoice ids, Apple
// transaction ids) and the pro balances they granted, on whichever network
// holds them -- the EndReconciledEntitlementForNetworkTransactions shape for
// the real-time refund/revocation handlers. Returns the networks whose
// entitlement was ended (their pro cache is refreshed here).
func EndReconciledEntitlementForTransactions(
	ctx context.Context,
	market SubscriptionMarket,
	transactionIds []string,
	now time.Time,
) (endedNetworkIds []server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		endedNetworkIds = EndReconciledEntitlementForTransactionsInTx(tx, ctx, market, transactionIds, now)
	}, server.TxReadCommitted, server.OptNoRetry())
	for _, networkId := range endedNetworkIds {
		UpdateProNetwork(ctx, networkId)
	}
	return
}

// EndReconciledEntitlementForTransactionsInTx is the caller-owns-the-tx form,
// so a webhook handler can gate the clawback on its idempotency ledger inside
// the SAME tx (the stripe_refund ledger, the apple_notification ledger). The
// caller must refresh the pro cache (UpdateProNetwork) for each returned
// network after commit. The outer transaction must use OptNoRetry; ownership
// refusal aborts that transaction and its idempotency receipt together.
func EndReconciledEntitlementForTransactionsInTx(
	tx server.PgTx,
	ctx context.Context,
	market SubscriptionMarket,
	transactionIds []string,
	now time.Time,
) []server.Id {
	if len(transactionIds) == 0 {
		// an empty scope must never mean "the whole market"
		return nil
	}
	return endReconciledEntitlementInTx(tx, ctx, nil, market, transactionIds, "", now)
}

// EndReconciledEntitlementForPurchaseToken is the purchase-token-scoped form
// (Play SUBSCRIPTION_REVOKED). The network is derived from the renewal rows
// themselves -- a revoked token can be 410-Gone at the store, so the rows are
// the only reliable map back to the network. Refreshes the pro cache for each
// ended network.
func EndReconciledEntitlementForPurchaseToken(
	ctx context.Context,
	market SubscriptionMarket,
	purchaseToken string,
	now time.Time,
) (endedNetworkIds []server.Id) {
	if purchaseToken == "" {
		// an empty scope must never mean "the whole market"
		return nil
	}
	server.Tx(ctx, func(tx server.PgTx) {
		endedNetworkIds = endReconciledEntitlementInTx(tx, ctx, nil, market, nil, purchaseToken, now)
	}, server.TxReadCommitted, server.OptNoRetry())
	for _, networkId := range endedNetworkIds {
		UpdateProNetwork(ctx, networkId)
	}
	return
}

// EndReconciledEntitlementForNetworkPurchaseToken is the scheduled-poll form
// of the Play end operation. Both pieces of durable task ownership must match:
// a token copied onto another network's task can never end that network, and a
// network with more than one Play purchase loses only the terminal purchase.
// The active-row predicates make redelivery idempotent. The pro cache is
// refreshed only after the transaction commits an end.
func EndReconciledEntitlementForNetworkPurchaseToken(
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	purchaseToken string,
	now time.Time,
) (ended bool, err error) {
	return EndReconciledEntitlementForNetworkPurchaseTokenInConn(nil, ctx, networkId, market, purchaseToken, now)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func EndReconciledEntitlementForNetworkPurchaseTokenInConn(connOwner server.PgConn,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	purchaseToken string,
	now time.Time,
) (ended bool, err error) {
	if purchaseToken == "" {
		// an empty scope must never mean "every purchase on the network"
		return false, nil
	}
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		// Ownership refusal must unwind this attempt, including caller receipts.
		ended = false
		err = nil
		if err = LockPlaySubscriptionPurchaseInTx(
			tx,
			ctx,
			networkId,
			purchaseToken,
		); err != nil {
			return
		}
		ended = 0 < len(endReconciledEntitlementInTx(
			tx,
			ctx,
			&networkId,
			market,
			nil,
			purchaseToken,
			now,
		))
	}, server.TxReadCommitted, server.OptNoRetry())

	if ended {
		UpdateProNetworkInConn(connOwner, ctx, networkId)
	}
	return
}

// endReconciledEntitlementInTx is the shared core: it ends -- AT now, never
// retroactively -- the market's active supporter renewals matching the scope
// (networkId nil-able; transactionIds nil = no transaction filter;
// purchaseToken "" = no token filter) and the pro transfer balances those
// renewals granted, matched per network by identical window end. A network the
// ending leaves with no supporter renewal open also loses its Pro cycle grant,
// ended now with its cycle (ended_time), so a refund takes back the cycle's data
// as it took back the period's balance. Naturally idempotent:
// every predicate requires end_time > now, so a second delivery of the same
// refund/revocation finds nothing left to end. Returns the distinct networks
// whose entitlement was ended.
//
// The renewal key is (network, type, end, start, market), so a window, the key
// without its end, holds one row per end, and rows of one window cannot all end
// at now. A window can have several open rows. A Play purchase starts all its
// rows at the purchase's start: a hold is open beside the credit before it, in
// that credit's grace day, and beside the credit after it, and before
// playHoldEntitlementLockedInTx kept one hold, each expiry Play moved wrote
// another. An App Store transaction's credit and its billing grace hold share
// the purchase time. Moving them all to now failed the whole end on the key
// (subscription_renewal_pkey), on every retry, and the purchase stayed Pro. So
// exactly one row of each window ends at now: its latest row that records
// revenue or a paid period, else its latest hold. The window's other holds,
// rows with neither, are removed, and their markers end with the rest; its
// other paid rows keep their revenue and end a microsecond apart before it.
//
// A transaction a goodwill marker keeps past now (payment_goodwill_model.go)
// is taken out of the scope first, so its window runs to its own end; a scope
// of nothing but kept transactions ends nothing. So does a Play purchase a
// goodwill marker keeps past now: its scope is the purchase token.
//
// A make-good stacked after a window the end cuts short slides up to close the
// gap the end left before it, in this transaction
// (payment_make_good_slide_model.go).
func endReconciledEntitlementInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId *server.Id,
	market SubscriptionMarket,
	transactionIds []string,
	purchaseToken string,
	now time.Time,
) []server.Id {
	if purchaseToken != "" && paymentGoodwillKeepsPurchaseInTx(tx, ctx, market, networkId, purchaseToken, now) {
		return nil
	}
	if transactionIds != nil {
		kept := paymentGoodwillKeptTransactionIdsInTx(tx, ctx, market, networkId, transactionIds, now)
		if 0 < len(kept) {
			scope := []string{}
			for _, transactionId := range transactionIds {
				if !kept[transactionId] {
					scope = append(scope, transactionId)
				}
			}
			if len(scope) == 0 {
				return nil
			}
			transactionIds = scope
		}
	}
	// read before the end cuts the windows they were stacked after
	makeGoodStackedAfter := makeGoodStackedAfterInTx(tx, ctx, networkId, market, transactionIds, purchaseToken, now)

	// The period balances the ended renewals granted, matched by window end, and
	// the running Pro cycle grant (pro_grant_cycle_model.go) of each network the
	// ending leaves with no supporter renewal open. A cycle's grant has its own
	// window, so it is never matched by end: a network still paying through
	// another subscription keeps its cycle's grant.
	balanceIds := []server.Id{}
	result, queryErr := tx.Query(
		ctx,
		`
		SELECT balance_id FROM transfer_balance AS balance
		WHERE balance.pro AND balance.end_time > $3
		  AND ($6::varchar = '' OR balance.purchase_token = $6)
		  AND EXISTS (
			SELECT 1 FROM subscription_renewal AS renewal
			WHERE renewal.subscription_type = $1
			  AND renewal.market = $2
			  AND renewal.end_time > $3
			  AND ($4::uuid IS NULL OR renewal.network_id = $4)
			  AND ($5::varchar[] IS NULL OR renewal.transaction_id = ANY($5))
			  AND ($6::varchar = '' OR renewal.purchase_token = $6)
			  AND renewal.network_id = balance.network_id
			  AND renewal.end_time = balance.end_time
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM pro_grant_cycle AS cycle
			WHERE cycle.network_id = balance.network_id
			  AND cycle.balance_id = balance.balance_id
		  )
		UNION
		SELECT cycle.balance_id
		FROM pro_grant_cycle AS cycle
		INNER JOIN transfer_balance AS balance ON balance.balance_id = cycle.balance_id
		WHERE cycle.ended_time IS NULL
		  AND balance.end_time > $3
		  AND EXISTS (
			SELECT 1 FROM subscription_renewal AS renewal
			WHERE renewal.subscription_type = $1
			  AND renewal.market = $2
			  AND renewal.end_time > $3
			  AND ($4::uuid IS NULL OR renewal.network_id = $4)
			  AND ($5::varchar[] IS NULL OR renewal.transaction_id = ANY($5))
			  AND ($6::varchar = '' OR renewal.purchase_token = $6)
			  AND renewal.network_id = cycle.network_id
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM subscription_renewal AS other
			WHERE other.network_id = cycle.network_id
			  AND other.subscription_type = $1
			  AND other.start_time <= $3
			  AND $3 < `+proRenewalOpenEndSql("other")+`
			  AND (other.market = $2
				AND other.end_time > $3
				AND ($5::varchar[] IS NULL OR other.transaction_id = ANY($5))
				AND ($6::varchar = '' OR other.purchase_token = $6)) IS NOT TRUE
		  )
		`,
		SubscriptionTypeSupporter,
		market,
		now,
		networkId,
		transactionIds,
		purchaseToken,
	)
	server.WithPgResult(result, queryErr, func() {
		for result.Next() {
			var balanceId server.Id
			server.Raise(result.Scan(&balanceId))
			balanceIds = append(balanceIds, balanceId)
		}
	})
	admitted, ownershipErr := tryTransferBalanceOwnershipInTx(ctx, tx, balanceIds)
	server.Raise(ownershipErr)
	if !admitted {
		server.Raise(errTransferBalanceOwnershipBusy)
	}

	// Re-read scope in the mutation's snapshot. A grant that appeared during
	// admission must roll back the receipt, never be silently left active.
	endedNetworkIds := []server.Id{}
	server.Raise(tx.QueryRow(
		ctx,
		`
		WITH renewals AS MATERIALIZED (
			-- window_rank 1 is the row of its window that ends at now: the
			-- latest paid row, else the latest hold
			SELECT
				network_id, subscription_type, start_time, end_time, market,
				net_revenue_nano_cents = 0 AND paid_end_time IS NULL AS hold,
				row_number() OVER (
					PARTITION BY network_id, subscription_type, start_time, market
					ORDER BY net_revenue_nano_cents = 0 AND paid_end_time IS NULL, end_time DESC
				) AS window_rank
			FROM subscription_renewal
			WHERE subscription_type = $1
			  AND market = $2
			  AND end_time > $3
			  AND ($4::uuid IS NULL OR network_id = $4)
			  AND ($5::varchar[] IS NULL OR transaction_id = ANY($5))
			  AND ($6::varchar = '' OR purchase_token = $6)
		), grants AS MATERIALIZED (
			SELECT balance_id, network_id, end_time
			FROM transfer_balance AS balance
			WHERE balance.pro AND balance.end_time > $3
			  AND ($6::varchar = '' OR balance.purchase_token = $6)
			  AND EXISTS (SELECT 1 FROM renewals
				WHERE renewals.network_id = balance.network_id
				  AND renewals.end_time = balance.end_time)
			  AND NOT EXISTS (
				SELECT 1 FROM pro_grant_cycle AS cycle
				WHERE cycle.network_id = balance.network_id
				  AND cycle.balance_id = balance.balance_id
			  )
		), cycle_grants AS MATERIALIZED (
			SELECT cycle.network_id, cycle.cycle_start_time, cycle.balance_id
			FROM pro_grant_cycle AS cycle
			INNER JOIN transfer_balance AS balance ON balance.balance_id = cycle.balance_id
			WHERE cycle.ended_time IS NULL
			  AND balance.end_time > $3
			  AND cycle.network_id IN (SELECT network_id FROM renewals)
			  AND NOT EXISTS (
				SELECT 1 FROM subscription_renewal AS other
				WHERE other.network_id = cycle.network_id
				  AND other.subscription_type = $1
				  AND other.start_time <= $3
				  AND $3 < `+proRenewalOpenEndSql("other")+`
				  AND (other.market = $2
					AND other.end_time > $3
					AND ($5::varchar[] IS NULL OR other.transaction_id = ANY($5))
					AND ($6::varchar = '' OR other.purchase_token = $6)) IS NOT TRUE
			  )
		), ownership AS MATERIALIZED (
			SELECT NOT EXISTS (
				SELECT 1 FROM grants WHERE NOT (balance_id = ANY($7::uuid[]))
				UNION ALL
				SELECT 1 FROM cycle_grants WHERE NOT (balance_id = ANY($7::uuid[]))
			) AS admitted
		), ended_renewals AS (
			-- the window's row at now, its other paid rows a microsecond apart
			-- before it
			UPDATE subscription_renewal AS renewal
			SET end_time = $3 - (renewals.window_rank - 1) * interval '1 microsecond'
			FROM renewals
			WHERE renewal.network_id = renewals.network_id
			  AND renewal.subscription_type = renewals.subscription_type
			  AND renewal.start_time = renewals.start_time
			  AND renewal.end_time = renewals.end_time
			  AND renewal.market = renewals.market
			  AND (renewals.window_rank = 1 OR NOT renewals.hold)
			  AND renewal.end_time > $3
			  AND ($5::varchar[] IS NULL OR renewal.transaction_id = ANY($5))
			  AND ($6::varchar = '' OR renewal.purchase_token = $6)
			  AND (SELECT admitted FROM ownership)
			RETURNING renewal.network_id
		), removed_holds AS (
			-- the window's other holds
			DELETE FROM subscription_renewal AS renewal
			USING renewals
			WHERE renewal.network_id = renewals.network_id
			  AND renewal.subscription_type = renewals.subscription_type
			  AND renewal.start_time = renewals.start_time
			  AND renewal.end_time = renewals.end_time
			  AND renewal.market = renewals.market
			  AND 1 < renewals.window_rank AND renewals.hold
			  AND renewal.net_revenue_nano_cents = 0 AND renewal.paid_end_time IS NULL
			  AND renewal.end_time > $3
			  AND ($5::varchar[] IS NULL OR renewal.transaction_id = ANY($5))
			  AND ($6::varchar = '' OR renewal.purchase_token = $6)
			  AND (SELECT admitted FROM ownership)
			RETURNING renewal.network_id
		), ended_balances AS (
			UPDATE transfer_balance AS balance SET end_time = $3
			FROM grants
			WHERE balance.balance_id = grants.balance_id
			  AND balance.balance_id = ANY($7::uuid[])
			  AND balance.network_id = grants.network_id
			  AND balance.end_time = grants.end_time
			  AND balance.pro AND balance.end_time > $3
			  AND ($6::varchar = '' OR balance.purchase_token = $6)
			  AND (SELECT admitted FROM ownership)
			RETURNING balance.balance_id
		), ended_cycle_balances AS (
			UPDATE transfer_balance AS balance SET end_time = $3
			FROM cycle_grants
			WHERE balance.balance_id = cycle_grants.balance_id
			  AND balance.balance_id = ANY($7::uuid[])
			  AND balance.pro AND balance.end_time > $3
			  AND (SELECT admitted FROM ownership)
			RETURNING balance.balance_id
		), ended_cycles AS (
			-- a cycle already past its end, in its grant's grace, keeps its end
			UPDATE pro_grant_cycle AS cycle SET ended_time = LEAST($3, cycle.cycle_end_time)
			FROM cycle_grants
			WHERE cycle.network_id = cycle_grants.network_id
			  AND cycle.cycle_start_time = cycle_grants.cycle_start_time
			  AND cycle.ended_time IS NULL
			  AND (SELECT admitted FROM ownership)
			RETURNING cycle.network_id
		)
		SELECT admitted, ARRAY(SELECT DISTINCT network_id FROM ended_renewals)
		FROM ownership
		`,
		SubscriptionTypeSupporter,
		market,
		now,
		networkId,
		transactionIds,
		purchaseToken,
		balanceIds,
	).Scan(&admitted, &endedNetworkIds))
	if !admitted {
		server.Raise(errTransferBalanceOwnershipBusy)
	}
	for _, endedNetworkId := range endedNetworkIds {
		slideMakeGoodsAfterEndInTx(tx, ctx, endedNetworkId, makeGoodStackedAfter, now)
		settleTeamProDaysInTx(tx, ctx, endedNetworkId, now)
	}
	return endedNetworkIds
}

// GetStripeInvoiceNetworkId reads the stripe_invoice credit ledger: ok = true
// means the invoice already credited (and to which network). The stripe
// reconciler pre-checks this before spending store API budget on an invoice
// the webhook already handled.
func GetStripeInvoiceNetworkId(
	ctx context.Context,
	invoiceId string,
) (networkId server.Id, ok bool) {
	return GetStripeInvoiceNetworkIdInConn(nil, ctx, invoiceId)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetStripeInvoiceNetworkIdInConn(connOwner server.PgConn,
	ctx context.Context,
	invoiceId string,
) (networkId server.Id, ok bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		networkId, ok = getStripeInvoiceNetworkId(ctx, conn, invoiceId)
	})
	return
}

// GetStripeInvoiceNetworkIdInTx is GetStripeInvoiceNetworkId in the caller's
// transaction: it reads every credit of the invoice that committed before the
// read.
func GetStripeInvoiceNetworkIdInTx(
	tx server.PgTx,
	ctx context.Context,
	invoiceId string,
) (networkId server.Id, ok bool) {
	return getStripeInvoiceNetworkId(ctx, tx, invoiceId)
}

// The stripe_invoice ledger row of the invoice, on a connection or in a
// transaction.
func getStripeInvoiceNetworkId(
	ctx context.Context,
	conn server.PgCanQuery,
	invoiceId string,
) (networkId server.Id, ok bool) {
	result, err := conn.Query(
		ctx,
		`
		SELECT network_id FROM stripe_invoice
		WHERE invoice_id = $1
		`,
		invoiceId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&networkId))
			ok = true
		}
	})
	return
}

// IsAppleTransactionCredited reads the apple_subscription_transaction credit
// ledger: true means this transaction already granted its entitlement (the
// apple reconciler's pre-check before crediting a store-reported renewal).
func IsAppleTransactionCredited(
	ctx context.Context,
	transactionId string,
) (credited bool) {
	_, credited = GetAppleTransactionNetworkId(ctx, transactionId)
	return
}

// GetAppleTransactionNetworkId reads the immutable credit owner as well as
// ledger presence. A provider transaction can repair metadata only for the
// same network that committed its original credit.
func GetAppleTransactionNetworkId(
	ctx context.Context,
	transactionId string,
) (networkId server.Id, ok bool) {
	return GetAppleTransactionNetworkIdInConn(nil, ctx, transactionId)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetAppleTransactionNetworkIdInConn(connOwner server.PgConn,
	ctx context.Context,
	transactionId string,
) (networkId server.Id, ok bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT network_id FROM apple_subscription_transaction
			WHERE transaction_id = $1
			`,
			transactionId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&networkId))
				ok = true
			}
		})
	})
	return
}

// HasAppleRenewalCoveringInConn is whether an App Store renewal of the network
// covers the period of a transaction bought at purchaseTime and paid through
// expiresTime, whatever wrote it: the ledger's credit, the handler before the
// ledger (whose rows carry other ids and ends), or a hand credit. A renewal
// covers it when it starts by startSlack after the purchase and ends no
// earlier than endSlack before the expiry.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func HasAppleRenewalCoveringInConn(connOwner server.PgConn,
	ctx context.Context,
	networkId server.Id,
	purchaseTime time.Time,
	expiresTime time.Time,
	startSlack time.Duration,
	endSlack time.Duration,
) (covered bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			/* apple-renewal-covering */
			SELECT EXISTS (
				SELECT 1
				FROM subscription_renewal renewal
				WHERE renewal.network_id = $1
				  AND renewal.subscription_type = $2
				  AND renewal.market = $3
				  AND renewal.start_time <= $4
				  AND $5 <= renewal.end_time
			)
			`,
			networkId,
			SubscriptionTypeSupporter,
			SubscriptionMarketApple,
			purchaseTime.Add(startSlack),
			expiresTime.Add(-endSlack),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&covered))
			}
		})
	})
	return
}

// HasPreLedgerAppleRenewalInTx reports whether the network already holds the
// App Store supporter window ending at endTime from the notification handler
// that predates the apple_subscription_transaction ledger (before 2026-08).
// That handler credited a transaction without a ledger row, keyed its renewal
// on the app transaction id, started it at processing time and ended it at
// expiresDate truncated to whole seconds plus the grace period. The ledger
// therefore cannot see such a credit, and crediting the same transaction again
// adds a second Pro balance for one paid window. endTime is the ledger path's
// end (expiresDate in milliseconds plus the same grace), so the earlier end
// lies in (endTime - 1s, endTime]. Renewals written by the ledger path name a
// ledger transaction and never match.
func HasPreLedgerAppleRenewalInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	endTime time.Time,
) (exists bool) {
	result, err := tx.Query(
		ctx,
		`
		SELECT EXISTS (
			SELECT 1
			FROM subscription_renewal renewal
			WHERE renewal.network_id = $1
			  AND renewal.subscription_type = $2
			  AND renewal.market = $3
			  AND $4 < renewal.end_time
			  AND renewal.end_time <= $5
			  AND NOT EXISTS (
				SELECT 1
				FROM apple_subscription_transaction ledger
				WHERE ledger.transaction_id = renewal.transaction_id
			  )
		)
		`,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketApple,
		endTime.Add(-1*time.Second),
		endTime,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&exists))
		}
	})
	return
}

// How long after a purchase the handler that predates the ledger can have credited
// it: the App Store sends a refused notification again 1, 12, 24, 48 and 72 hours
// after the attempt before.
const preLedgerAppleCreditDelay = 7 * 24 * time.Hour

// HasCutPreLedgerAppleRenewalInTx reports whether the network holds a window that
// the notification handler from before the ledger credited for the purchase and that
// was ended early: HasPreLedgerAppleRenewalInTx knows such a window by its end, which
// is gone. The window started when the purchase was handled, so soon after it. That
// handler wrote ends in whole seconds, and an end that cuts a window writes the time
// it ran, with its fraction; a window of another purchase that ran to its own end is
// not this one. endTime is the ledger path's end, as above.
func HasCutPreLedgerAppleRenewalInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	purchaseTime time.Time,
	endTime time.Time,
) (cut bool) {
	result, err := tx.Query(
		ctx,
		`
		SELECT EXISTS (
			SELECT 1
			FROM subscription_renewal renewal
			WHERE renewal.network_id = $1
			  AND renewal.subscription_type = $2
			  AND renewal.market = $3
			  AND $4 <= renewal.start_time
			  AND renewal.start_time < $5
			  AND renewal.end_time <= $6
			  AND renewal.end_time <> date_trunc('second', renewal.end_time)
			  AND NOT EXISTS (
				SELECT 1
				FROM apple_subscription_transaction ledger
				WHERE ledger.transaction_id = renewal.transaction_id
			  )
		)
		`,
		networkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketApple,
		purchaseTime.UTC(),
		purchaseTime.Add(preLedgerAppleCreditDelay).UTC(),
		endTime.Add(-1*time.Second).UTC(),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&cut))
		}
	})
	return
}

// EndPreLedgerAppleEntitlementInTx ends the network's open window that the handler
// from before the ledger credited for the transaction, as
// EndReconciledEntitlementForTransactionsInTx ends a window that names it. That
// window names the app transaction and is known by its end alone
// (GetOpenAppleTransactionWindowsInTx). The same rules hold: OptNoRetry, and the
// caller refreshes the pro cache of each returned network after the commit.
func EndPreLedgerAppleEntitlementInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	transactionId string,
	endTime time.Time,
	now time.Time,
) []server.Id {
	transactionIds := []string{}
	for _, window := range GetOpenAppleTransactionWindowsInTx(tx, ctx, []server.Id{networkId}, transactionId, endTime, now) {
		if window.TransactionId != transactionId {
			transactionIds = append(transactionIds, window.TransactionId)
		}
	}
	if len(transactionIds) == 0 {
		return nil
	}
	return endReconciledEntitlementInTx(tx, ctx, &networkId, SubscriptionMarketApple, transactionIds, "", now)
}

// AppleLedgerKeptAtInTx reports whether the apple_subscription_transaction ledger
// was kept at the time: it has a row that is at least as old. A transaction bought
// then has a ledger row when it was credited, wherever that was. One bought before
// may have been credited without one.
func AppleLedgerKeptAtInTx(tx server.PgTx, ctx context.Context, at time.Time) (kept bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM apple_subscription_transaction WHERE process_time <= $1)`,
		at.UTC(),
	).Scan(&kept))
	return
}
