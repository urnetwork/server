package model

// The reads behind the Solana reconcile's chain leg
// (controller/crypto_pay_solana_native.go, reconcileSolanaChainReferences):
// the USDC Solana Pay intents whose payment may have arrived without its
// Helius delivery.

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// An unpaid USDC Solana Pay intent, as the chain leg reads it.
type OpenSolanaPaymentReference struct {
	PaymentReference string    `json:"payment_reference"`
	CreateTime       time.Time `json:"create_time"`
}

// ListOpenSolanaPaymentReferencesInConn lists the USDC Solana Pay intents not
// yet paid (no tx_signature), made before createdBefore (a payment in flight
// is left to its webhook) and expiring after expiresAfter (a late payment is
// still credited: the webhook's search ignores the expiry), at most limit.
// Both the old endpoints' intents and the ones linked from crypto invoices are
// listed.
//
// They come newest first, those of one time by their reference. With after, the
// last intent an earlier run read, the list goes on behind it and then takes
// the rest from the newest down. So runs that each read a part of the list read
// all of it, one after the other, also while intents are made.
//
// Reuse the caller's PostgreSQL session; nil selects the outer acquisition
// boundary.
func ListOpenSolanaPaymentReferencesInConn(
	connOwner server.PgConn,
	ctx context.Context,
	createdBefore time.Time,
	expiresAfter time.Time,
	after *OpenSolanaPaymentReference,
	limit int,
) (references []*OpenSolanaPaymentReference) {
	references = []*OpenSolanaPaymentReference{}
	var afterCreateTime *time.Time
	var afterReference *string
	if after != nil {
		afterCreateTime = &after.CreateTime
		afterReference = &after.PaymentReference
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT payment_reference, created_at
				FROM solana_payment_intent
				WHERE tx_signature IS NULL
				  AND $2 < expires_at
				  AND created_at < $1
				ORDER BY
					COALESCE(
						created_at < $3::timestamp
						OR (created_at = $3::timestamp AND $4::text < payment_reference),
						false
					) DESC,
					created_at DESC,
					payment_reference
				LIMIT $5
			`,
			createdBefore,
			expiresAfter,
			afterCreateTime,
			afterReference,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				reference := &OpenSolanaPaymentReference{}
				server.Raise(result.Scan(&reference.PaymentReference, &reference.CreateTime))
				references = append(references, reference)
			}
		})
	})
	return
}

// IsUnfulfilledSolanaPaymentRecordedInConn reports whether a transaction is
// already recorded as an unfulfilled payment (the reconcile's first leg
// sweeps those). Reuse the caller's PostgreSQL session; nil selects the outer
// acquisition boundary.
func IsUnfulfilledSolanaPaymentRecordedInConn(connOwner server.PgConn, ctx context.Context, signature string) (recorded bool) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT 1 FROM solana_unfulfilled_payment WHERE tx_signature = $1`,
			signature,
		)
		server.WithPgResult(result, err, func() {
			recorded = result.Next()
		})
	})
	return
}
