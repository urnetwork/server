package model

// Gift orders paid with Gamma: one open gift purchase per account
// (controller/gift_gamma_controller.go).
//
// Every gift order paid with Gamma has a Gamma purchase of its own, open for
// the intent's lifetime (a day), and every one draws on the account's one
// deposit hotkey. So a buyer who starts a gift with Gamma and then changes it
// (another order) or leaves for a card, and mints later, must never be charged
// for the purchase left behind, or for two orders. A new gift purchase voids
// the account's other open gift purchases in the transaction that records it
// (VoidOpenGammaGiftIntentsInTx), and POST /pay/gift/gamma-cancel voids an
// order's (CancelGammaGiftIntent). Neither touches a plan or data purchase,
// and neither voids a purchase whose spend is in flight: a pending charge in
// a spend batch (signed or submitted, which can still land) or a spent charge
// not yet credited, since a spend that lands for a voided intent is never
// credited. A gift started anew meanwhile waits for that one (WaitBeside), and
// replaces it if its charge fails (EndGammaPurchaseWaits); a cancel, and the same
// gift asked for again, are refused (payment_in_progress).
//
// A voided intent is never charged. The biller makes a charge only for an
// open intent (CreateGammaCharge, which share-locks the intent, so it is
// ordered with a void), puts only open intents' pending charges in no batch
// into a batch (ListUnbatchedGammaCharges, CreateGammaSpendBatch), and re-arms
// only open intents' skipped charges (ListSkippedGammaCharges,
// ReArmGammaCharge). The void locks the intents and their charges and moves
// every charge it can still reach to voided (GammaChargeVoided): a spend
// batch joins a charge by updating its row, so it is ordered with the void
// too, and a voided charge never joins a batch or is re-armed whatever an
// older snapshot read of its intent.

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/server/v2026"
)

// GammaGiftItem is the Pay with Gamma intent item of a gift order's codes, the
// coin rails' gift item.
const GammaGiftItem = "gift_pro_year"

// ListGammaGiftIntentsInFlight are the network's gift purchases with a spend in
// flight: a pending charge in a spend batch, or a spent charge whose intent is not
// yet credited. VoidOpenGammaGiftIntentsInTx decides again under its locks.
func ListGammaGiftIntentsInFlight(ctx context.Context, networkId server.Id) (intents []*GammaPaymentIntent) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT `+gammaPaymentIntentColumns+`
				FROM gamma_payment_intent
				WHERE network_id = $1
				  AND item = $2
				  AND credited_at IS NULL
				  AND voided_at IS NULL
				  AND EXISTS (
					SELECT 1
					FROM gamma_charge
					WHERE gamma_charge.intent_id = gamma_payment_intent.intent_id
					  AND `+gammaChargeInFlightSql+`
				  )
				ORDER BY create_time, intent_id
			`,
			networkId,
			GammaGiftItem,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				intents = append(intents, scanGammaPaymentIntent(result))
			}
		})
	})
	return
}

// GammaGiftOrder is a gift order paid with Gamma, and its purchase.
type GammaGiftOrder struct {
	Order  *GiftOrder
	Intent *GammaPaymentIntent
}

// ListGammaGiftOrders are the network's gift orders paid with Gamma whose
// purchase can still be charged (neither credited nor voided, and open at
// now), is being charged (neither credited nor voided, its spend in flight,
// whatever its expiry), or was paid (credited) at or after paidSince (nil for
// none): newest purchase first, at most limit. A voided purchase, by a newer
// gift purchase or a cancel, and one that expired unpaid with no spend in
// flight, are never charged, and are left out. Read on one connection, for
// GET /pay/gift/gamma-orders.
func ListGammaGiftOrders(ctx context.Context, networkId server.Id, now time.Time, paidSince *time.Time, limit int) (giftOrders []*GammaGiftOrder) {
	server.Db(ctx, func(conn server.PgConn) {
		intents := []*GammaPaymentIntent{}
		result, err := conn.Query(
			ctx,
			`
				SELECT `+gammaPaymentIntentColumns+`
				FROM gamma_payment_intent
				WHERE network_id = $1
				  AND item = $2
				  AND voided_at IS NULL
				  AND (
					(credited_at IS NULL AND $3 < expires_at)
					OR ($4::timestamp IS NOT NULL AND $4::timestamp <= credited_at)
					OR (
						credited_at IS NULL AND
						EXISTS (
							SELECT 1
							FROM gamma_charge
							WHERE gamma_charge.intent_id = gamma_payment_intent.intent_id
							  AND `+gammaChargeInFlightSql+`
						)
					)
				  )
				  AND EXISTS (
					SELECT 1
					FROM gift_order
					WHERE gift_order.gamma_intent_id = gamma_payment_intent.intent_id
				  )
				ORDER BY create_time DESC, intent_id DESC
				LIMIT $5
			`,
			networkId,
			GammaGiftItem,
			now,
			paidSince,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				intents = append(intents, scanGammaPaymentIntent(result))
			}
		})
		for _, intent := range intents {
			giftOrderId := getGiftOrderIdForInConn(conn, ctx, "gamma_intent_id", intent.IntentId)
			if giftOrderId == nil {
				// unlinked since the read
				continue
			}
			order := getGiftOrder(ctx, conn, *giftOrderId)
			if order == nil {
				continue
			}
			giftOrders = append(giftOrders, &GammaGiftOrder{
				Order:  order,
				Intent: intent,
			})
		}
	})
	return
}

// VoidOpenGammaGiftIntentsInTx voids the network's open gift purchases (item
// gift_pro_year, neither credited nor voided), in the caller's ReadCommitted
// transaction, which records the network's new gift purchase: it locks them
// and their charges first. One with a spend in flight is never voided: with beside
// the others are and the new purchase waits for it, without it nothing is written
// and the new purchase is refused. Plan and data purchases are never touched. The
// voided intents, and those in flight, are returned.
//
// The network's gift purchases are serialized by an advisory lock held to
// the end of the caller's transaction: of two made at once, the second reads
// the first's intent once it is committed, and voids it.
func VoidOpenGammaGiftIntentsInTx(tx server.PgTx, ctx context.Context, networkId server.Id, now time.Time, beside bool) (voided []server.Id, inFlight []server.Id) {
	lockGammaGiftPurchasesInTx(tx, ctx, networkId)
	// a statement after the lock: its snapshot is taken once the lock is held
	intentIds := lockOpenGammaGiftIntentsInTx(tx, ctx, networkId, nil)
	inFlight = lockGammaGiftChargesInFlightInTx(tx, ctx, intentIds)
	if 0 < len(inFlight) && !beside {
		return nil, inFlight
	}
	voided = slices.DeleteFunc(intentIds, func(intentId server.Id) bool {
		return slices.Contains(inFlight, intentId)
	})
	voidGammaGiftIntentsInTx(tx, ctx, voided, now)
	return voided, inFlight
}

// Serializes the network's gift purchases to the end of the transaction.
func lockGammaGiftPurchasesInTx(tx server.PgTx, ctx context.Context, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`/* gamma-gift-purchase-lock */ SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"gamma-gift-purchase:"+networkId.String(),
	))
}

// Locks the network's open gift intents (neither credited nor voided), only those of
// intentIds when it is not nil.
func lockOpenGammaGiftIntentsInTx(tx server.PgTx, ctx context.Context, networkId server.Id, intentIds []server.Id) (openIntentIds []server.Id) {
	result, err := tx.Query(
		ctx,
		`
			SELECT intent_id
			FROM gamma_payment_intent
			WHERE network_id = $1
			  AND item = $2
			  AND credited_at IS NULL
			  AND voided_at IS NULL
			  AND ($3::uuid[] IS NULL OR intent_id = ANY($3))
			ORDER BY intent_id
			FOR UPDATE
		`,
		networkId,
		GammaGiftItem,
		intentIds,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var intentId server.Id
			server.Raise(result.Scan(&intentId))
			openIntentIds = append(openIntentIds, intentId)
		}
	})
	return
}

// Voids those of the network's gift intents that are open and have no spend in
// flight, under the network's gift purchase lock.
func voidGammaGiftsNotInFlightInTx(tx server.PgTx, ctx context.Context, networkId server.Id, intentIds []server.Id, now time.Time) {
	openIntentIds := lockOpenGammaGiftIntentsInTx(tx, ctx, networkId, intentIds)
	inFlight := lockGammaGiftChargesInFlightInTx(tx, ctx, openIntentIds)
	voidGammaGiftIntentsInTx(tx, ctx, slices.DeleteFunc(openIntentIds, func(intentId server.Id) bool {
		return slices.Contains(inFlight, intentId)
	}), now)
}

// What cancelling an order's gift purchase did (CancelGammaGiftIntent).
const (
	// voided now: it can never be charged
	GammaGiftCancelVoided = "voided"
	// voided before (by a newer gift purchase, or a cancel)
	GammaGiftCancelClosed = "closed"
	// already credited: the order is paid
	GammaGiftCancelCredited = "credited"
	// its spend is in flight: it cannot be voided now
	GammaGiftCancelInFlight = "in_flight"
	// no such intent, or not a gift purchase
	GammaGiftCancelNotFound = "not_found"
)

// CancelGammaGiftIntent voids a gift order's Gamma purchase unless its spend is
// in flight, in its own ReadCommitted transaction, under the intent's and its
// charges' locks, and says what it did (GammaGiftCancel*). Only a gift
// purchase is ever voided here.
func CancelGammaGiftIntent(ctx context.Context, intentId server.Id, now time.Time) (outcome string) {
	server.Tx(ctx, func(tx server.PgTx) {
		outcome = GammaGiftCancelNotFound
		var found, credited, voided bool
		result, err := tx.Query(
			ctx,
			`
				SELECT credited_at IS NOT NULL, voided_at IS NOT NULL
				FROM gamma_payment_intent
				WHERE intent_id = $1 AND item = $2
				FOR UPDATE
			`,
			intentId,
			GammaGiftItem,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				found = true
				server.Raise(result.Scan(&credited, &voided))
			}
		})
		switch {
		case !found:
			return
		case credited:
			outcome = GammaGiftCancelCredited
			return
		case voided:
			outcome = GammaGiftCancelClosed
			return
		}
		if 0 < len(lockGammaGiftChargesInFlightInTx(tx, ctx, []server.Id{intentId})) {
			outcome = GammaGiftCancelInFlight
			return
		}
		voidGammaGiftIntentsInTx(tx, ctx, []server.Id{intentId}, now)
		outcome = GammaGiftCancelVoided
	}, server.TxReadCommitted)
	return
}

// Which of the open gift intents the caller has locked (FOR UPDATE) have a spend in
// flight, in its ReadCommitted transaction: their charges are locked, each read as
// committed now.
func lockGammaGiftChargesInFlightInTx(tx server.PgTx, ctx context.Context, intentIds []server.Id) (inFlight []server.Id) {
	result, err := tx.Query(
		ctx,
		`
			SELECT intent_id, `+gammaChargeInFlightSql+`
			FROM gamma_charge
			WHERE intent_id = ANY($1)
			ORDER BY reference
			FOR UPDATE
		`,
		intentIds,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var intentId server.Id
			var chargeInFlight bool
			server.Raise(result.Scan(&intentId, &chargeInFlight))
			if chargeInFlight {
				inFlight = append(inFlight, intentId)
			}
		}
	})
	return
}

// Voids open gift intents none of which has a spend in flight
// (lockGammaGiftChargesInFlightInTx, in the same transaction): every charge that
// can still be charged (a pending charge in no batch, or a skipped or failed one,
// which keeps its old batch id), and then the intents.
func voidGammaGiftIntentsInTx(tx server.PgTx, ctx context.Context, intentIds []server.Id, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gamma_charge
			SET state = 'voided', resolved_at = COALESCE(resolved_at, $2)
			WHERE intent_id = ANY($1)
			  AND (
				(state = 'pending' AND batch_id IS NULL)
				OR state IN ('skipped', 'failed')
			  )
		`,
		intentIds,
		now,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gamma_payment_intent
			SET voided_at = $2
			WHERE intent_id = ANY($1) AND credited_at IS NULL AND voided_at IS NULL
		`,
		intentIds,
		now,
	))
}
