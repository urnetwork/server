// The recorded actual fee of an operator transaction, and a recorded conflict
// about one. Nothing writes these rows any more; the rows there are keep their
// effect on the operator's gas allowance.
package model

import (
	"context"
	"errors"

	"github.com/urnetwork/server/v2026"
)

var ErrStNativeFeeConflict = errors.New("authenticated native fee outcome conflicts; original liability is held")

// Both pre-sign and broadcast admission call this under their existing intent
// lock. A stale nonterminal receipt journal cannot reopen a proved spent nonce.
func stGasRequireUnsettled(ctx context.Context, tx server.PgTx, intentId server.Id) {
	var settled bool
	server.Raise(tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM st_operator_native_fee_settlement WHERE intent_id=$1) OR EXISTS(SELECT 1 FROM st_transaction_intent original JOIN st_operator_gas_account account ON account.chain_id=original.chain_id AND account.genesis_hash=original.genesis_hash AND account.from_address=original.from_address JOIN st_operator_native_fee_hold hold ON hold.scope_key=account.scope_key WHERE original.intent_id=$1)`, intentId).Scan(&settled))
	if settled {
		panic(errors.Join(ErrStOperatorGasAllowance, errors.New("native fee nonce is consumed or its original scope has an unresolved conflict")))
	}
}

// Pending pre-sign reservations also need this admission. The transaction
// closes before external signing; a concurrently produced signature must still
// be retained, while later broadcast rechecks the same settled-nonce boundary.
func RequireStTransactionGasUnsettled(ctx context.Context, intentId server.Id) (resultErr error) {
	defer recoverStGasError(&resultErr)
	if ctx == nil {
		return errors.New("native fee signing admission has no lifecycle owner")
	}
	server.Tx(ctx, func(tx server.PgTx) {
		// A conflict on another nonce writes this shared budget row, so an
		// older repeatable-read snapshot cannot miss a scope-wide hold.
		var scope string
		server.Raise(tx.QueryRow(ctx, `SELECT budget.scope_key FROM st_operator_gas_budget budget JOIN st_operator_gas_account account ON account.scope_key=budget.scope_key JOIN st_transaction_intent original ON original.chain_id=account.chain_id AND original.genesis_hash=account.genesis_hash AND original.from_address=account.from_address WHERE original.intent_id=$1 FOR SHARE OF budget`, intentId).Scan(&scope))
		var original server.Id
		server.Raise(tx.QueryRow(ctx, `SELECT intent_id FROM st_transaction_intent WHERE intent_id=$1 FOR SHARE`, intentId).Scan(&original))
		stGasRequireUnsettled(ctx, tx, intentId)
	})
	return nil
}

// The same nonce aggregation feeds admission and reporting. Retained attempt
// counts and original ceilings never decrease, including on a zero actual fee.
const stGasNonceChargesSql = `SELECT reservation.intent_id,reservation.logical_key,
 MAX(reservation.maximum_liability_wei) original_ceiling,
 CASE WHEN hold.intent_id IS NOT NULL THEN GREATEST(MAX(reservation.maximum_liability_wei),COALESCE(settlement.debit_wei,0),hold.maximum_debit_wei) ELSE COALESCE(settlement.debit_wei,MAX(reservation.maximum_liability_wei)) END charge,
 CASE WHEN hold.intent_id IS NOT NULL THEN 0 ELSE COALESCE(settlement.debit_wei,0) END paid,
 CASE WHEN hold.intent_id IS NOT NULL THEN GREATEST(MAX(reservation.maximum_liability_wei),COALESCE(settlement.debit_wei,0),hold.maximum_debit_wei) WHEN settlement.intent_id IS NULL THEN MAX(reservation.maximum_liability_wei) ELSE 0 END outstanding,
 settlement.intent_id IS NOT NULL AND hold.intent_id IS NULL settled,
 hold.intent_id IS NOT NULL held
 FROM st_operator_gas_reservation reservation
 LEFT JOIN st_operator_native_fee_settlement settlement ON settlement.intent_id=reservation.intent_id
 LEFT JOIN st_operator_native_fee_hold hold ON hold.intent_id=reservation.intent_id
 WHERE reservation.scope_key=$1
 GROUP BY reservation.intent_id,reservation.logical_key,settlement.intent_id,settlement.debit_wei,hold.intent_id,hold.maximum_debit_wei`
