package model

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

type BalanceCode struct {
	BalanceCodeId    server.Id
	StartTime        time.Time
	CreateTime       time.Time
	EndTime          time.Time
	RedeemTime       time.Time
	BalanceByteCount ByteCount
	NetRevenue       NanoCents
	Secret           string
	PurchaseEventId  string
	PurchaseRecord   string
	PurchaseEmail    string
	RedeemNetworkId  *server.Id
}

type RedeemBalanceCodeArgs struct {
	Secret    string    `json:"secret"`
	NetworkId server.Id `json:"network_id"`
}

type RedeemBalanceCodeResult struct {
	// For a Pro gift (kind pro_gift) this is the year's Pro marker: its window,
	// with no data.
	TransferBalance *RedeemBalanceCodeTransferBalance `json:"transfer_balance,omitempty"`
	// the year of Pro a gift code granted; nil for a data code
	Pro   *RedeemBalanceCodePro   `json:"pro,omitempty"`
	Error *RedeemBalanceCodeError `json:"error,omitempty"`
	// the gift this redeem committed with, for FinishGiftRedemption; never sent
	gift *GiftRedemption
}

type RedeemBalanceCodeTransferBalance struct {
	TransferBalanceId server.Id `json:"transfer_balance_id"`
	StartTime         time.Time `json:"start_time"`
	EndTime           time.Time `json:"end_time"`
	BalanceByteCount  ByteCount `json:"balance_byte_count"`
}

type RedeemBalanceCodeError struct {
	// a stable code for a refusal a client words itself (a discounted gift
	// pack's: GiftRedeemErrorCodeOwnGift, GiftRedeemErrorCodeWelcomeOffer; a
	// code already redeemed: RedeemErrorCodeAlreadyRedeemed); "" for the
	// others, which the message words
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// The code of a redeem refused because the code is already redeemed, by this
// network or another (beside balanceCodeRedeemedMessage, which an older
// client reads). Clients word it themselves.
const RedeemErrorCodeAlreadyRedeemed = "already_redeemed"

// balanceCodeRedeemedRefusal is the refusal of a code that is already
// redeemed: its words, and its code.
func balanceCodeRedeemedRefusal() *RedeemBalanceCodeResult {
	return &RedeemBalanceCodeResult{
		Error: &RedeemBalanceCodeError{
			Code:    RedeemErrorCodeAlreadyRedeemed,
			Message: balanceCodeRedeemedMessage,
		},
	}
}

// RedeemRefusedAsAlreadyRedeemed is whether a redeem refusal says the code is
// already redeemed: by its code, or by its words from a server before the
// code (an answer read back after a deploy).
func RedeemRefusedAsAlreadyRedeemed(refusal *RedeemBalanceCodeError) bool {
	if refusal == nil {
		return false
	}
	if refusal.Code != "" {
		return refusal.Code == RedeemErrorCodeAlreadyRedeemed
	}
	return strings.Contains(strings.ToLower(refusal.Message), "already redeemed")
}

// RedeemBalanceCodeInTx consumes one code only after locking its destination
// network against concurrent deletion.
//
// A data code adds its data, data only. A Pro gift code (kind pro_gift) grants
// its year of Pro instead (redeemGiftCodeInTx), and its result says so (Pro);
// the caller owes the network FinishGiftRedemption once the transaction
// commits (RedeemBalanceCode does that itself).
func RedeemBalanceCodeInTx(
	redeemBalanceCode *RedeemBalanceCodeArgs,
	ctx context.Context,
	tx server.PgTx,
) (redeemBalanceCodeResult *RedeemBalanceCodeResult, returnErr error) {
	redeemBalanceCodeResult = nil
	returnErr = LockPaymentNetworkInTx(tx, ctx, redeemBalanceCode.NetworkId)
	if returnErr != nil {
		return
	}

	// every code with the secret, whatever its state: a data code that is
	// redeemed or refunded reads as unknown, as it always did, and a gift code
	// says which it is
	codeState := getBalanceCodeState(ctx, tx, redeemBalanceCode.Secret)
	if codeState != nil && codeState.isGift() {
		return redeemGiftCodeInTx(tx, ctx, redeemBalanceCode.NetworkId, codeState, server.NowUtc())
	}
	var balanceCode *BalanceCode
	if codeState != nil && !codeState.redeemed && !codeState.cancelled {
		balanceCode = &codeState.BalanceCode
	}
	if balanceCode == nil {
		redeemBalanceCodeResult = &RedeemBalanceCodeResult{
			Error: &RedeemBalanceCodeError{
				Message: balanceCodeUnknownMessage,
			},
		}
		return
	}

	// This id is private until the code and grant commit together. It cannot
	// name an existing grant owner or extend a previously admitted key set.
	balanceId := server.NewId()

	now := server.NowUtc()
	duration := balanceCode.EndTime.Sub(balanceCode.StartTime)
	endTime := now.Add(duration)

	// The `redeem_balance_id IS NULL` predicate re-checks the SELECT above at
	// write time. Under READ COMMITTED two concurrent redeems (a double-click, or
	// webhook vs manual) can both read the code as unredeemed; the second UPDATE
	// then blocks on the row lock, re-evaluates the predicate after the first
	// commits, and affects zero rows -- so exactly one redeem credits.
	// `cancel_time IS NULL` re-checks the void the same way: a code whose charge
	// was refunded (ClawbackBalanceCodesForPurchaseEventInTx) concurrently with a
	// redeem attempt either voids first (this UPDATE affects zero rows) or
	// redeems first (the refund rolls back and redelivery owns the new grant).
	redeemTag := server.RaisePgResult(tx.Exec(
		ctx,
		`
            UPDATE transfer_balance_code
            SET
                redeem_time = $2,
                redeem_balance_id = $3,
                start_time = $4,
                end_time = $5,
                network_id = $6
            WHERE
                balance_code_id = $1 AND
                redeem_balance_id IS NULL AND
                cancel_time IS NULL
        `,
		balanceCode.BalanceCodeId,
		now,
		balanceId,
		now,
		endTime,
		redeemBalanceCode.NetworkId,
	))
	if redeemTag.RowsAffected() == 0 {
		redeemBalanceCodeResult = balanceCodeRedeemedRefusal()
		return
	}

	// pro = false: a data code is DATA ONLY. It carries revenue (so `paid` is
	// true), but redeeming one must never grant the Pro entitlement -- see
	// pro_model.go.
	server.RaisePgResult(tx.Exec(
		ctx,
		`
                INSERT INTO transfer_balance (
                    balance_id,
                    network_id,
                    start_time,
                    end_time,
                    start_balance_byte_count,
                    balance_byte_count,
                    net_revenue_nano_cents,
                    pro
                )
                VALUES ($1, $2, $3, $4, $5, $5, $6, false)
            `,
		balanceId,
		// note: we don't use session.Jwt.NetworkId here
		// users can redeem when creating a network, in which case the jwt is not yet threaded
		redeemBalanceCode.NetworkId,
		now,
		endTime,
		balanceCode.BalanceByteCount,
		balanceCode.NetRevenue,
	))

	redeemBalanceCodeResult = &RedeemBalanceCodeResult{
		TransferBalance: &RedeemBalanceCodeTransferBalance{
			TransferBalanceId: balanceId,
			StartTime:         balanceCode.StartTime,
			EndTime:           balanceCode.EndTime,
			BalanceByteCount:  balanceCode.BalanceByteCount,
		},
	}

	return
}

// RedeemBalanceCode redeems one code in its own transaction (ReadCommitted, so
// a gift's cycle grant is written with it), and finishes a redeemed gift once
// that commits: the network's Pro is refreshed and the giver's referral linked
// (FinishGiftRedemption).
func RedeemBalanceCode(
	redeemBalanceCode *RedeemBalanceCodeArgs,
	ctx context.Context,
) (redeemBalanceCodeResult *RedeemBalanceCodeResult, returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		redeemBalanceCodeResult, returnErr = RedeemBalanceCodeInTx(
			redeemBalanceCode,
			ctx,
			tx,
		)
	}, server.TxReadCommitted)

	if returnErr == nil && redeemBalanceCodeResult != nil {
		FinishGiftRedemption(ctx, redeemBalanceCodeResult.gift)
	}
	return
}

type CheckBalanceCodeArgs struct {
	Secret string `json:"secret"`
}

// A code that can be redeemed has a Balance; one that cannot has an Error,
// whose message says why: unknown, or for a gift code redeemed, expired or
// refunded. Kind is the code's kind (BalanceCodeKindData or
// BalanceCodeKindProGift), and a gift code also has ProDays and RedeemBy, the
// last moment it can be redeemed. A data code that is redeemed or refunded
// reads as unknown, as it always has.
type CheckBalanceCodeResult struct {
	Balance  *CheckBalanceCodeBalance `json:"balance,omitempty"`
	Kind     string                   `json:"kind,omitempty"`
	ProDays  int64                    `json:"pro_days,omitempty"`
	RedeemBy *time.Time               `json:"redeem_by,omitempty"`
	Error    *CheckBalanceCodeError   `json:"error,omitempty"`
}

type CheckBalanceCodeBalance struct {
	StartTime        time.Time `json:"start_time"`
	EndTime          time.Time `json:"end_time"`
	BalanceByteCount ByteCount `json:"balance_byte_count"`
}

type CheckBalanceCodeError struct {
	Message string `json:"message"`
}

func CheckBalanceCode(
	checkBalanceCode *CheckBalanceCodeArgs,
	session *session.ClientSession,
) (checkBalanceCodeResult *CheckBalanceCodeResult, returnErr error) {
	server.Tx(session.Ctx, func(tx server.PgTx) {
		checkBalanceCodeResult = checkBalanceCodeResultOf(
			getBalanceCodeState(session.Ctx, tx, checkBalanceCode.Secret),
			server.NowUtc(),
		)
	})

	return
}

// The check answer for a code at now (nil: no such code).
func checkBalanceCodeResultOf(code *balanceCodeState, now time.Time) *CheckBalanceCodeResult {
	if code == nil || (!code.isGift() && (code.redeemed || code.cancelled)) {
		return &CheckBalanceCodeResult{
			Error: &CheckBalanceCodeError{
				Message: balanceCodeUnknownMessage,
			},
		}
	}
	status := balanceCodeStatusOf(code, now)
	result := &CheckBalanceCodeResult{
		Kind:     status.Kind,
		ProDays:  status.ProDays,
		RedeemBy: status.RedeemBy,
	}
	if status.Status != GiftCodeStatusOk {
		result.Error = &CheckBalanceCodeError{
			Message: giftCodeStatusMessage(status.Status),
		}
		return result
	}
	// a gift code's window is its redeem window, and it adds no data
	result.Balance = &CheckBalanceCodeBalance{
		StartTime:        code.StartTime,
		EndTime:          code.EndTime,
		BalanceByteCount: code.BalanceByteCount,
	}
	return result
}

// typically called from a payment webhook
func CreateBalanceCode(
	ctx context.Context,
	balanceByteCount ByteCount,
	duration time.Duration,
	netRevenue NanoCents,
	purchaseEventId string,
	purchaseRecord string,
	purchaseEmail string,
) (balanceCode *BalanceCode, returnErr error) {
	return CreateBalanceCodeForSale(
		ctx,
		balanceByteCount,
		duration,
		netRevenue,
		purchaseEventId,
		purchaseRecord,
		purchaseEmail,
		nil,
	)
}

// CreateBalanceCodeForSale is CreateBalanceCode for a payment. createdInTx,
// when set, runs in the creating transaction right after the code's row is
// inserted, so what follows from a new purchase record (its sales notice)
// commits with it, and never for a purchase event that already has a code.
func CreateBalanceCodeForSale(
	ctx context.Context,
	balanceByteCount ByteCount,
	duration time.Duration,
	netRevenue NanoCents,
	purchaseEventId string,
	purchaseRecord string,
	purchaseEmail string,
	createdInTx func(tx server.PgTx),
) (balanceCode *BalanceCode, returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		balanceCode, returnErr = createBalanceCodeInTx(
			tx,
			ctx,
			balanceByteCount,
			duration,
			netRevenue,
			purchaseEventId,
			purchaseRecord,
			purchaseEmail,
			createdInTx,
		)
	})
	return
}

// createBalanceCodeInTx is one attempt of CreateBalanceCodeForSale.
func createBalanceCodeInTx(
	tx server.PgTx,
	ctx context.Context,
	balanceByteCount ByteCount,
	duration time.Duration,
	netRevenue NanoCents,
	purchaseEventId string,
	purchaseRecord string,
	purchaseEmail string,
	createdInTx func(tx server.PgTx),
) (balanceCode *BalanceCode, returnErr error) {
	purchaseEventIdExists := false

	result, err := tx.Query(
		ctx,
		`
                SELECT balance_code_id FROM transfer_balance_code
                WHERE purchase_event_id = $1
            `,
		purchaseEventId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			purchaseEventIdExists = true
		}
	})

	if purchaseEventIdExists {
		// the `purchaseEventId` was already converted into a balance code
		returnErr = fmt.Errorf("Purchase event already exists.")
		return
	}

	balanceCodeId := server.NewId()

	secret, err := newCodeBase32()
	if err != nil {
		returnErr = err
		return
	}

	createTime := server.NowUtc()
	// round down to 00:00 the day of create time
	startTime := time.Date(
		createTime.Year(),
		createTime.Month(),
		createTime.Day(),
		0, 0, 0, 0,
		createTime.Location(),
	)
	// round up to 00:00 the next day of create time + duration
	endTime := startTime.Add(24 * time.Hour).Add(duration)

	server.RaisePgResult(tx.Exec(
		ctx,
		`
                INSERT INTO transfer_balance_code (
                    balance_code_id,
                    create_time,
                    start_time,
                    end_time,
                    balance_byte_count,
                    net_revenue_nano_cents,
                    balance_code_secret,
                    purchase_event_id,
                    purchase_record,
                    purchase_email
                )
                VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
            `,
		balanceCodeId,
		createTime,
		startTime,
		endTime,
		balanceByteCount,
		netRevenue,
		secret,
		purchaseEventId,
		purchaseRecord,
		purchaseEmail,
	))

	balanceCode = &BalanceCode{
		BalanceCodeId:    balanceCodeId,
		CreateTime:       createTime,
		StartTime:        startTime,
		EndTime:          endTime,
		BalanceByteCount: balanceByteCount,
		NetRevenue:       netRevenue,
		Secret:           secret,
		PurchaseEventId:  purchaseEventId,
		PurchaseRecord:   purchaseRecord,
		PurchaseEmail:    purchaseEmail,
	}
	if createdInTx != nil {
		createdInTx(tx)
	}
	return
}

// Loads the complete public balance-code state, including whether it has been
// redeemed. Nullable database timestamps remain zero-valued until populated.
func GetBalanceCode(
	ctx context.Context,
	balanceCodeId server.Id,
) (balanceCode *BalanceCode, returnErr error) {
	server.Db(ctx, func(conn server.PgConn) {
		var redeemTime *time.Time
		result, err := conn.Query(
			ctx,
			`
                SELECT
                    create_time,
                    start_time,
                    end_time,
                    balance_byte_count,
                    net_revenue_nano_cents,
                    balance_code_secret,
                    purchase_event_id,
                    purchase_record,
                    purchase_email,
                    redeem_time,
                    network_id
                FROM transfer_balance_code
                WHERE balance_code_id = $1
            `,
			balanceCodeId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				balanceCode = &BalanceCode{
					BalanceCodeId: balanceCodeId,
				}
				server.Raise(result.Scan(
					&balanceCode.CreateTime,
					&balanceCode.StartTime,
					&balanceCode.EndTime,
					&balanceCode.BalanceByteCount,
					&balanceCode.NetRevenue,
					&balanceCode.Secret,
					&balanceCode.PurchaseEventId,
					&balanceCode.PurchaseRecord,
					&balanceCode.PurchaseEmail,
					&redeemTime,
					&balanceCode.RedeemNetworkId,
				))
				if redeemTime != nil {
					balanceCode.RedeemTime = *redeemTime
				}
			} else {
				returnErr = fmt.Errorf("Balance code not found.")
			}
		})
	})
	return
}

func GetBalanceCodeIdForPurchaseEventId(ctx context.Context, purchaseEventId string) (balanceCodeId server.Id, returnErr error) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
                SELECT balance_code_id FROM transfer_balance_code
                WHERE purchase_event_id = $1
            `,
			purchaseEventId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&balanceCodeId))
			} else {
				returnErr = fmt.Errorf("Purchase event not found.")
			}
		})
	})
	return
}

// ClawbackBalanceCodesForPurchaseEventInTx claws back everything a Stripe
// checkout session granted through the balance-code ledger, when the
// session's charge is refunded or disputed. Codes are keyed
// purchase_event_id = sessionId (line 0) or sessionId/<line>, so the scope
// is an exact match on the id before any '/' -- NOT a LIKE, whose '_'
// wildcard would let the underscores in every Stripe id ("cs_test_...")
// match other sessions.
//
//   - an UNREDEEMED code is voided by stamping cancel_time: the redeem and
//     check paths exclude cancelled codes, so a refunded code can never be
//     redeemed later. The void re-checks redeem_balance_id IS NULL at write
//     time, so a redeem racing the void cannot slip through. A newly redeemed
//     grant aborts this attempt, including its receipt, for later redelivery.
//   - a REDEEMED code's granted transfer_balance is ended at now (only while
//     still active), and the balance's network is returned so the caller can
//     refresh pro state.
//
// found = false means the session keys no balance codes at all: the caller
// records an operator-visible event instead of guessing what to claw back.
// Idempotent: a second pass finds the codes already cancelled and the
// balances already ended, and changes nothing.
// The caller must use OptNoRetry and let ownership refusal abort its receipt.
//
// A Pro gift order's codes are keyed <session>/gift/<n> or
// crypto/<intent>/gift/<n> (gift_order_model.go), so the same scope voids an
// order's unredeemed gift codes. A REDEEMED gift code's Pro marker is its
// balance, ended like any; its gift renewal ends with it, and the network's
// running Pro cycle grant when no other subscription is left open, so the
// monthly sweep stops granting the year (endGiftRenewalsInTx). Those cycle
// grants join the single ownership admission below.
func ClawbackBalanceCodesForPurchaseEventInTx(
	tx server.PgTx,
	ctx context.Context,
	stripeSessionId string,
	now time.Time,
) (found bool, voidedCount int, endedNetworkIds []server.Id) {
	type codeRow struct {
		balanceCodeId   server.Id
		redeemBalanceId *server.Id
		kind            string
		networkId       *server.Id
	}
	codeRows := []codeRow{}
	result, err := tx.Query(
		ctx,
		`
            SELECT balance_code_id, redeem_balance_id, kind, network_id
            FROM transfer_balance_code
            WHERE
                purchase_event_id = $1 OR
                starts_with(purchase_event_id, $1 || '/')
            ORDER BY balance_code_id
        `,
		stripeSessionId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			row := codeRow{}
			server.Raise(result.Scan(&row.balanceCodeId, &row.redeemBalanceId, &row.kind, &row.networkId))
			codeRows = append(codeRows, row)
		}
	})
	if len(codeRows) == 0 {
		return false, 0, nil
	}
	found = true
	balanceIds := []server.Id{}
	giftCodeIds := []server.Id{}
	giftNetworkIds := []server.Id{}
	for _, row := range codeRows {
		if row.redeemBalanceId != nil {
			balanceIds = append(balanceIds, *row.redeemBalanceId)
			if row.kind == BalanceCodeKindProGift {
				giftCodeIds = append(giftCodeIds, row.balanceCodeId)
				if row.networkId != nil {
					giftNetworkIds = append(giftNetworkIds, *row.networkId)
				}
			}
		}
	}
	var gifts *giftClawback
	if 0 < len(giftCodeIds) {
		gifts = giftClawbackOfInTx(tx, ctx, giftCodeIds, giftNetworkIds, now)
		balanceIds = append(balanceIds, giftClawbackCycleBalanceIdsInTx(tx, ctx, gifts, now)...)
	}
	admitted, ownershipErr := tryTransferBalanceOwnershipInTx(ctx, tx, balanceIds)
	server.Raise(ownershipErr)
	if !admitted {
		server.Raise(errTransferBalanceOwnershipBusy)
	}

	for _, row := range codeRows {
		if row.redeemBalanceId == nil {
			voidTag := server.RaisePgResult(tx.Exec(
				ctx,
				`
                    UPDATE transfer_balance_code
                    SET cancel_time = $2
                    WHERE
                        balance_code_id = $1 AND
                        redeem_balance_id IS NULL AND
                        cancel_time IS NULL
                `,
				row.balanceCodeId,
				now,
			))
			if 0 < voidTag.RowsAffected() {
				voidedCount += 1
				continue
			}
			// A concurrent redeem can introduce a key outside the complete set
			// admitted above. Roll back this entire refund instead of skipping it.
			reread, rereadErr := tx.Query(
				ctx,
				`SELECT redeem_balance_id FROM transfer_balance_code WHERE balance_code_id = $1`,
				row.balanceCodeId,
			)
			server.WithPgResult(reread, rereadErr, func() {
				if reread.Next() {
					server.Raise(reread.Scan(&row.redeemBalanceId))
				}
			})
			if row.redeemBalanceId == nil {
				continue
			}
			server.Raise(errTransferBalanceOwnershipBusy)
		}

		// redeemed: end the granted balance while it is still active
		endResult, endErr := tx.Query(
			ctx,
			`
                UPDATE transfer_balance
                SET end_time = $2
                WHERE balance_id = $1 AND end_time > $2
                RETURNING network_id
            `,
			*row.redeemBalanceId,
			now,
		)
		server.WithPgResult(endResult, endErr, func() {
			for endResult.Next() {
				var networkId server.Id
				server.Raise(endResult.Scan(&networkId))
				endedNetworkIds = append(endedNetworkIds, networkId)
			}
		})
	}
	if gifts != nil {
		endedNetworkIds = append(endedNetworkIds, endGiftRenewalsInTx(tx, ctx, gifts, balanceIds, now)...)
	}
	return
}

// A code the network redeemed whose grant has not ended. A Pro gift code
// (Kind BalanceCodeKindProGift) adds no data: its end is the end of its year
// of Pro, which may be queued after a paid period, and ProDays its length.
type RedeemedBalanceCode struct {
	BalanceCodeId    server.Id `json:"balance_code_id"`
	BalanceByteCount ByteCount `json:"balance_byte_count"`
	RedeemTime       time.Time `json:"redeem_time"`
	EndTime          time.Time `json:"end_time"`
	Secret           string    `json:"secret"`
	// BalanceCodeKindData or BalanceCodeKindProGift
	Kind string `json:"kind"`
	// the days of Pro a gift code granted; 0 for a data code
	ProDays int64 `json:"pro_days"`
}

func FetchNetworkRedeemedBalanceCodes(
	session *session.ClientSession,
) ([]*RedeemedBalanceCode, error) {

	var balanceCodes []*RedeemedBalanceCode

	server.Db(session.Ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			session.Ctx,
			`
			SELECT
				balance_code_id,
				balance_byte_count,
				redeem_time,
				end_time,
				balance_code_secret,
				kind,
				COALESCE(pro_duration_seconds, 0)
			FROM transfer_balance_code
			WHERE
				network_id = $1 AND redeemed = TRUE AND end_time > $2
			ORDER BY end_time ASC
           `,
			session.ByJwt.NetworkId,
			server.NowUtc(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				balanceCode := &RedeemedBalanceCode{}
				var proDurationSeconds int64
				server.Raise(result.Scan(
					&balanceCode.BalanceCodeId,
					&balanceCode.BalanceByteCount,
					&balanceCode.RedeemTime,
					&balanceCode.EndTime,
					&balanceCode.Secret,
					&balanceCode.Kind,
					&proDurationSeconds,
				))
				// a redeemed gift's window is its year (redeemGiftCodeInTx), so it
				// is listed while the year runs, a queued year included
				if balanceCode.Kind == BalanceCodeKindProGift {
					balanceCode.ProDays = giftDurationDays(time.Duration(proDurationSeconds) * time.Second)
				}
				balanceCodes = append(balanceCodes, balanceCode)
			}
		})

	})
	return balanceCodes, nil
}
