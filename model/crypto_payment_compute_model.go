package model

// The crypto rail's compute credits invoices against the compute ledger's lots (controller/crypto_pay_compute.go;
// DESIGN-SECOND-PASS.md entry 23 §48.8): which credited invoices still owe their lot, and which invoices' lots a void
// or a payment gone from the chain has yet to reverse. The lot is derived from the invoice's own state, so a credit
// made where the ledger could not be written (a payment reconciliation run, which keeps one PostgreSQL session for its
// whole run) is caught up by the next sweep, and a sweep that runs twice changes nothing. These read compute_lot, an
// MG-C1 table: call them only where the binary links MG-C1 (server.SidecarMgC1Linked).

import (
	"context"

	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The rail's item for compute credits: an identifier, as controller.CryptoItemComputeCredits.
const cryptoItemComputeCredits = "compute_credits"

// The compute purpose is distinct from the renewal, balance, code and gift
// purposes, even for the same payment. Only the rail can derive this value.
func (self *CryptoUnlinkKeys) ComputeLotReference() string {
	return self.pointer("crypto-compute-lot").String()
}

// QD-1967. Replace the invoice id in the same transaction that removes
// its network, whether or not the lot was already reversed.
func unlinkCryptoComputeLotInTx(tx server.PgTx, ctx context.Context, id server.Id, keys *CryptoUnlinkKeys) {
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE compute_lot SET market_ref = $3 WHERE market = $1 AND market_ref = $2
	`, int16(sidecarmodel.ComputeMarketCrypto), id.String(), keys.ComputeLotReference()))
}

// ListCryptoComputeIntentsOwingLot is up to limit credited compute credits invoices of a network with no crypto lot
// under their id, oldest credit first.
func ListCryptoComputeIntentsOwingLot(ctx context.Context, limit int) []*CryptoPaymentIntent {
	intents := []*CryptoPaymentIntent{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT `+cryptoPaymentIntentColumns+` FROM crypto_payment_intent
			WHERE item = $1 AND credited_at IS NOT NULL AND voided_at IS NULL AND network_id IS NOT NULL
			  AND NOT EXISTS (
				SELECT 1 FROM compute_lot
				WHERE compute_lot.market = $2 AND compute_lot.market_ref = crypto_payment_intent.intent_id::text
			  )
			ORDER BY credited_at
			LIMIT $3`,
			cryptoItemComputeCredits,
			int16(sidecarmodel.ComputeMarketCrypto),
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				intents = append(intents, scanCryptoPaymentIntent(result))
			}
		})
	})
	return intents
}

// ListCryptoComputeIntentsOwingReversal is up to limit compute credits invoices whose crypto lot stands unreversed
// though the invoice was voided, or its credit was taken back because its payment left the chain (a receipt held for
// review as orphaned, the invoice no longer credited).
func ListCryptoComputeIntentsOwingReversal(ctx context.Context, limit int) []server.Id {
	intentIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT crypto_payment_intent.intent_id FROM crypto_payment_intent
			JOIN compute_lot
			  ON compute_lot.market = $2 AND compute_lot.market_ref = crypto_payment_intent.intent_id::text
			WHERE crypto_payment_intent.item = $1 AND compute_lot.reversed_time IS NULL
			  AND (
				crypto_payment_intent.voided_at IS NOT NULL
				OR (
					crypto_payment_intent.credited_at IS NULL AND EXISTS (
						SELECT 1 FROM crypto_payment_receipt
						WHERE crypto_payment_receipt.intent_id = crypto_payment_intent.intent_id
						  AND crypto_payment_receipt.state = $3 AND crypto_payment_receipt.review_reason = $4
					)
				)
			  )
			ORDER BY crypto_payment_intent.intent_id
			LIMIT $5`,
			cryptoItemComputeCredits,
			int16(sidecarmodel.ComputeMarketCrypto),
			CryptoReceiptStateReview,
			CryptoReviewReasonOrphaned,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var intentId server.Id
				server.Raise(result.Scan(&intentId))
				intentIds = append(intentIds, intentId)
			}
		})
	})
	return intentIds
}
