package controller

// The x402 settlement_pending leg of the hourly payment reconciliation.
//
// X402Purchase records settlement_pending (x402RecordSettlementPending) when
// the facilitator broadcast the payment's transaction and could not confirm
// it, and tells the agent that a transaction that confirms is granted after
// review. Before this leg nothing read those events: a broadcast that later
// confirmed was money taken, nothing delivered and nothing surfaced.
//
// Each unresolved event (model.GetUnresolvedSettlementPendingEvents) whose
// first record is older than PaymentReconcileSettings.X402SettlementPendingDelay
// has its transaction read on its chain (x402_chain.go):
//
//	the settle transaction already granted (an agent retry got there)
//	    -> already_credited (resolves)
//	final and successful
//	    -> the grant settled_not_granted uses, exactly as bought from the
//	       event's details and idempotent on the transaction -> credited
//	       (resolves), and booked in Stripe; a network deleted or named
//	       nowhere -> credit_unfulfillable (resolves)
//	final and failed
//	    -> settlement_failed (resolves; nothing granted)
//	in a block, not final
//	    -> left for a later run
//	not shown, or the chain cannot be asked about it
//	    -> left; once older than X402SettlementPendingMaxAge,
//	       credit_unfulfillable with reason settlement_unconfirmed, written
//	       once, for support (resolves): it can no longer land, so the money
//	       never moved or moved under another transaction
//	the chain could not be read
//	    -> error (holds the watermark; read again next run, never handed to
//	       support for it)
//
// A read that failed on the way (its transport, or a 5xx from the source) is
// sent once more after a short wait first, as every chain read of the
// reconciliation (payment_reconcile_retry.go, cryptoRpcTransientRead).
//
// It runs after the settled_not_granted retries, in the x402 store's one leg
// and on its budget: each event read spends one call, and a retry one more.
// A dry run reads the chain too, and records would_credit for a grant and its
// other events as dry_run rows, which resolve nothing. Every event names the
// transaction as its evidence and leg settlement_pending in its details; none
// of it is logged.

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The unresolved settlement_pending events, oldest first. Replaceable only by
// tests.
var x402ListUnresolvedSettlementPending = func(connOwner server.PgConn, ctx context.Context, limit int) []*model.PaymentReconciliationEvent {
	return model.GetUnresolvedSettlementPendingEventsInConn(connOwner, ctx, model.SubscriptionMarketX402, limit)
}

// The leg of this leg's events, in their details.
const x402SettlementPendingLeg = "settlement_pending"

// The reason of the support record of a settlement the chain never showed.
const x402SettlementUnconfirmedReason = "settlement_unconfirmed"

// The reason of the support record of a settlement another network was
// granted already (x402SettleTransactionUseInTx).
const x402ReconcileGrantedElsewhereReason = "granted_to_another_network"

// The reason of a settlement_failed event.
const x402SettlementFailedOnChainReason = "failed_on_chain"

// Runs the leg (see the file header). false when the leg's budget ran out
// before its due events were read.
func reconcileX402SettlementPending(run *paymentReconcileRun) bool {
	store := model.SubscriptionMarketX402
	ctx := run.clientSession.Ctx
	settings := run.runSettings()

	// the events left open by this run, in its heartbeat
	waiting := 0
	defer func() {
		if 0 < waiting {
			run.storeDetail(store)["settlement_pending_waiting"] = waiting
		}
	}()

	var chain x402SettlementChainReader
	events := x402ListUnresolvedSettlementPending(run.connOwner, ctx, settings.RowLimit)
	for i, event := range events {
		age := run.now.Sub(event.EventTime)
		if age < settings.X402SettlementPendingDelay {
			// oldest first: this one and the rest are not due yet
			waiting += len(events) - i
			return true
		}
		if !run.spend(store) {
			waiting += len(events) - i
			return false
		}
		run.examine(store)
		if chain == nil {
			chain = newX402SettlementChainReaderFunc()
		}
		// each event is its own step: a panic in one is its error event,
		// and the leg goes on
		run.isolatePurchase(store, event.NetworkId, event.Evidence, func() bool {
			if paymentReconcilePurchaseFault != nil {
				paymentReconcilePurchaseFault(store, event.Evidence)
			}
			if !reconcileX402SettlementPendingEvent(run, chain, event, age) {
				waiting += 1
			}
			return true
		})
	}
	return true
}

// Reconciles one due settlement_pending event, first recorded age ago (see
// the file header). false when it is left open for a later run.
func reconcileX402SettlementPendingEvent(
	run *paymentReconcileRun,
	chain x402SettlementChainReader,
	event *model.PaymentReconciliationEvent,
	age time.Duration,
) bool {
	store := model.SubscriptionMarketX402
	ctx := run.clientSession.Ctx
	transaction := event.Evidence

	sku, network, err := x402SkuFromSettledNotGrantedDetails(event.Details)
	if err != nil {
		run.record(store, model.PaymentReconcileActionError, event.NetworkId, transaction, map[string]any{
			"error": err.Error(),
			"leg":   x402SettlementPendingLeg,
		})
		return false
	}
	details := func() map[string]any {
		return map[string]any{
			"sku_id":  sku.SkuId,
			"network": network,
			"leg":     x402SettlementPendingLeg,
		}
	}

	// granted once, whoever got there first
	if event.NetworkId != nil && x402ReconcileTransactionGranted(run.connOwner, ctx, *event.NetworkId, transaction) {
		run.record(store, model.PaymentReconcileActionAlreadyCredited, event.NetworkId, transaction, details())
		return true
	}

	// a read that failed on the way is sent once more
	state, err := paymentReconcileStoreCall(run, store, func() (x402ChainState, error) {
		return chain.settlementState(ctx, network, transaction)
	})
	if err != nil {
		errorDetails := details()
		errorDetails["error"] = err.Error()
		run.record(store, model.PaymentReconcileActionError, event.NetworkId, transaction, errorDetails)
		return false
	}

	switch state {
	case x402ChainStateConfirmed:
		if event.NetworkId == nil {
			// paid, and no network to grant to
			run.recordCreditUnfulfillable(store, transaction, "destination_unresolved")
			return true
		}
		networkId := *event.NetworkId
		if run.dryRun {
			run.record(store, model.PaymentReconcileActionWouldCredit, &networkId, transaction, details())
			return false
		}
		settleResponse := &X402SettleResponse{
			Success:     true,
			Transaction: transaction,
			Network:     network,
		}
		err := x402ReconcileGrant(run, networkId, sku, settleResponse)
		switch {
		case errors.Is(err, model.ErrPaymentNetworkNotFound):
			run.recordCreditUnfulfillable(store, transaction, "destination_deleted")
			return true
		case errors.Is(err, errX402SettleTransactionUsed):
			// granted to another network already: one payment buys once
			run.recordCreditUnfulfillable(store, transaction, x402ReconcileGrantedElsewhereReason)
			return true
		case err != nil:
			errorDetails := details()
			errorDetails["error"] = err.Error()
			run.record(store, model.PaymentReconcileActionError, &networkId, transaction, errorDetails)
			return false
		}
		run.record(store, model.PaymentReconcileActionCredited, &networkId, transaction, details())
		x402ReconcileRecordStripePayment(ctx, sku, network, x402ReconcileAmount(event.Details, sku), settleResponse)
		return true

	case x402ChainStateFailed:
		if event.Details["agent_spend"] == true && !run.dryRun {
			model.RefusePendingAgentPaymentInConn(run.connOwner, ctx, transaction)
		}
		failedDetails := details()
		failedDetails["reason"] = x402SettlementFailedOnChainReason
		// a disposition that could not be written leaves the event open: the
		// next run reads it again
		recorded := run.record(store, model.PaymentReconcileActionSettlementFailed, event.NetworkId, transaction, failedDetails)
		return recorded && !run.dryRun

	case x402ChainStatePending:
		return false
	}

	// not shown, or the chain cannot be asked about it
	if maxAge := run.runSettings().X402SettlementPendingMaxAge; 0 < maxAge && age < maxAge {
		return false
	}
	supportDetails := details()
	supportDetails["reason"] = x402SettlementUnconfirmedReason
	supportDetails["chain_state"] = string(state)
	supportDetails["pending_since"] = event.EventTime.UTC().Format(time.RFC3339)
	// a support record that could not be written is a store error, and the
	// event stays open for the next run to record
	recorded := run.recordOnce(store, model.PaymentReconcileActionCreditUnfulfillable, event.NetworkId, transaction, supportDetails)
	return recorded && !run.dryRun
}

// Grants an x402 settlement exactly as bought, through the grant X402Purchase
// uses, on the run's session. The grant is idempotent on the settle
// transaction, so an agent retry that got there first grants nothing twice.
// The purchase's email is not kept with its event: no receipt.
func x402ReconcileGrant(run *paymentReconcileRun, networkId server.Id, sku *X402Sku, settleResponse *X402SettleResponse) error {
	netRevenue := model.UsdToNanoCents(sku.PriceUsd)
	if sku.Pro {
		return x402GrantProMonthFunc(run.connOwner, run.clientSession.Ctx, networkId, sku, netRevenue, settleResponse, nil)
	}
	if x402AgentSku(sku) {
		return x402GrantAgentSkuFunc(run.connOwner, run.clientSession.Ctx, networkId, sku, netRevenue, settleResponse, nil)
	}
	return x402GrantDataFunc(run.connOwner, run.clientSession.Ctx, networkId, sku, netRevenue, settleResponse, nil)
}

// Books a grant the reconciler made in Stripe, as X402Purchase books its own
// (x402RecordStripePayment): bookkeeping only, so a failure is logged there
// and never returned. Stripe's idempotency key is the transaction's.
func x402ReconcileRecordStripePayment(ctx context.Context, sku *X402Sku, network string, amount string, settleResponse *X402SettleResponse) {
	x402RecordStripePayment(ctx, sku, &X402Accept{
		Network:           network,
		MaxAmountRequired: amount,
	}, settleResponse)
}

// The atomic amount a recorded payment was bound to: the quote's, which a
// settlement_pending event keeps, or else the one the quote was made from its
// price (usdToAtomic), which a settled_not_granted event keeps.
func x402ReconcileAmount(details map[string]any, sku *X402Sku) string {
	if amount, ok := details["amount"].(string); ok && amount != "" {
		return amount
	}
	return usdToAtomic(sku.PriceUsd)
}
