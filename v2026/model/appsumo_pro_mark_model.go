package model

// `bringyourctl network appsumo-pro` marks one unused AppSumo balance of one
// network as Pro, by the owner's decision for a buyer who redeemed late.
//
// A code redeemed while codes still conferred Pro kept it for its whole window
// (the July 2026 pro migration, db_migrations.go); a code redeemed since adds data
// only. A buyer whose code should have been redeemed in time holds the same code
// with the wrong flag. The mark sets that one flag and nothing else, so the balance
// is what the redeem would have left then: the network is Pro for the balance's
// window, its data and revenue stay as they are, and no renewal, cycle grant or
// Founder row is written. The rule for every other redemption is unchanged
// (RedeemBalanceCodeInTx writes pro = false).
//
// It refuses unless the balance is on the named network, which exists, and exactly
// one code granted it, that is of the AppSumo batch, not cancelled, and on the same
// network; and unless the balance is unused (no byte spent, no unsettled escrow, no
// debit journal row), unexpired and not Pro.
//
// The dry run reads in one read-only transaction. Its digest binds the network, the
// balance, the code and every balance field. A commit takes the owner of the balance
// and the network's row, as every writer of a granted balance does, reads and checks
// everything again, and refuses any other digest. It writes the flag and an
// audit_network_event in one transaction. The event's id derives from the balance,
// so a commit run again finds the mark it made and writes nothing.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// The audit_network_event type of a mark, recorded on the network.
const AuditEventTypeAppSumoProMarked AuditEventType = "appsumo_pro_marked"

// The AppSumo batch: codes made by hand on one day (`bringyourctl balance-code
// create`), each 10 TiB for US$40 net over 36,500 days. AppSumo's own purchases are
// recorded nowhere else. A code made for a payment names the payment in
// purchase_event_id, where a code made by hand has a random id.
const (
	appSumoCodeByteCount = 10 * Tib
	// CreateBalanceCode rounds the window out to whole days, which adds one
	appSumoCodeWindow = (36500 + 1) * 24 * time.Hour
)

var (
	appSumoCodeNetRevenue = UsdToNanoCents(40)
	appSumoCodeDay        = time.Date(2026, time.January, 6, 0, 0, 0, 0, time.UTC)
)

const (
	AppSumoProMarkStateMark = "mark"
	// the mark was made: the balance is Pro, and the audit event is there
	AppSumoProMarkStateMarked  = "marked"
	AppSumoProMarkStateRefused = "refused"
)

var ErrAppSumoProMarkRefused = errors.New("network appsumo-pro: refused; nothing was written")

var ErrAppSumoProMarkDigestMismatch = errors.New("network appsumo-pro: --expect does not match the digest of this mark; nothing was written")

// AppSumoProMark is the balance and its code as they were read before the mark.
type AppSumoProMark struct {
	NetworkId             server.Id `json:"network_id"`
	BalanceId             server.Id `json:"balance_id"`
	BalanceCodeId         server.Id `json:"balance_code_id"`
	CodeCreateTime        time.Time `json:"code_create_time"`
	RedeemTime            time.Time `json:"redeem_time"`
	StartTime             time.Time `json:"start_time"`
	EndTime               time.Time `json:"end_time"`
	StartBalanceByteCount ByteCount `json:"start_balance_byte_count"`
	BalanceByteCount      ByteCount `json:"balance_byte_count"`
	NetRevenue            NanoCents `json:"net_revenue_nano_cents"`
	SubsidyNetRevenue     NanoCents `json:"subsidy_net_revenue_nano_cents"`
}

// Digest is the start of the sha256, in hex, of the mark's canonical text, one field
// a line.
func (self *AppSumoProMark) Digest() string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339Nano)
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		"urnetwork network appsumo-pro v1",
		"network " + self.NetworkId.String(),
		"balance " + self.BalanceId.String(),
		"code " + self.BalanceCodeId.String(),
		"code_create_time " + formatTime(self.CodeCreateTime),
		"redeem_time " + formatTime(self.RedeemTime),
		"window " + formatTime(self.StartTime) + " " + formatTime(self.EndTime),
		fmt.Sprintf("bytes %d %d", self.StartBalanceByteCount, self.BalanceByteCount),
		fmt.Sprintf("revenue_nano_cents %d %d", self.NetRevenue, self.SubsidyNetRevenue),
	}, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

// The id of a mark's audit event. A balance is marked at most once, so a commit run
// again finds the event of the mark it made.
func AppSumoProMarkEventId(balanceId server.Id) server.Id {
	sum := sha256.Sum256([]byte("urnetwork/network-appsumo-pro/event/v1\x00" + balanceId.String()))
	id := sum[:16]
	// a version 8 (custom) RFC 9562 UUID
	id[6] = (id[6] & 0x0f) | 0x80
	id[8] = (id[8] & 0x3f) | 0x80
	return server.RequireIdFromBytes(id)
}

type appSumoProMarkAudit struct {
	Command string          `json:"command"`
	Digest  string          `json:"digest"`
	Mark    *AppSumoProMark `json:"mark"`
}

type AppSumoProMarkPlan struct {
	Time      time.Time
	NetworkId server.Id
	BalanceId server.Id
	State     string
	// why the mark is refused; empty unless the state is refused
	Refusals []string
	// set once the balance and one code were read; for a mark already made, what it
	// was made from
	Mark *AppSumoProMark
	// the digest of Mark, set when the state is mark or marked
	Digest string
	// the network's Pro entitlement as the plan read it, from the database
	NetworkPro bool
	// the balance's unsettled escrows and debit journal rows
	EscrowCount       int64
	DebitJournalCount int64

	// a mark already made
	MarkedTime *time.Time
	// a commit: whether this run wrote the mark, and the refresh afterwards
	Committed       bool
	NetworkProAfter *bool
	ProCacheError   string
}

func (self *AppSumoProMarkPlan) refuse(format string, args ...any) {
	self.Refusals = append(self.Refusals, fmt.Sprintf(format, args...))
}

// PlanAppSumoProMark is the dry run. It writes nothing: not the database, and not the
// Pro cache.
func PlanAppSumoProMark(ctx context.Context, networkId server.Id, balanceId server.Id) (plan *AppSumoProMarkPlan, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan = readAppSumoProMarkPlan(ctx, tx, networkId, balanceId, server.NowUtc(), false)
		}, pgx.ReadOnly)
	}, func(err error) {
		returnErr = err
	})
	return
}

// CommitAppSumoProMark makes the mark when its digest is expect. It returns the plan
// it read under the locks, and an error when it refuses or fails, in which case
// nothing was written. A mark already made with that digest writes nothing and
// returns no error.
func CommitAppSumoProMark(ctx context.Context, networkId server.Id, balanceId server.Id, expect string) (plan *AppSumoProMarkPlan, returnErr error) {
	if networkId == (server.Id{}) || balanceId == (server.Id{}) {
		// a zero id has no ownership key; no balance or network has it
		plan = &AppSumoProMarkPlan{
			Time:      server.NowUtc(),
			NetworkId: networkId,
			BalanceId: balanceId,
			State:     AppSumoProMarkStateRefused,
		}
		plan.refuse("the network id and the balance id must not be the zero id")
		return plan, ErrAppSumoProMarkRefused
	}
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan, returnErr = commitAppSumoProMarkInTx(ctx, tx, networkId, balanceId, expect, server.NowUtc())
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		if plan != nil {
			plan.Committed = false
		}
		returnErr = err
	})
	if returnErr != nil || plan == nil || !plan.Committed {
		return
	}
	// as every Pro writer does after its commit. A cache failure only leaves the
	// refresh to the ttl.
	server.HandleError(func() {
		pro := UpdateProNetwork(ctx, networkId)
		plan.NetworkProAfter = &pro
	}, func(err error) {
		plan.ProCacheError = err.Error()
	})
	return
}

// Every refusal returns before the first write; a failure after it raises, which
// rolls the mark back.
func commitAppSumoProMarkInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	balanceId server.Id,
	expect string,
	now time.Time,
) (*AppSumoProMarkPlan, error) {
	// the ownership of every writer of a granted balance, before any row lock
	admitted, err := tryTransferBalanceOwnershipInTx(ctx, tx, []server.Id{balanceId})
	if err != nil {
		return nil, err
	}
	if !admitted {
		return nil, errTransferBalanceOwnershipBusy
	}
	// the network cannot be deleted before this transaction ends
	if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil && !errors.Is(err, ErrPaymentNetworkNotFound) {
		return nil, err
	}

	plan := readAppSumoProMarkPlan(ctx, tx, networkId, balanceId, now, true)
	if plan.State == AppSumoProMarkStateRefused {
		return plan, ErrAppSumoProMarkRefused
	}
	if plan.Digest != expect {
		return plan, ErrAppSumoProMarkDigestMismatch
	}
	if plan.State == AppSumoProMarkStateMarked {
		return plan, nil
	}

	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE transfer_balance
			SET pro = true
			WHERE
				balance_id = $1 AND
				network_id = $2 AND
				balance_byte_count = start_balance_byte_count AND
				pro = false
		`,
		balanceId,
		networkId,
	))
	if tag.RowsAffected() != 1 {
		// cannot happen under the row lock
		server.Raise(fmt.Errorf("network appsumo-pro: the balance changed under its lock (%d rows); nothing was written", tag.RowsAffected()))
	}
	details, err := json.Marshal(&appSumoProMarkAudit{
		Command: "bringyourctl network appsumo-pro",
		Digest:  plan.Digest,
		Mark:    plan.Mark,
	})
	server.Raise(err)
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO audit_network_event (
				event_id,
				event_time,
				network_id,
				event_type,
				event_details
			)
			VALUES ($1, $2, $3, $4, $5)
		`,
		AppSumoProMarkEventId(balanceId),
		now,
		networkId,
		AuditEventTypeAppSumoProMarked,
		string(details),
	))
	plan.Committed = true
	return plan, nil
}

// Reads every fact of the mark and decides its state. With lock, the balance and code
// rows are locked for update (the commit).
func readAppSumoProMarkPlan(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	balanceId server.Id,
	now time.Time,
	lock bool,
) *AppSumoProMarkPlan {
	plan := &AppSumoProMarkPlan{
		Time:      now,
		NetworkId: networkId,
		BalanceId: balanceId,
		State:     AppSumoProMarkStateRefused,
	}
	forUpdate := ""
	if lock {
		forUpdate = "FOR UPDATE"
	}

	// for a user's id, the refusal names the network it administers
	if refusal := LiveNetworkRefusal(ctx, tx, networkId); refusal != "" {
		plan.refuse("%s", refusal)
	}

	mark := &AppSumoProMark{
		BalanceId: balanceId,
	}
	var pro bool
	var grantKind *string
	var purchaseToken bool
	balanceFound := false
	result, err := tx.Query(
		ctx,
		`
			SELECT
				network_id,
				start_time,
				end_time,
				start_balance_byte_count,
				balance_byte_count,
				net_revenue_nano_cents,
				subsidy_net_revenue_nano_cents,
				pro,
				grant_kind,
				purchase_token IS NOT NULL
			FROM transfer_balance
			WHERE balance_id = $1
		`+forUpdate,
		balanceId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			balanceFound = true
			server.Raise(result.Scan(
				&mark.NetworkId,
				&mark.StartTime,
				&mark.EndTime,
				&mark.StartBalanceByteCount,
				&mark.BalanceByteCount,
				&mark.NetRevenue,
				&mark.SubsidyNetRevenue,
				&pro,
				&grantKind,
				&purchaseToken,
			))
		}
	})
	if !balanceFound {
		plan.refuse("no balance has id %s", balanceId)
		return plan
	}
	if mark.NetworkId != networkId {
		plan.refuse("the balance is on network %s, not on %s", mark.NetworkId, networkId)
		return plan
	}
	plan.NetworkPro = loadProNetworkWithConn(ctx, tx, networkId).pro

	type codeRow struct {
		balanceCodeId    server.Id
		networkId        *server.Id
		createTime       time.Time
		startTime        time.Time
		endTime          time.Time
		balanceByteCount ByteCount
		netRevenue       NanoCents
		purchaseEventId  string
		purchaseRecord   string
		redeemTime       *time.Time
		cancelled        bool
		kind             string
	}
	codes := []*codeRow{}
	result, err = tx.Query(
		ctx,
		`
			SELECT
				balance_code_id,
				network_id,
				create_time,
				start_time,
				end_time,
				balance_byte_count,
				net_revenue_nano_cents,
				purchase_event_id,
				purchase_record,
				redeem_time,
				cancel_time IS NOT NULL,
				kind
			FROM transfer_balance_code
			WHERE redeem_balance_id = $1
			ORDER BY balance_code_id
		`+forUpdate,
		balanceId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			code := &codeRow{}
			server.Raise(result.Scan(
				&code.balanceCodeId,
				&code.networkId,
				&code.createTime,
				&code.startTime,
				&code.endTime,
				&code.balanceByteCount,
				&code.netRevenue,
				&code.purchaseEventId,
				&code.purchaseRecord,
				&code.redeemTime,
				&code.cancelled,
				&code.kind,
			))
			codes = append(codes, code)
		}
	})
	if len(codes) != 1 {
		plan.refuse("%d balance codes granted the balance; only the balance of one AppSumo code is marked", len(codes))
		return plan
	}
	code := codes[0]
	mark.BalanceCodeId = code.balanceCodeId
	mark.CodeCreateTime = code.createTime
	if code.redeemTime != nil {
		mark.RedeemTime = *code.redeemTime
	}
	plan.Mark = mark
	result, err = tx.Query(ctx, redeemedBalanceMoveUseSql, balanceId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&plan.EscrowCount, &plan.DebitJournalCount))
		}
	})

	// A mark already made. It stays made when the balance is used afterwards.
	var markedTime *time.Time
	var markedDetails *string
	result, err = tx.Query(
		ctx,
		`
			SELECT event_time, event_details
			FROM audit_network_event
			WHERE event_id = $1 AND network_id = $2 AND event_type = $3
		`,
		AppSumoProMarkEventId(balanceId),
		networkId,
		AuditEventTypeAppSumoProMarked,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			markedTime = &time.Time{}
			server.Raise(result.Scan(markedTime, &markedDetails))
		}
	})
	if markedTime != nil && pro && len(plan.Refusals) == 0 {
		audit := &appSumoProMarkAudit{}
		if markedDetails == nil || json.Unmarshal([]byte(*markedDetails), audit) != nil ||
			audit.Mark == nil || audit.Mark.BalanceId != balanceId || audit.Mark.Digest() != audit.Digest {
			plan.refuse("the audit event %s of the mark cannot be read", AppSumoProMarkEventId(balanceId))
			return plan
		}
		plan.State = AppSumoProMarkStateMarked
		plan.MarkedTime = markedTime
		plan.Mark = audit.Mark
		plan.Digest = audit.Digest
		return plan
	}

	_, purchaseEventIdErr := server.ParseId(code.purchaseEventId)
	_, purchaseRecordErr := server.ParseId(code.purchaseRecord)
	if code.kind != BalanceCodeKindData ||
		!code.createTime.UTC().Truncate(24*time.Hour).Equal(appSumoCodeDay) ||
		code.balanceByteCount != appSumoCodeByteCount ||
		code.netRevenue != appSumoCodeNetRevenue ||
		code.endTime.Sub(code.startTime) != appSumoCodeWindow ||
		purchaseEventIdErr != nil || purchaseRecordErr != nil {
		plan.refuse(
			"the balance code %s is not of the AppSumo batch: kind %s, created %s, %s, %.2f USD",
			code.balanceCodeId,
			code.kind,
			code.createTime.UTC().Format(time.RFC3339),
			ByteCountHumanReadable(code.balanceByteCount),
			NanoCentsToUsd(code.netRevenue),
		)
	}
	if grantKind != nil || purchaseToken ||
		mark.StartBalanceByteCount != code.balanceByteCount || mark.NetRevenue != code.netRevenue {
		plan.refuse("the balance is not what redeeming the code %s wrote", code.balanceCodeId)
	}
	if code.cancelled {
		plan.refuse("the balance code %s is cancelled", code.balanceCodeId)
	}
	if code.networkId == nil || *code.networkId != networkId {
		plan.refuse("the balance code %s does not name network %s", code.balanceCodeId, networkId)
	}
	if pro {
		plan.refuse("the balance is already Pro")
	}
	if mark.BalanceByteCount != mark.StartBalanceByteCount || 0 < plan.EscrowCount || 0 < plan.DebitJournalCount {
		plan.refuse(
			"the balance is used: %d of %d bytes left, %d unsettled escrows, %d debit journal rows; only an unused balance is marked",
			mark.BalanceByteCount,
			mark.StartBalanceByteCount,
			plan.EscrowCount,
			plan.DebitJournalCount,
		)
	}
	if !now.Before(mark.EndTime) {
		plan.refuse("the balance expired at %s", mark.EndTime.UTC().Format(time.RFC3339))
	}
	if len(plan.Refusals) == 0 {
		plan.State = AppSumoProMarkStateMark
		plan.Digest = mark.Digest()
	}
	return plan
}
