package model

// What a store's own record shows of a compute tier's or a Team's purchase that its notice never brought here
// (controller/payment_reconcile_owed.go): a payment nothing credited, and a refund that ended nothing. The compute
// ledger and a Team's grants take PostgreSQL sessions of their own, which a payment reconciliation run may not take
// beside the one it holds, so the run keeps what it found as an event of these actions, and a sweep after the run
// settles it. An event stands until one of its resolving actions with the same evidence is written, so a sweep that
// failed, or a process that stopped between the run and its sweep, loses nothing.

import (
	"context"

	operator "github.com/urnetwork/operator-core"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
)

const (
	// A store lists a paid period of a compute tier or a Team that nothing credited. Evidence is the store's id of the
	// payment; details name the product. Written once per payment.
	PaymentReconcileActionSaleOwed = "sale_owed"
	// A store lists a refund of a payment whose grants still stand. Evidence and details as sale_owed's.
	PaymentReconcileActionRefundOwed = "refund_owed"
	// The sweep found nothing to credit for a sale_owed event: credited since, or refunded or upgraded since.
	PaymentReconcileActionSaleMoot = "sale_moot"
	// The sweep found nothing to end for a refund_owed event: ended since, or the store took its refund back.
	PaymentReconcileActionRefundMoot = "refund_moot"
)

// The actions that resolve a sale_owed event, and a refund_owed one. They share none, since a payment credited late can
// be refunded later under the same evidence.
var (
	paymentSaleOwedResolvingActions   = []string{PaymentReconcileActionCredited, PaymentReconcileActionCreditUnfulfillable, PaymentReconcileActionSaleMoot}
	paymentRefundOwedResolvingActions = []string{PaymentReconcileActionEnded, PaymentReconcileActionRefundMoot}
)

func paymentOwedActions(refund bool) (action string, resolvingActions []string) {
	if refund {
		return PaymentReconcileActionRefundOwed, paymentRefundOwedResolvingActions
	}
	return PaymentReconcileActionSaleOwed, paymentSaleOwedResolvingActions
}

// The store's payments, or with refund its refunds, that are owed and not settled yet, oldest first, at most limit.
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetUnresolvedPaymentOwedEventsInConn(connOwner server.PgConn, ctx context.Context, store string, refund bool, limit int) []*PaymentReconciliationEvent {
	action, resolvingActions := paymentOwedActions(refund)
	return getUnresolvedPaymentReconcileEventsInConn(connOwner, ctx, store, action, resolvingActions, limit)
}

// Whether the store's payment, or with refund its refund, was settled already: credited, given to support, ended, or
// found moot. A run keeps none of these again.
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func PaymentOwedSettledInConn(connOwner server.PgConn, ctx context.Context, store string, refund bool, evidence string) (settled bool) {
	_, resolvingActions := paymentOwedActions(refund)
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM payment_reconciliation_event
				WHERE store = $1 AND evidence = $2 AND action = ANY($3::text[]) AND NOT dry_run
			)
		`, store, evidence, resolvingActions).Scan(&settled))
	})
	return
}

// The compute ledger's lot of a store's payment, nil where none was credited or this binary links no ledger.
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func ComputeStoreLotInConn(connOwner server.PgConn, ctx context.Context, market sidecarmodel.ComputeMarket, marketRef string) (lot *sidecarmodel.ComputeLot) {
	if !server.SidecarMgC1Linked() || marketRef == "" {
		return nil
	}
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		found, err := sidecarmodel.ComputeLotByMarketRefInTx(operator.GlobalEnv(), ctx, core.DbTxOf(tx), market, marketRef, false)
		server.Raise(err)
		lot = found
	}, server.TxReadCommitted)
	return
}
