package model

// Gift orders and their Pro gift codes (mmm/GIFTOFPRIVACY.md §5, §10.3,
// §10.6; server gift_schema.go).
//
// A gift order is one purchase of 1 to gift.max_quantity codes, each a year of
// URnetwork Pro from its redemption. The order is created before payment
// (pending), keyed to its Stripe Checkout session, crypto invoice or Pay with
// Gamma intent, and fulfilled once on payment (FulfillGiftOrderInTx): its
// codes are created, in order, as transfer_balance_code rows of kind pro_gift,
// keyed by the purchase event "<base>/gift/<n>" (base: the Stripe session id,
// "crypto/<intent id>" or "gamma/<intent id>"), so the existing refund
// clawback, which matches a session's or an invoice's id as a prefix, voids an
// order's unredeemed codes and ends its redeemed ones' grants. An order paid
// with Gamma is final sale: Gamma cannot be refunded, so nothing refunds or
// voids its codes (gift_refund_model.go). Codes are numbered from 0; for
// delivery "them", code n is recipient n's.
//
// A code is redeemable until its redeem-by, gift.redeemable_for after the start
// of the day it was bought (the code's end_time until it is redeemed, and the
// order's redeem_by always). Redemption is in RedeemBalanceCodeInTx
// (gift_redeem_model.go).

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/urnetwork/server/v2026"
)

const (
	GiftOrderStatusPending, GiftOrderStatusPaid, GiftOrderStatusRefunded = "pending", "paid", "refunded"
	GiftDeliveryMe, GiftDeliveryThem                                     = "me", "them"
	GiftRailStripe, GiftRailCrypto, GiftRailGamma                        = "stripe", "crypto", "gamma"
	BalanceCodeKindData, BalanceCodeKindProGift                          = "data", "pro_gift"
	// the renewal market of a redeemed gift. It carries its code's net
	// revenue, so the year's traffic is paid (gift_redeem_model.go), and stays
	// out of SubscriptionMarkets like manual: the recipient did not pay.
	SubscriptionMarketGift = "gift"
)

// The status of a code (GiftCodeStatus.Status).
const (
	GiftCodeStatusOk       = "ok"
	GiftCodeStatusRedeemed = "redeemed"
	GiftCodeStatusExpired  = "expired"
	GiftCodeStatusVoided   = "voided"
	GiftCodeStatusNotFound = "not_found"
)

// The PDF parts of an order (PutGiftOrderPdf): every card in one PDF, and for
// delivery "them" one card per recipient (GiftOrderPdfRecipientPart).
const GiftOrderPdfPartAll = "all"

// GiftOrderPdfRecipientPart is the part of recipient index's card, "r<index>".
func GiftOrderPdfRecipientPart(index int) string {
	return fmt.Sprintf("r%d", index)
}

var giftOrderPdfRecipientPartPattern = regexp.MustCompile(`^r(0|[1-9][0-9]{0,4})$`)

var (
	ErrGiftOrderNotFound   = errors.New("gift order not found")
	ErrGiftOrderNotPending = errors.New("gift order is no longer pending")
	ErrGiftOrderRefunded   = errors.New("gift order was refunded")
)

// The purchase event ids of an order's codes, "<base>/gift/<n>", must fit
// transfer_balance_code.purchase_event_id (varchar(128)), with room for five
// digits of n.
const giftPurchaseEventIdMaxLength = 128
const giftPurchaseEventBaseMaxLength = giftPurchaseEventIdMaxLength - len("/gift/") - 5

// The purchase event id of an order's code n.
func giftPurchaseEventId(base string, n int) string {
	return base + "/gift/" + strconv.Itoa(n)
}

type GiftOrder struct {
	GiftOrderId server.Id
	// the buyer's secret for the order's status and PDF (GetGiftOrderForToken).
	// Set by CreateGiftOrder only: the store keeps its SHA-256, so an order read
	// back has none.
	OrderToken string
	CreateTime time.Time
	Status     string
	PaidTime   *time.Time
	// when a refund ended the order, paid or not
	RefundedTime *time.Time
	Quantity     int
	// USD cents
	UnitPriceCents int64
	TotalCents     int64
	Rail           string
	// set while pending (SetGiftOrderStripeSessionId, SetGiftOrderCryptoIntentId,
	// SetGiftOrderGammaIntentIdInTx); a coin's invoice is unset again by the
	// unlink once final when its refund code was shown, else 30 days after
	// its credit, or 30 days on when never credited (an invoice that received
	// a payment it was not credited for is kept until the payment is
	// resolved), and a Gamma intent by the 30-day unlink
	StripeSessionId string
	CryptoIntentId  *server.Id
	GammaIntentId   *server.Id
	Delivery        string
	BuyerEmail      string
	// delivery "them": one address per gift, in code order
	Recipients []string
	// the buyer's local date (a time at 00:00 UTC on that date), sent at 9:00
	// in SendTimezone; nil sends right after payment
	SendOn *time.Time
	// the buyer's zone; "" for a browser that reported none (a date needs
	// one), once the order's emails went out (ClearSentGiftOrderTimezone),
	// and once its personal data is removed (RemoveGiftOrderPersonalData)
	SendTimezone string
	Message      string
	Signature    string
	Language     string
	Season       string
	// the "Made with Bittensor" line on the cards and friend emails
	BittensorFooter bool
	// the signed-in giver's network, whose referral each redeemer becomes
	ReferrerNetworkId *server.Id
	// the order's gifts sell below a single gift's price, so its codes may
	// not be redeemed by its buyer or by a network that was issued the
	// welcome offer (gift_discount_redeem_rule.go). Set by CreateGiftOrder
	// from the unit price; false for every order stored before the rule.
	DiscountRedeemRule bool
	// the combined PDF (part "all") is stored
	PdfReady bool

	// SHA-256 of the order token, as stored
	orderTokenHash []byte
}

// GiftCode is one code of a paid order.
type GiftCode struct {
	BalanceCodeId server.Id
	Secret        string
	// the last moment the code can be redeemed (exclusive)
	RedeemBy time.Time
	// delivery "them": the recipient the code is for (from 0); nil for "me"
	RecipientIndex *int
	Redeemed       bool
	Voided         bool
}

// CreateGiftOrder stores a new pending order with its recipients, and sets the
// order's GiftOrderId, OrderToken (a newCodeBase32 secret), CreateTime and
// Status pending. The caller has validated and priced it. Delivery "them"
// needs exactly Quantity recipients; recipients of delivery "me" are not kept.
// An empty Season is the configured one.
func CreateGiftOrder(ctx context.Context, order *GiftOrder) error {
	if order.Quantity < 1 {
		return fmt.Errorf("gift order quantity %d is below one", order.Quantity)
	}
	recipients := []string{}
	switch order.Delivery {
	case GiftDeliveryMe:
	case GiftDeliveryThem:
		if len(order.Recipients) != order.Quantity {
			return fmt.Errorf("gift order for %d gifts names %d recipients", order.Quantity, len(order.Recipients))
		}
		recipients = order.Recipients
	default:
		return fmt.Errorf("gift order delivery %q is unknown", order.Delivery)
	}
	switch order.Rail {
	case GiftRailStripe, GiftRailCrypto, GiftRailGamma:
	default:
		return fmt.Errorf("gift order rail %q is unknown", order.Rail)
	}
	if order.UnitPriceCents < 0 || order.TotalCents < 0 {
		return fmt.Errorf("gift order price is negative")
	}
	orderToken, err := newCodeBase32()
	if err != nil {
		return err
	}
	season := order.Season
	if season == "" {
		season = Gift().Season
	}
	// a pack below a single gift's price follows the discounted packs'
	// redeem rule (gift_discount_redeem_rule.go)
	discountRedeemRule := giftOrderDiscountRedeemRule(order.UnitPriceCents, Gift().UnitPriceCents(1))
	giftOrderId := server.NewId()
	createTime := server.NowUtc()
	var sendOn *time.Time
	if order.SendOn != nil {
		date := giftOrderDate(*order.SendOn)
		sendOn = &date
	}

	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO gift_order (
					gift_order_id,
					order_token_hash,
					create_time,
					status,
					quantity,
					unit_price_cents,
					total_cents,
					rail,
					delivery,
					buyer_email,
					send_on,
					send_timezone,
					message,
					signature,
					language,
					season,
					bittensor_footer,
					referrer_network_id,
					discount_redeem_rule
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
			`,
			giftOrderId,
			giftOrderTokenHash(orderToken),
			createTime,
			GiftOrderStatusPending,
			order.Quantity,
			order.UnitPriceCents,
			order.TotalCents,
			order.Rail,
			order.Delivery,
			order.BuyerEmail,
			sendOn,
			order.SendTimezone,
			order.Message,
			order.Signature,
			order.Language,
			season,
			order.BittensorFooter,
			order.ReferrerNetworkId,
			discountRedeemRule,
		))
		for index, email := range recipients {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO gift_order_recipient (
						gift_order_id,
						recipient_index,
						email
					)
					VALUES ($1, $2, $3)
				`,
				giftOrderId,
				index,
				email,
			))
		}
	})

	order.GiftOrderId = giftOrderId
	order.OrderToken = orderToken
	order.CreateTime = createTime
	order.Status = GiftOrderStatusPending
	order.PaidTime = nil
	order.Season = season
	order.SendOn = sendOn
	order.DiscountRedeemRule = discountRedeemRule
	order.PdfReady = false
	return nil
}

// The calendar date of t, as a time at 00:00 UTC.
func giftOrderDate(t time.Time) time.Time {
	year, month, day := t.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// The hour, in the buyer's zone, a scheduled delivery goes out on its date.
const GiftOrderDeliverHour = 9

// GiftOrderLocation is the zone an order's dates read in: the buyer's
// (send_timezone), else UTC.
func GiftOrderLocation(timezone string) *time.Location {
	name := strings.TrimSpace(timezone)
	if name == "" || name == "Local" {
		return time.UTC
	}
	location, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	return location
}

// GiftOrderDeliverTime is when a scheduled delivery goes out: 9:00 on the
// send-on date (a date, as 00:00 UTC) in the buyer's zone, at the zone's offset
// that day (daylight saving included).
func GiftOrderDeliverTime(sendOn time.Time, timezone string) time.Time {
	date := sendOn.UTC()
	return time.Date(date.Year(), date.Month(), date.Day(), GiftOrderDeliverHour, 0, 0, 0, GiftOrderLocation(timezone)).UTC()
}

// The zone whose day ends last, UTC-12.
var giftRedeemByZone = time.FixedZone("UTC-12", -12*60*60)

// GiftRedeemBy is the end of a code's redeem window that starts at windowStart
// (its delivery, or the payment): redeemable_for later, counted in whole
// calendar years in the buyer's zone when it is a whole number of 365-day years
// (so a year across a 29 February is still a year), then extended to the end of
// that last day in every zone: 00:00 of the next day at UTC-12 (12:00 UTC). The
// date it prints (GiftRedeemByDate) is so a whole day the code still works on
// everywhere, and the window is never shorter than redeemable_for.
func GiftRedeemBy(windowStart time.Time, redeemableFor time.Duration, location *time.Location) time.Time {
	year := 365 * 24 * time.Hour
	end := windowStart.In(location)
	if 0 < redeemableFor && redeemableFor%year == 0 {
		end = end.AddDate(int(redeemableFor/year), 0, 0)
	} else {
		end = end.Add(redeemableFor)
	}
	endYear, endMonth, endDay := end.Date()
	return time.Date(endYear, endMonth, endDay+1, 0, 0, 0, 0, giftRedeemByZone).UTC()
}

// GiftRedeemByDate is the last date a code whose window ends at redeemBy can
// be redeemed on for the whole day in every zone, as 00:00 UTC of that date:
// the date the cards, the emails and the redeem page show ("Redeem by"). A day
// ends last at UTC-12, so it is the day before redeemBy's date there; for a
// GiftRedeemBy cutoff, the window's last day in the buyer's zone. Format it as
// a date in UTC.
func GiftRedeemByDate(redeemBy time.Time) time.Time {
	cutoff := redeemBy.In(giftRedeemByZone)
	return time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day()-1, 0, 0, 0, 0, time.UTC)
}

// SetGiftOrderStripeSessionId keys a pending order to its Stripe Checkout
// session, whose completion fulfils it (GetGiftOrderIdForStripeSession). A
// session id too long to key the order's codes is refused before anyone pays.
func SetGiftOrderStripeSessionId(ctx context.Context, giftOrderId server.Id, sessionId string) error {
	return SetGiftOrderStripeSessionIdInConn(nil, ctx, giftOrderId, sessionId)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func SetGiftOrderStripeSessionIdInConn(connOwner server.PgConn, ctx context.Context, giftOrderId server.Id, sessionId string) error {
	if sessionId == "" {
		return errors.New("gift order stripe session id is empty")
	}
	if giftPurchaseEventBaseMaxLength < len(sessionId) {
		return fmt.Errorf("gift order stripe session id is longer than %d", giftPurchaseEventBaseMaxLength)
	}
	return setGiftOrderPaymentKeyInConn(connOwner, ctx, giftOrderId, "stripe_session_id", sessionId)
}

// SetGiftOrderCryptoIntentId keys a pending order to its crypto invoice,
// whose credit fulfils it (GetGiftOrderIdForCryptoIntent).
func SetGiftOrderCryptoIntentId(ctx context.Context, giftOrderId server.Id, intentId server.Id) error {
	return setGiftOrderPaymentKey(ctx, giftOrderId, "crypto_intent_id", intentId)
}

// SetGiftOrderGammaIntentIdInTx keys a pending order of rail gamma to its Pay
// with Gamma intent, whose credit fulfils it (GetGiftOrderIdForGammaIntent),
// in the transaction that records the intent (controller.GiftGammaIntent): the
// biller may charge an intent as soon as it is recorded, from a deposit that
// already holds the price, so an intent is never recorded without its order.
// An order that is not a pending gamma order without an intent is refused,
// and the caller's transaction must not commit the intent.
func SetGiftOrderGammaIntentIdInTx(tx server.PgTx, ctx context.Context, giftOrderId server.Id, intentId server.Id) error {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gift_order
			SET gamma_intent_id = $2
			WHERE
				gift_order_id = $1 AND
				rail = $3 AND
				status = $4 AND
				gamma_intent_id IS NULL
		`,
		giftOrderId,
		intentId,
		GiftRailGamma,
		GiftOrderStatusPending,
	))
	if tag.RowsAffected() == 1 {
		return nil
	}
	if giftOrderExistsInTx(tx, ctx, giftOrderId) {
		return fmt.Errorf("gift order %s is not a pending gamma order without an intent", giftOrderId)
	}
	return ErrGiftOrderNotFound
}

// Sets the column (a source literal) while the order is pending, or leaves it
// when it already holds the value.
func setGiftOrderPaymentKey(ctx context.Context, giftOrderId server.Id, column string, value any) error {
	return setGiftOrderPaymentKeyInConn(nil, ctx, giftOrderId, column, value)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func setGiftOrderPaymentKeyInConn(connOwner server.PgConn, ctx context.Context, giftOrderId server.Id, column string, value any) (returnErr error) {
	server.TxInConn(ctx, connOwner, func(tx server.PgTx) {
		returnErr = nil
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			fmt.Sprintf(
				`
					UPDATE gift_order
					SET %[1]s = $2
					WHERE
						gift_order_id = $1 AND
						(status = $3 OR %[1]s IS NOT DISTINCT FROM $2)
				`,
				column,
			),
			giftOrderId,
			value,
			GiftOrderStatusPending,
		))
		if tag.RowsAffected() != 0 {
			return
		}
		if giftOrderExistsInTx(tx, ctx, giftOrderId) {
			returnErr = ErrGiftOrderNotPending
		} else {
			returnErr = ErrGiftOrderNotFound
		}
	})
	return
}

func giftOrderExistsInTx(tx server.PgTx, ctx context.Context, giftOrderId server.Id) (exists bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM gift_order WHERE gift_order_id = $1)`,
		giftOrderId,
	).Scan(&exists))
	return
}

// GetGiftOrder is the order with its recipients, nil when there is none.
func GetGiftOrder(ctx context.Context, giftOrderId server.Id) *GiftOrder {
	return GetGiftOrderInConn(nil, ctx, giftOrderId)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetGiftOrderInConn(connOwner server.PgConn, ctx context.Context, giftOrderId server.Id) (order *GiftOrder) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		order = getGiftOrder(ctx, conn, giftOrderId)
	})
	return
}

func getGiftOrder(ctx context.Context, query server.PgCanQuery, giftOrderId server.Id) *GiftOrder {
	var order *GiftOrder
	result, err := query.Query(
		ctx,
		`
			SELECT
				order_token_hash,
				create_time,
				status,
				paid_time,
				refunded_time,
				quantity,
				unit_price_cents,
				total_cents,
				rail,
				COALESCE(stripe_session_id, ''),
				crypto_intent_id,
				gamma_intent_id,
				delivery,
				buyer_email,
				send_on,
				send_timezone,
				message,
				signature,
				language,
				season,
				bittensor_footer,
				referrer_network_id,
				discount_redeem_rule,
				EXISTS (
					SELECT 1
					FROM gift_order_pdf
					WHERE
						gift_order_pdf.gift_order_id = gift_order.gift_order_id AND
						gift_order_pdf.part = $2
				)
			FROM gift_order
			WHERE gift_order_id = $1
		`,
		giftOrderId,
		GiftOrderPdfPartAll,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			order = &GiftOrder{
				GiftOrderId: giftOrderId,
			}
			server.Raise(result.Scan(
				&order.orderTokenHash,
				&order.CreateTime,
				&order.Status,
				&order.PaidTime,
				&order.RefundedTime,
				&order.Quantity,
				&order.UnitPriceCents,
				&order.TotalCents,
				&order.Rail,
				&order.StripeSessionId,
				&order.CryptoIntentId,
				&order.GammaIntentId,
				&order.Delivery,
				&order.BuyerEmail,
				&order.SendOn,
				&order.SendTimezone,
				&order.Message,
				&order.Signature,
				&order.Language,
				&order.Season,
				&order.BittensorFooter,
				&order.ReferrerNetworkId,
				&order.DiscountRedeemRule,
				&order.PdfReady,
			))
		}
	})
	if order == nil {
		return nil
	}

	order.Recipients = []string{}
	result, err = query.Query(
		ctx,
		`
			SELECT email
			FROM gift_order_recipient
			WHERE gift_order_id = $1
			ORDER BY recipient_index
		`,
		giftOrderId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var email string
			server.Raise(result.Scan(&email))
			order.Recipients = append(order.Recipients, email)
		}
	})
	return order
}

// How long an order's token opens it (its status and its cards): past the
// order's codes' window from purchase (gift.redeemable_for, a year) and a
// scheduled delivery, and no longer.
const GiftOrderTokenLifetime = 400 * 24 * time.Hour

// The stored form of an order token: its SHA-256, so a read of the table does
// not open the order.
func giftOrderTokenHash(token string) []byte {
	hash := sha256.Sum256([]byte(token))
	return hash[:]
}

// GetGiftOrderForToken is GetGiftOrder for the holder of the order's token: the
// token's SHA-256 is compared with the stored one in constant time. nil on a
// mismatch, no order, or an order made more than GiftOrderTokenLifetime ago.
func GetGiftOrderForToken(ctx context.Context, giftOrderId server.Id, token string) *GiftOrder {
	order := GetGiftOrder(ctx, giftOrderId)
	if order == nil || token == "" {
		return nil
	}
	if subtle.ConstantTimeCompare(order.orderTokenHash, giftOrderTokenHash(token)) != 1 {
		return nil
	}
	if order.CreateTime.Add(GiftOrderTokenLifetime).Before(server.NowUtc()) {
		return nil
	}
	return order
}

// GetGiftOrderIdForStripeSession is the order keyed to the session, nil when
// none is: a Checkout session that is not a gift's.
func GetGiftOrderIdForStripeSession(ctx context.Context, sessionId string) *server.Id {
	return GetGiftOrderIdForStripeSessionInConn(nil, ctx, sessionId)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func GetGiftOrderIdForStripeSessionInConn(connOwner server.PgConn, ctx context.Context, sessionId string) *server.Id {
	if sessionId == "" {
		return nil
	}
	return getGiftOrderIdForInConn(connOwner, ctx, "stripe_session_id", sessionId)
}

// PendingStripeGiftOrder is a card order the payment reconciler reads from
// Stripe (ListPendingStripeGiftOrdersInConn).
type PendingStripeGiftOrder struct {
	GiftOrderId     server.Id
	StripeSessionId string
	CreateTime      time.Time
	TotalCents      int64
}

// The payment_reconciliation_event actions of store stripe that settle a card
// order's Checkout session for good, each recorded once per session (evidence
// the session id): the session expired (the reconciler read it,
// PaymentReconcileActionCheckoutExpired) or its delayed payment failed (the
// checkout.session.async_payment_failed webhook,
// PaymentReconcileActionPaymentFailed), so it can never be paid; or it was
// paid and its charge was refunded, or a dispute of it lost, before the order
// was fulfilled (the reconciler read it, PaymentReconcileActionRefunded), so
// it is never fulfilled. A dispute that holds the funds settles nothing: the
// reconciler reads the order again, inside its window, until the dispute
// closes, and a won close fulfils it through the webhook; so a disputed
// record of an earlier server leaves its order to be read again. The
// webhooks' own refunded and disputed records name a refund or a dispute,
// never a session. A session that paid another amount or currency than its
// order (store gift, PaymentReconcileActionCreditUnfulfillable, reason
// gift_payment_mismatch) is settled too. An operator settles the paid ones,
// and no read of Stripe changes them.
var stripeGiftCheckoutSettledActions = []string{
	PaymentReconcileActionCheckoutExpired,
	PaymentReconcileActionPaymentFailed,
	PaymentReconcileActionRefunded,
}

// ListPendingStripeGiftOrdersInConn lists the card orders still pending that
// were made in [createdFrom, createdBefore) and are keyed to a Checkout
// session that no settled record names (stripeGiftCheckoutSettledActions, and
// a gift credit_unfulfillable), at most limit, newest first or oldest first.
// The hourly payment reconciler reads each one's session from Stripe
// (controller/payment_reconcile_gift.go). A settled record is written after
// its order was made, so only records from createdFrom on are read.
func ListPendingStripeGiftOrdersInConn(
	connOwner server.PgConn,
	ctx context.Context,
	createdFrom time.Time,
	createdBefore time.Time,
	newestFirst bool,
	limit int,
) (orders []*PendingStripeGiftOrder) {
	// a source literal, never input
	orderBy := "gift_order.create_time, gift_order.gift_order_id"
	if newestFirst {
		orderBy = "gift_order.create_time DESC, gift_order.gift_order_id DESC"
	}
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					gift_order.gift_order_id,
					gift_order.stripe_session_id,
					gift_order.create_time,
					gift_order.total_cents
				FROM gift_order
				WHERE
					gift_order.rail = $1 AND
					gift_order.status = $2 AND
					gift_order.stripe_session_id IS NOT NULL AND
					$3 <= gift_order.create_time AND
					gift_order.create_time < $4 AND
					NOT EXISTS (
						SELECT 1
						FROM payment_reconciliation_event event
						WHERE
							(
								(event.store = $5 AND event.action = ANY($6)) OR
								(event.store = $7 AND event.action = $8)
							) AND
							event.evidence = gift_order.stripe_session_id AND
							NOT event.dry_run AND
							$3 <= event.event_time
					)
				ORDER BY `+orderBy+`
				LIMIT $9
			`,
			GiftRailStripe,
			GiftOrderStatusPending,
			createdFrom.UTC(),
			createdBefore.UTC(),
			SubscriptionMarketStripe,
			stripeGiftCheckoutSettledActions,
			SubscriptionMarketGift,
			PaymentReconcileActionCreditUnfulfillable,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				order := &PendingStripeGiftOrder{}
				server.Raise(result.Scan(
					&order.GiftOrderId,
					&order.StripeSessionId,
					&order.CreateTime,
					&order.TotalCents,
				))
				orders = append(orders, order)
			}
		})
	})
	return
}

// GetGiftOrderIdForCryptoIntent is the order keyed to the invoice, nil when
// none is.
func GetGiftOrderIdForCryptoIntent(ctx context.Context, intentId server.Id) *server.Id {
	return GetGiftOrderIdForCryptoIntentInConn(nil, ctx, intentId)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition
// boundary. The payment reconciler's crypto legs credit a gift invoice on the
// session that holds their run lock.
func GetGiftOrderIdForCryptoIntentInConn(connOwner server.PgConn, ctx context.Context, intentId server.Id) *server.Id {
	return getGiftOrderIdForInConn(connOwner, ctx, "crypto_intent_id", intentId)
}

// GetGiftOrderIdForGammaIntent is the order keyed to the Pay with Gamma
// intent, nil when none is.
func GetGiftOrderIdForGammaIntent(ctx context.Context, intentId server.Id) *server.Id {
	return getGiftOrderIdFor(ctx, "gamma_intent_id", intentId)
}

// The order whose column (a source literal) holds value.
func getGiftOrderIdFor(ctx context.Context, column string, value any) *server.Id {
	return getGiftOrderIdForInConn(nil, ctx, column, value)
}

// Reuse the caller's PostgreSQL session; nil selects the outer acquisition boundary.
func getGiftOrderIdForInConn(connOwner server.PgConn, ctx context.Context, column string, value any) (giftOrderId *server.Id) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			fmt.Sprintf(`SELECT gift_order_id FROM gift_order WHERE %s = $1`, column),
			value,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&giftOrderId))
			}
		})
	})
	return
}

// The order as fulfilment reads it under its row lock.
type giftOrderFulfilment struct {
	status            string
	quantity          int
	unitPriceCents    int64
	rail              string
	delivery          string
	sendOn            *time.Time
	sendTimezone      string
	buyerEmail        string
	referrerNetworkId *server.Id
	purchaseEventBase *string
	stripeSessionId   *string
	cryptoIntentId    *server.Id
	gammaIntentId     *server.Id
}

// Whether base keys the order's codes where its payment's own records find
// them: the order's Stripe session, "crypto/<intent>" of its invoice
// (CryptoPaymentPurchaseEventId), or "gamma/<intent>" of its Pay with Gamma
// intent (GammaPaymentPurchaseEventId), when the order holds one.
func (self *giftOrderFulfilment) keysPurchaseEvent(base string) bool {
	if self.stripeSessionId == nil && self.cryptoIntentId == nil && self.gammaIntentId == nil {
		return true
	}
	return (self.stripeSessionId != nil && *self.stripeSessionId == base) ||
		(self.cryptoIntentId != nil && CryptoPaymentPurchaseEventId(*self.cryptoIntentId) == base) ||
		(self.gammaIntentId != nil && GammaPaymentPurchaseEventId(*self.gammaIntentId) == base)
}

// FulfillGiftOrderInTx fulfils a paid order, in the caller's transaction: it
// creates Quantity pro_gift codes (purchase_event_id "<base>/gift/<n>",
// purchase_email the buyer, the net revenue split between them to the nano
// cent, the referrer from the order, redeemable for gift.redeemable_for from
// the start of now's day), assigns them to the recipients in order (delivery
// "them"), and marks the order paid.
//
// Idempotent under the order's row lock: an order already paid for the same
// purchase event returns its codes with newlyPaid false, so a redelivered
// webhook creates nothing and queues nothing again. The codes are made by the
// existing code-creation path (CreateBalanceCodeInTx), so UNIQUE
// (purchase_event_id) holds for them like every code.
//
// purchaseEventBase is the order's Stripe session id,
// CryptoPaymentPurchaseEventId of its invoice, or GammaPaymentPurchaseEventId
// of its Gamma intent: the scope its refund claws back
// (ClawbackBalanceCodesForPurchaseEventInTx; a Gamma order is never refunded).
// A base that is none of them, for an order keyed to a session, an invoice or
// an intent, is refused.
//
// An error before anything is written (no such order, a refunded order, an
// order paid for another purchase event, no gift config) is returned; the
// caller must not commit a payment it could not fulfil. A failure after the
// first write raises, so the transaction cannot commit half an order.
func FulfillGiftOrderInTx(
	tx server.PgTx,
	ctx context.Context,
	giftOrderId server.Id,
	purchaseEventBase string,
	netRevenueNanoCents int64,
	now time.Time,
) (codes []*GiftCode, newlyPaid bool, err error) {
	if purchaseEventBase == "" || giftPurchaseEventBaseMaxLength < len(purchaseEventBase) {
		return nil, false, fmt.Errorf("gift order purchase event %q is empty or too long", purchaseEventBase)
	}
	if netRevenueNanoCents < 0 {
		return nil, false, fmt.Errorf("gift order net revenue %d is negative", netRevenueNanoCents)
	}
	now = now.UTC()

	var order *giftOrderFulfilment
	result, queryErr := tx.Query(
		ctx,
		`
			SELECT
				status,
				quantity,
				unit_price_cents,
				rail,
				delivery,
				send_on,
				send_timezone,
				buyer_email,
				referrer_network_id,
				purchase_event_base,
				stripe_session_id,
				crypto_intent_id,
				gamma_intent_id
			FROM gift_order
			WHERE gift_order_id = $1
			FOR UPDATE
		`,
		giftOrderId,
	)
	server.WithPgResult(result, queryErr, func() {
		if result.Next() {
			order = &giftOrderFulfilment{}
			server.Raise(result.Scan(
				&order.status,
				&order.quantity,
				&order.unitPriceCents,
				&order.rail,
				&order.delivery,
				&order.sendOn,
				&order.sendTimezone,
				&order.buyerEmail,
				&order.referrerNetworkId,
				&order.purchaseEventBase,
				&order.stripeSessionId,
				&order.cryptoIntentId,
				&order.gammaIntentId,
			))
		}
	})
	if order == nil {
		return nil, false, ErrGiftOrderNotFound
	}
	switch order.status {
	case GiftOrderStatusRefunded:
		return nil, false, ErrGiftOrderRefunded
	case GiftOrderStatusPaid:
		if order.purchaseEventBase == nil || *order.purchaseEventBase != purchaseEventBase {
			return nil, false, fmt.Errorf("gift order %s was fulfilled for another purchase event", giftOrderId)
		}
		return getGiftOrderCodes(ctx, tx, giftOrderId), false, nil
	case GiftOrderStatusPending:
	default:
		return nil, false, fmt.Errorf("gift order %s has the unknown status %q", giftOrderId, order.status)
	}
	if !order.keysPurchaseEvent(purchaseEventBase) {
		// a refund of the order's session or invoice would never find these codes
		return nil, false, fmt.Errorf("gift order %s is not paid by the purchase event %q", giftOrderId, purchaseEventBase)
	}
	if order.quantity < 1 {
		return nil, false, fmt.Errorf("gift order %s has no gifts", giftOrderId)
	}
	config := Gift()
	if config.ProDuration <= 0 || config.RedeemableFor <= 0 {
		// with no pro.yml gift block there is no year to give: refuse loudly
		// rather than make codes that grant nothing or expire on arrival
		return nil, false, fmt.Errorf("gift order %s cannot be fulfilled: pro.yml has no gift pro_duration or redeemable_for", giftOrderId)
	}

	// usable from the start of the purchase day; redeemable for redeemable_for
	// from delivery (GiftRedeemBy): 9:00 on the chosen date in the buyer's zone
	// for delivery "them" with a date, else the payment
	dayStart := giftOrderDate(now)
	windowStart := now
	if order.delivery == GiftDeliveryThem && order.sendOn != nil {
		if deliverTime := GiftOrderDeliverTime(*order.sendOn, order.sendTimezone); now.Before(deliverTime) {
			windowStart = deliverTime
		}
	}
	redeemBy := GiftRedeemBy(windowStart, config.RedeemableFor, GiftOrderLocation(order.sendTimezone))
	proDurationSeconds := int64(config.ProDuration / time.Second)

	revenueBase := netRevenueNanoCents / int64(order.quantity)
	revenueRemainder := netRevenueNanoCents % int64(order.quantity)

	codes = make([]*GiftCode, 0, order.quantity)
	for n := 0; n < order.quantity; n += 1 {
		revenue := revenueBase
		if int64(n) < revenueRemainder {
			revenue += 1
		}
		purchaseRecord, marshalErr := json.Marshal(map[string]any{
			"gift_order_id":    giftOrderId,
			"gift_index":       n,
			"quantity":         order.quantity,
			"unit_price_cents": order.unitPriceCents,
			"rail":             order.rail,
		})
		server.Raise(marshalErr)
		balanceCode, created, createErr := CreateBalanceCodeInTx(
			tx,
			ctx,
			0,
			config.RedeemableFor,
			NanoCents(revenue),
			giftPurchaseEventId(purchaseEventBase, n),
			string(purchaseRecord),
			order.buyerEmail,
		)
		// past the first write: never commit part of an order. A raised error
		// never names the order: a coin's or Gamma's credit logs it beside its
		// payment's id, and the unlink forgets which order a payment paid
		// for
		server.Raise(createErr)
		if !created {
			server.Raise(fmt.Errorf("gift code %d: purchase event %s already has a code", n, balanceCode.PurchaseEventId))
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE transfer_balance_code
				SET
					kind = $2,
					pro_duration_seconds = $3,
					gift_order_id = $4,
					referrer_network_id = $5,
					start_time = $6,
					end_time = $7
				WHERE balance_code_id = $1
			`,
			balanceCode.BalanceCodeId,
			BalanceCodeKindProGift,
			proDurationSeconds,
			giftOrderId,
			order.referrerNetworkId,
			dayStart,
			redeemBy,
		))
		code := &GiftCode{
			BalanceCodeId: balanceCode.BalanceCodeId,
			Secret:        balanceCode.Secret,
			RedeemBy:      redeemBy,
		}
		if order.delivery == GiftDeliveryThem {
			recipientTag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE gift_order_recipient
					SET balance_code_id = $3
					WHERE gift_order_id = $1 AND recipient_index = $2
				`,
				giftOrderId,
				n,
				balanceCode.BalanceCodeId,
			))
			if recipientTag.RowsAffected() != 1 {
				server.Raise(fmt.Errorf("the gift order has no recipient %d", n))
			}
			recipientIndex := n
			code.RecipientIndex = &recipientIndex
		}
		codes = append(codes, code)
	}

	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gift_order
			SET
				status = $2,
				paid_time = $3,
				purchase_event_base = $4,
				redeem_by = $5
			WHERE gift_order_id = $1 AND status = $6
		`,
		giftOrderId,
		GiftOrderStatusPaid,
		now,
		purchaseEventBase,
		redeemBy,
		GiftOrderStatusPending,
	))
	return codes, true, nil
}

// GetGiftOrderCodes is the codes of a paid order in code order, with their
// state now; empty while the order is unpaid, nil when there is no order.
func GetGiftOrderCodes(ctx context.Context, giftOrderId server.Id) (codes []*GiftCode) {
	server.Db(ctx, func(conn server.PgConn) {
		codes = getGiftOrderCodes(ctx, conn, giftOrderId)
	})
	return
}

func getGiftOrderCodes(ctx context.Context, query server.PgCanQuery, giftOrderId server.Id) []*GiftCode {
	var found bool
	var quantity int
	var delivery string
	var purchaseEventBase *string
	var redeemBy *time.Time
	result, err := query.Query(
		ctx,
		`
			SELECT quantity, delivery, purchase_event_base, redeem_by
			FROM gift_order
			WHERE gift_order_id = $1
		`,
		giftOrderId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			found = true
			server.Raise(result.Scan(&quantity, &delivery, &purchaseEventBase, &redeemBy))
		}
	})
	if !found {
		return nil
	}
	codes := []*GiftCode{}
	if purchaseEventBase == nil {
		return codes
	}

	// by the purchase event's unique key: an order's codes are exactly these
	purchaseEventIds := make([]string, 0, quantity)
	indexes := map[string]int{}
	for n := 0; n < quantity; n += 1 {
		purchaseEventId := giftPurchaseEventId(*purchaseEventBase, n)
		purchaseEventIds = append(purchaseEventIds, purchaseEventId)
		indexes[purchaseEventId] = n
	}
	byIndex := make([]*GiftCode, quantity)
	result, err = query.Query(
		ctx,
		`
			SELECT
				balance_code_id,
				balance_code_secret,
				purchase_event_id,
				end_time,
				redeem_balance_id IS NOT NULL,
				cancel_time IS NOT NULL
			FROM transfer_balance_code
			WHERE
				purchase_event_id = ANY($1) AND
				gift_order_id = $2
		`,
		purchaseEventIds,
		giftOrderId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			code := &GiftCode{}
			var purchaseEventId string
			var endTime time.Time
			server.Raise(result.Scan(
				&code.BalanceCodeId,
				&code.Secret,
				&purchaseEventId,
				&endTime,
				&code.Redeemed,
				&code.Voided,
			))
			n, ok := indexes[purchaseEventId]
			if !ok {
				continue
			}
			// the code's window until it is redeemed; a redeemed code's window
			// is its Pro year, and its redeem-by the order's
			code.RedeemBy = endTime
			if code.Redeemed && redeemBy != nil {
				code.RedeemBy = *redeemBy
			}
			if delivery == GiftDeliveryThem {
				recipientIndex := n
				code.RecipientIndex = &recipientIndex
			}
			byIndex[n] = code
		}
	})
	for _, code := range byIndex {
		if code != nil {
			codes = append(codes, code)
		}
	}
	return codes
}

// SetGiftOrderRefundedInTx marks an order refunded, in the refund's
// transaction. The refund's clawback (ClawbackBalanceCodesForPurchaseEventInTx
// on the session or invoice) voids its unredeemed codes and ends its redeemed
// codes' grants; this records the order's own state. Marking an order that is
// already refunded changes nothing.
func SetGiftOrderRefundedInTx(tx server.PgTx, ctx context.Context, giftOrderId server.Id) error {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE gift_order
			SET
				status = $2,
				refunded_time = $3
			WHERE gift_order_id = $1 AND status <> $2
		`,
		giftOrderId,
		GiftOrderStatusRefunded,
		server.NowUtc(),
	))
	if tag.RowsAffected() == 0 && !giftOrderExistsInTx(tx, ctx, giftOrderId) {
		return ErrGiftOrderNotFound
	}
	return nil
}

// PutGiftOrderPdf stores (or replaces) one PDF of an order: part "all", every
// card (which makes the order PdfReady), or "r<index>", recipient index's card.
func PutGiftOrderPdf(ctx context.Context, giftOrderId server.Id, part string, pdf []byte) (returnErr error) {
	if len(pdf) == 0 {
		return errors.New("gift order pdf is empty")
	}
	recipientIndex := -1
	if part != GiftOrderPdfPartAll {
		match := giftOrderPdfRecipientPartPattern.FindStringSubmatch(part)
		if match == nil {
			return fmt.Errorf("gift order pdf part %q is not \"all\" or \"r<index>\"", part)
		}
		recipientIndex, _ = strconv.Atoi(match[1])
	}
	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = nil
		var quantity int
		var found bool
		result, err := tx.Query(
			ctx,
			`SELECT quantity FROM gift_order WHERE gift_order_id = $1`,
			giftOrderId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				found = true
				server.Raise(result.Scan(&quantity))
			}
		})
		if !found {
			returnErr = ErrGiftOrderNotFound
			return
		}
		if quantity <= recipientIndex {
			returnErr = fmt.Errorf("gift order pdf part %q is past the order's %d gifts", part, quantity)
			return
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO gift_order_pdf (
					gift_order_id,
					part,
					pdf,
					create_time
				)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (gift_order_id, part) DO UPDATE
				SET
					pdf = EXCLUDED.pdf,
					create_time = EXCLUDED.create_time
			`,
			giftOrderId,
			part,
			pdf,
			server.NowUtc(),
		))
	})
	return
}

// GetGiftOrderPdf is one stored PDF of an order, nil when it is not stored.
func GetGiftOrderPdf(ctx context.Context, giftOrderId server.Id, part string) (pdf []byte) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT pdf FROM gift_order_pdf WHERE gift_order_id = $1 AND part = $2`,
			giftOrderId,
			part,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&pdf))
			}
		})
	})
	return
}

// RemoveGiftOrderPersonalData is an order's retention (§10.6): its PDFs are
// deleted and its message, signature, buyer's zone and recipient emails
// blanked. The codes and the buyer's email, which is every code's purchase
// email, stay.
func RemoveGiftOrderPersonalData(ctx context.Context, giftOrderId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM gift_order_pdf WHERE gift_order_id = $1`,
			giftOrderId,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE gift_order SET message = '', signature = '', send_timezone = '' WHERE gift_order_id = $1`,
			giftOrderId,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE gift_order_recipient SET email = '' WHERE gift_order_id = $1`,
			giftOrderId,
		))
	})
}

// The account message template of the buyer's gift email (the controller's
// gift_cards_buyer).
const giftCardsBuyerTemplateName = "gift_cards_buyer"

// ClearSentGiftOrderTimezone blanks the buyer's zone of a paid order once its
// emails went out (owner decision 27, 2026-12-11): the zone only placed the
// friends' 9:00 on the buyer's date. The caller checks that each of the
// order's emails was owed and went out (the controller's
// giftOrderLastEmailTime); the zone stays while one of them is still owed in
// the outbox, and while a restoration may still owe one again: while one of
// the order's codes is voided, or its year ended, by a refund, a dispute or
// an orphaned payment (gift_code_void), as a restoration owes a withdrawn
// friend's email again by when it was due. cleared is true when it blanked
// the zone.
func ClearSentGiftOrderTimezone(ctx context.Context, giftOrderId server.Id) (cleared bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE gift_order
				SET send_timezone = ''
				WHERE
					gift_order_id = $1 AND
					status = $2 AND
					send_timezone <> '' AND
					NOT EXISTS (
						SELECT 1 FROM gift_code_void
						WHERE gift_code_void.gift_order_id = gift_order.gift_order_id
					) AND
					NOT EXISTS (
						SELECT 1 FROM account_message_outbox message
						WHERE
							message.deliver_time IS NOT NULL AND
							message.sent_time IS NULL AND
							message.abandon_time IS NULL AND
							message.template_name = ANY($3) AND
							message.template_json ->> 'gift_order_id' = $1::text
					)
			`,
			giftOrderId,
			GiftOrderStatusPaid,
			[]string{giftCardsBuyerTemplateName, giftCardFriendTemplateName},
		))
		cleared = tag.RowsAffected() == 1
	})
	return
}

// RemoveGiftOrderBuyerEmail blanks the buyer's address of an order that was
// never paid and that nothing can need again: one paid by card still pending
// (a Stripe Checkout session expires within a day, so it can never be paid),
// or one of any rail refunded before it was ever paid. Retention, 30 days
// after the order was made or refunded, beside RemoveGiftOrderPersonalData. An
// order once paid (refunded since or not), a pending crypto order (a late coin
// payment can still go to review) and a pending Gamma order (a charge sent
// before its intent expired can still land) keep theirs until the 30-day
// unlink passes them (ClearUnlinkedGiftOrderBuyerEmail).
func RemoveGiftOrderBuyerEmail(ctx context.Context, giftOrderId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE gift_order
				SET buyer_email = ''
				WHERE
					gift_order_id = $1 AND
					paid_time IS NULL AND
					(
						(status = $2 AND rail = $3) OR
						status = $4
					)
			`,
			giftOrderId,
			GiftOrderStatusPending,
			GiftRailStripe,
			GiftOrderStatusRefunded,
		))
	})
}

// GiftCodeStatus is what a code is, without redeeming it. Status is ok,
// redeemed, expired, voided (refunded) or not_found. ProDays and RedeemBy are
// set for a gift code; a data code has no redeem-by.
type GiftCodeStatus struct {
	Kind     string
	Status   string
	ProDays  int64
	RedeemBy *time.Time
}

// CheckGiftCode is the status of the code with secret, of either kind.
func CheckGiftCode(ctx context.Context, secret string) *GiftCodeStatus {
	var code *balanceCodeState
	server.Db(ctx, func(conn server.PgConn) {
		code = getBalanceCodeState(ctx, conn, secret)
	})
	return balanceCodeStatusOf(code, server.NowUtc())
}

// A code as the redeem and check paths read it, whatever its state.
type balanceCodeState struct {
	BalanceCode
	kind              string
	proDuration       time.Duration
	giftOrderId       *server.Id
	referrerNetworkId *server.Id
	redeemed          bool
	cancelled         bool
	// the order's redeem-by, for a gift code
	orderRedeemBy *time.Time
	// the order follows the discounted packs' redeem rule
	// (gift_discount_redeem_rule.go); false for a data code and for an order
	// stored before the rule
	orderDiscountRedeemRule bool
}

func (self *balanceCodeState) isGift() bool {
	return self.kind == BalanceCodeKindProGift
}

// The last moment a gift code can be redeemed: its window's end until it is
// redeemed, and the order's after.
func (self *balanceCodeState) redeemBy() *time.Time {
	if !self.isGift() {
		return nil
	}
	if !self.redeemed {
		redeemBy := self.EndTime
		return &redeemBy
	}
	return self.orderRedeemBy
}

func (self *balanceCodeState) proDays() int64 {
	if !self.isGift() {
		return 0
	}
	return giftDurationDays(self.proDuration)
}

// getBalanceCodeState is the code with the secret, whatever its state, nil
// when there is none: the one lookup the redeem, check and check-code paths
// share. It tries the secret's forms in order (balanceCodeSecretCandidates),
// each one probe of the unique secret index, and stops at the first that
// matches: as given, so a legacy secret still matches exactly as it always
// did; then as typed from a card (separators removed, upper case), since every
// code made since newCodeBase32 is 26 upper-case base32 characters, which gift
// cards print in groups; then with the digits base32 never uses read as the
// letters a card's monospace face makes them look like.
func getBalanceCodeState(ctx context.Context, query server.PgCanQuery, secret string) *balanceCodeState {
	for _, candidate := range balanceCodeSecretCandidates(secret) {
		if code := getBalanceCodeStateForSecret(ctx, query, candidate); code != nil {
			return code
		}
	}
	return nil
}

// The forms of a typed secret to look up, in order, each once: the secret as
// given; normalized (normalizeBalanceCodeSecret); and normalized with 0, 1 and
// 8 read as O, I and B (unconfuseBalanceCodeSecret). base32 (A-Z, 2-7) has
// none of those digits, so the last form never turns one valid code into
// another; it comes after the plain normalized form so that a legacy secret
// with digits still matches however it is grouped or cased.
func balanceCodeSecretCandidates(secret string) []string {
	candidates := []string{secret}
	normalized := normalizeBalanceCodeSecret(secret)
	for _, candidate := range []string{normalized, unconfuseBalanceCodeSecret(normalized)} {
		if candidate != "" && !slices.Contains(candidates, candidate) {
			candidates = append(candidates, candidate)
		}
	}
	return candidates
}

// normalizeBalanceCodeSecret is the secret as a code is stored: without
// whitespace, dashes or dots, upper case.
func normalizeBalanceCodeSecret(secret string) string {
	var normalized strings.Builder
	for _, r := range secret {
		if unicode.IsSpace(r) || unicode.Is(unicode.Pd, r) || r == '.' {
			continue
		}
		normalized.WriteRune(r)
	}
	return strings.ToUpper(normalized.String())
}

// The digits a base32 secret never has, as the letters they pass for in the
// cards' monospace face (Geist Mono): 0 as O, 1 as I, 8 as B.
var balanceCodeSecretLookalikes = strings.NewReplacer("0", "O", "1", "I", "8", "B")

func unconfuseBalanceCodeSecret(secret string) string {
	return balanceCodeSecretLookalikes.Replace(secret)
}

func getBalanceCodeStateForSecret(ctx context.Context, query server.PgCanQuery, secret string) *balanceCodeState {
	var code *balanceCodeState
	result, err := query.Query(
		ctx,
		`
			SELECT
				code.balance_code_id,
				code.balance_code_secret,
				code.start_time,
				code.end_time,
				code.balance_byte_count,
				code.net_revenue_nano_cents,
				code.kind,
				COALESCE(code.pro_duration_seconds, 0),
				code.gift_order_id,
				code.referrer_network_id,
				code.redeem_balance_id IS NOT NULL,
				code.cancel_time IS NOT NULL,
				gift_order.redeem_by,
				COALESCE(gift_order.discount_redeem_rule, false)
			FROM transfer_balance_code code
			LEFT JOIN gift_order ON gift_order.gift_order_id = code.gift_order_id
			WHERE code.balance_code_secret = $1
		`,
		secret,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			code = &balanceCodeState{}
			var proDurationSeconds int64
			server.Raise(result.Scan(
				&code.BalanceCodeId,
				&code.Secret,
				&code.StartTime,
				&code.EndTime,
				&code.BalanceByteCount,
				&code.NetRevenue,
				&code.kind,
				&proDurationSeconds,
				&code.giftOrderId,
				&code.referrerNetworkId,
				&code.redeemed,
				&code.cancelled,
				&code.orderRedeemBy,
				&code.orderDiscountRedeemRule,
			))
			code.proDuration = time.Duration(proDurationSeconds) * time.Second
		}
	})
	return code
}

// The status of a code at now (nil: no such code). A data code has no
// redeem-by, so it never expires; a refunded code is voided, a refunded code
// that was redeemed stays redeemed.
func balanceCodeStatusOf(code *balanceCodeState, now time.Time) *GiftCodeStatus {
	if code == nil {
		return &GiftCodeStatus{Status: GiftCodeStatusNotFound}
	}
	status := &GiftCodeStatus{
		Kind:     code.kind,
		ProDays:  code.proDays(),
		RedeemBy: code.redeemBy(),
	}
	switch {
	case code.cancelled:
		status.Status = GiftCodeStatusVoided
	case code.redeemed:
		status.Status = GiftCodeStatusRedeemed
	case status.RedeemBy != nil && !now.Before(*status.RedeemBy):
		status.Status = GiftCodeStatusExpired
	default:
		status.Status = GiftCodeStatusOk
	}
	return status
}

// What a refused gift redeem or check says, by status.
func giftCodeStatusMessage(status string) string {
	switch status {
	case GiftCodeStatusRedeemed:
		return balanceCodeRedeemedMessage
	case GiftCodeStatusExpired:
		return balanceCodeExpiredMessage
	case GiftCodeStatusVoided:
		return balanceCodeVoidedMessage
	default:
		return balanceCodeUnknownMessage
	}
}

const (
	balanceCodeUnknownMessage  = "Unknown balance code."
	balanceCodeRedeemedMessage = "Balance code already redeemed."
	balanceCodeExpiredMessage  = "Balance code expired."
	balanceCodeVoidedMessage   = "Balance code was refunded."
)
