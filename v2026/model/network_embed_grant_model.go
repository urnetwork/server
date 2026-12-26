package model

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

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
)

// The Embed monthly data grant (EMBED1.md §6).
//
// An Embed plan can carry a monthly data allowance. The network then gets the
// allowance's bytes at the start of each UTC calendar month of its term, as
// one free balance (grant kind embed) valid to the end of the month plus
// EmbedGrantGrace. Unused data is never carried over: each month's grant ends
// with its month, and the next month's grant is the full allowance again,
// never more. The month is the one the per-client data caps use
// (network_client_data_cap_model.go), so a customer that splits its
// allowance across its users' monthly caps sees both reset at the same time.
//
// network_embed_grant holds one row per network: the allowance, its term
// [start_time, end_time), and the month it last granted (cycle_start_time)
// with that grant's balance. A month is granted once. The grant advances
// cycle_start_time, only from an earlier month, in the ReadCommitted
// transaction that writes the balance, under the network's lifecycle lock. A
// concurrent grant waits on the row and then finds the month granted. The
// hourly sweep (controller.RefreshEmbedTransferBalances) grants every row
// whose current month is due, and it also runs at the start of each month,
// so a month's grant starts with it. The ops command (bringyourctl network
// embed-starter) grants the current month in the transaction that sets the
// allowance, so a new plan has its data at once.
//
// The first month of a term is the month it starts in, granted in full from
// the start. A term ends at the start of a month, so every later month is
// whole. A change of the allowance applies from the next month; the current
// month keeps the grant it has. A stop ends the term at once, and the current
// month's grant runs to its end.
//
// The grant is free data: no revenue, never Pro. It is spent in the funding
// order (transfer_balance_funding_order.go): the balance that ends first funds
// first, so the network's daily free grant is spent before it each day.

// How long past the end of its month an Embed grant stays valid. Consecutive
// months' grants overlap by this, so a network has data across the month
// boundary while the sweep writes the new month's grant.
const EmbedGrantGrace = 1 * time.Hour

// The largest monthly allowance ops may set: 1 PiB.
const MaxNetworkEmbedGrantMonthlyByteCount = 1024 * Tib

// The longest term ops may set, in months.
const MaxNetworkEmbedGrantMonths = 60

// How often the sweep runs. It also runs at the start of each month.
const NetworkEmbedGrantSweepInterval = 1 * time.Hour

// The audit_network_event type the ops command records on the network.
const AuditEventTypeNetworkEmbedStarter AuditEventType = "embed_starter"

var ErrNetworkEmbedStarterRefused = errors.New("embed-starter: refused; nothing was written")

var ErrNetworkEmbedStarterDigestMismatch = errors.New("embed-starter: --expect is not the digest of this plan and the network's state now; nothing was written; run the dry run again")

// One network's monthly allowance (a network_embed_grant row).
type NetworkEmbedGrant struct {
	NetworkId        server.Id
	MonthlyByteCount ByteCount
	// the term: [StartTime, EndTime)
	StartTime time.Time
	EndTime   time.Time
	// the start of the last month granted, and that grant's balance; nil before
	// the first grant
	CycleStartTime *time.Time
	BalanceId      *server.Id
	CreateTime     time.Time
	UpdateTime     time.Time
}

// The UTC calendar month containing t: [startTime, endTime).
func EmbedGrantMonth(t time.Time) (startTime time.Time, endTime time.Time) {
	year, month, _ := t.UTC().Date()
	startTime = time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
	endTime = startTime.AddDate(0, 1, 0)
	return
}

// The end of a term that starts at startTime and lasts months: the start of
// the month that many months after the start's month. The start's month is
// the first.
func NetworkEmbedGrantTermEnd(startTime time.Time, months int) time.Time {
	monthStartTime, _ := EmbedGrantMonth(startTime)
	return monthStartTime.AddDate(0, months, 0)
}

// The end of a term accepted at acceptTime for months, an accepted
// self-serve offer's (coordinator, 2026-12-08): the first start of a UTC
// month on or after acceptTime plus months calendar months, so the term holds
// at least months full months from the acceptance, as the terms promise ("3
// months from activation"). A day past the end of the later month counts as
// its last day: accepted on Nov 30, three months reach Feb 28 and the term
// ends Mar 1. Accepted on Dec 10 it ends Apr 1; at 00:00 UTC on Dec 1, Mar 1.
func NetworkEmbedAcceptedTermEnd(acceptTime time.Time, months int) time.Time {
	t := acceptTime.UTC()
	year, month, day := t.Date()
	laterMonthStartTime := time.Date(year, month+time.Month(months), 1, 0, 0, 0, 0, time.UTC)
	lastDay := laterMonthStartTime.AddDate(0, 1, -1).Day()
	later := time.Date(laterMonthStartTime.Year(), laterMonthStartTime.Month(), min(day, lastDay), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
	monthStartTime, monthEndTime := EmbedGrantMonth(later)
	if later.Equal(monthStartTime) {
		return monthStartTime
	}
	return monthEndTime
}

// The window of the grant of the month that starts at monthStartTime, for a
// term [termStartTime, termEndTime): from the later of the month's start and
// the term's start, to the earlier of the month's end and the term's end, plus
// EmbedGrantGrace.
func NetworkEmbedGrantWindow(termStartTime time.Time, termEndTime time.Time, monthStartTime time.Time) (startTime time.Time, endTime time.Time) {
	startTime = monthStartTime
	if startTime.Before(termStartTime) {
		startTime = termStartTime
	}
	endTime = monthStartTime.AddDate(0, 1, 0)
	if termEndTime.Before(endTime) {
		endTime = termEndTime
	}
	endTime = endTime.Add(EmbedGrantGrace)
	return
}

// Whether the month containing now is due: now is in the term, the allowance
// grants data, and the month is not granted yet.
func (self *NetworkEmbedGrant) Due(now time.Time) bool {
	if self == nil || self.MonthlyByteCount <= 0 {
		return false
	}
	if now.Before(self.StartTime) || !now.Before(self.EndTime) {
		return false
	}
	monthStartTime, _ := EmbedGrantMonth(now)
	return self.CycleStartTime == nil || self.CycleStartTime.Before(monthStartTime)
}

// When the sweep runs next after a run at now: in an interval, or at the start
// of the next month if that comes first.
func NextNetworkEmbedGrantSweepTime(now time.Time) time.Time {
	next := now.Add(NetworkEmbedGrantSweepInterval)
	if _, monthEndTime := EmbedGrantMonth(now); monthEndTime.Before(next) {
		return monthEndTime
	}
	return next
}

func readNetworkEmbedGrant(ctx context.Context, query server.PgCanQuery, networkId server.Id, forUpdate bool) *NetworkEmbedGrant {
	sql := `
		SELECT
			monthly_byte_count,
			start_time,
			end_time,
			cycle_start_time,
			balance_id,
			create_time,
			update_time
		FROM network_embed_grant
		WHERE network_id = $1
	`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	var grant *NetworkEmbedGrant
	result, err := query.Query(ctx, sql, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			grant = &NetworkEmbedGrant{NetworkId: networkId}
			server.Raise(result.Scan(
				&grant.MonthlyByteCount,
				&grant.StartTime,
				&grant.EndTime,
				&grant.CycleStartTime,
				&grant.BalanceId,
				&grant.CreateTime,
				&grant.UpdateTime,
			))
		}
	})
	return grant
}

// The network's monthly allowance, or nil when it has none.
func GetNetworkEmbedGrant(ctx context.Context, networkId server.Id) (grant *NetworkEmbedGrant) {
	server.Db(ctx, func(conn server.PgConn) {
		grant = readNetworkEmbedGrant(ctx, conn, networkId, false)
	})
	return
}

// A month's grant that was written.
type NetworkEmbedMonthGrant struct {
	NetworkId        server.Id
	BalanceId        server.Id
	MonthStartTime   time.Time
	BalanceByteCount ByteCount
	StartTime        time.Time
	EndTime          time.Time
}

// Grants the network the month containing now when it is due, and returns
// the grant, or nil when the month is not due. The caller holds the network's
// lifecycle lock (LockPaymentNetworkInTx) in a ReadCommitted transaction. The
// row's update advances the month only from an earlier one: a concurrent
// grant waits on the row lock, then reads the committed month and grants
// nothing.
func grantNetworkEmbedMonthInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) *NetworkEmbedMonthGrant {
	monthStartTime, _ := EmbedGrantMonth(now)
	balanceId := server.NewId()
	var grant *NetworkEmbedGrant
	result, err := tx.Query(
		ctx,
		`
			UPDATE network_embed_grant
			SET
				cycle_start_time = $2,
				balance_id = $3,
				update_time = $4
			WHERE
				network_id = $1 AND
				start_time <= $4 AND
				$4 < end_time AND
				0 < monthly_byte_count AND
				(cycle_start_time IS NULL OR cycle_start_time < $2)
			RETURNING
				monthly_byte_count,
				start_time,
				end_time
		`,
		networkId,
		monthStartTime,
		balanceId,
		now,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			grant = &NetworkEmbedGrant{NetworkId: networkId}
			server.Raise(result.Scan(
				&grant.MonthlyByteCount,
				&grant.StartTime,
				&grant.EndTime,
			))
		}
	})
	if grant == nil {
		return nil
	}
	startTime, endTime := NetworkEmbedGrantWindow(grant.StartTime, grant.EndTime, monthStartTime)
	server.Raise(addGrantTransferBalanceWithIdInTx(
		tx,
		ctx,
		balanceId,
		networkId,
		GrantKindEmbed,
		grant.MonthlyByteCount,
		startTime,
		endTime,
	))
	return &NetworkEmbedMonthGrant{
		NetworkId:        networkId,
		BalanceId:        balanceId,
		MonthStartTime:   monthStartTime,
		BalanceByteCount: grant.MonthlyByteCount,
		StartTime:        startTime,
		EndTime:          endTime,
	}
}

// The networks whose month containing now is due.
func networkEmbedGrantCandidates(ctx context.Context, now time.Time) []server.Id {
	monthStartTime, _ := EmbedGrantMonth(now)
	networkIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id
				FROM network_embed_grant
				WHERE
					start_time <= $1 AND
					$1 < end_time AND
					0 < monthly_byte_count AND
					(cycle_start_time IS NULL OR cycle_start_time < $2)
				ORDER BY network_id
			`,
			now,
			monthStartTime,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	return networkIds
}

// Grants one network its due month in a transaction of its own, under the
// network's lifecycle lock. nil when the month is not due, or the network was
// deleted since the scan.
func grantNetworkEmbedMonth(ctx context.Context, networkId server.Id, now time.Time) (monthGrant *NetworkEmbedMonthGrant) {
	server.Tx(ctx, func(tx server.PgTx) {
		monthGrant = nil
		if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil {
			return
		}
		monthGrant = grantNetworkEmbedMonthInTx(ctx, tx, networkId, now)
	}, server.TxReadCommitted)
	return
}

// The sweep: grants every network whose month is due, each in its own
// transaction. A network whose grant fails is logged and left for the next
// run; the others are granted.
func GrantDueNetworkEmbedMonths(ctx context.Context) []*NetworkEmbedMonthGrant {
	return grantDueNetworkEmbedMonths(ctx, server.NowUtc())
}

// GrantDueNetworkEmbedMonths at a given time, for tests that walk a network
// through its months.
func Testing_GrantDueNetworkEmbedMonths(ctx context.Context, now time.Time) []*NetworkEmbedMonthGrant {
	return grantDueNetworkEmbedMonths(ctx, now)
}

func grantDueNetworkEmbedMonths(ctx context.Context, now time.Time) []*NetworkEmbedMonthGrant {
	monthGrants := []*NetworkEmbedMonthGrant{}
	for _, networkId := range networkEmbedGrantCandidates(ctx, now) {
		server.HandleError(func() {
			if monthGrant := grantNetworkEmbedMonth(ctx, networkId, now); monthGrant != nil {
				monthGrants = append(monthGrants, monthGrant)
			}
		}, func(err error) {
			glog.Errorf("[embed]monthly grant of network %s failed; the next run retries: %s\n", networkId, err)
		})
	}
	return monthGrants
}

// ----- the ops command: bringyourctl network embed-starter -----

type NetworkEmbedStarterAction = string

const (
	// read only: print the network's Embed state and allowance
	NetworkEmbedStarterShow NetworkEmbedStarterAction = "show"
	// enable Embed, set the client allowance and the monthly allowance, and
	// grant the current month when it is due
	NetworkEmbedStarterSet NetworkEmbedStarterAction = "set"
	// end the allowance's term now; no later month is granted
	NetworkEmbedStarterStop NetworkEmbedStarterAction = "stop"
)

type NetworkEmbedStarterArgs struct {
	NetworkId        server.Id
	Action           NetworkEmbedStarterAction
	MonthlyByteCount ByteCount
	Months           int
	ClientLimit      int
	// true: a new term holds at least Months full months from its start
	// (NetworkEmbedAcceptedTermEnd), as an accepted self-serve offer's does.
	// false: it ends Months calendar months after its start's month begins
	// (NetworkEmbedGrantTermEnd), the ops command's.
	AcceptedTerm bool
}

// What the ops command reads, decides and, for a commit, writes.
type NetworkEmbedStarterPlan struct {
	Time time.Time
	Args NetworkEmbedStarterArgs

	// the network now
	NetworkExists bool
	// why the id names no live network (LiveNetworkRefusal); "" when it does
	NetworkRefusal      string
	EmbedEnabled        bool
	EmbedEverEnabled    bool
	ClientLimit         int
	ClientLimitOverride bool
	Grant               *NetworkEmbedGrant

	// what a commit writes: the allowance after it, and whether it grants the
	// month containing Time, with that grant's window
	MonthStartTime      time.Time
	NextGrant           *NetworkEmbedGrant
	GrantsMonth         bool
	MonthGrantStartTime time.Time
	MonthGrantEndTime   time.Time

	// why a commit would write nothing; empty when it can write
	Refusals []string
	// set when a commit can write
	Digest string

	// a commit
	Committed    bool
	MonthGrant   *NetworkEmbedMonthGrant
	AuditEventId *server.Id
}

func (self *NetworkEmbedStarterPlan) refuse(format string, args ...any) {
	self.Refusals = append(self.Refusals, fmt.Sprintf(format, args...))
}

// Reads the network's state at now and decides what a commit writes. Pure but
// for the reads; forUpdate locks the allowance row for a commit.
func readNetworkEmbedStarterPlan(ctx context.Context, query server.PgCanQuery, args NetworkEmbedStarterArgs, now time.Time, forUpdate bool) *NetworkEmbedStarterPlan {
	plan := &NetworkEmbedStarterPlan{
		Time: now,
		Args: args,
	}
	result, err := query.Query(ctx, `SELECT true FROM network WHERE network_id = $1`, args.NetworkId)
	server.WithPgResult(result, err, func() {
		plan.NetworkExists = result.Next()
	})
	plan.NetworkRefusal = LiveNetworkRefusal(ctx, query, args.NetworkId)
	plan.EmbedEnabled, plan.EmbedEverEnabled = readNetworkEmbedState(ctx, query, args.NetworkId)
	plan.ClientLimit, plan.ClientLimitOverride = readNetworkTopLevelClientLimit(ctx, query, args.NetworkId)
	plan.Grant = readNetworkEmbedGrant(ctx, query, args.NetworkId, forUpdate)
	decideNetworkEmbedStarterPlan(plan)
	return plan
}

// Decides what a commit writes from what the plan read (pure).
func decideNetworkEmbedStarterPlan(plan *NetworkEmbedStarterPlan) {
	args := plan.Args
	now := plan.Time
	plan.MonthStartTime, _ = EmbedGrantMonth(now)
	plan.Refusals = nil
	plan.NextGrant = nil
	plan.GrantsMonth = false
	plan.Digest = ""

	switch {
	case plan.NetworkRefusal != "":
		// for a user's id, the refusal names the network it administers
		plan.refuse("%s", plan.NetworkRefusal)
	case !plan.NetworkExists:
		plan.refuse("no network has id %s", args.NetworkId)
	}
	switch args.Action {
	case NetworkEmbedStarterShow:
		// read only: nothing to decide
		return
	case NetworkEmbedStarterSet:
		if args.MonthlyByteCount <= 0 || MaxNetworkEmbedGrantMonthlyByteCount < args.MonthlyByteCount {
			plan.refuse("the monthly data must be more than 0 and at most %d bytes, not %d", MaxNetworkEmbedGrantMonthlyByteCount, args.MonthlyByteCount)
		}
		monthsValid := 1 <= args.Months && args.Months <= MaxNetworkEmbedGrantMonths
		if !monthsValid {
			plan.refuse("the term must be 1 to %d months, not %d", MaxNetworkEmbedGrantMonths, args.Months)
		}
		if message := networkTopLevelClientLimitMessage(args.ClientLimit); message != "" {
			plan.refuse("client limit %d: %s", args.ClientLimit, message)
		}
		next := &NetworkEmbedGrant{
			NetworkId:        args.NetworkId,
			MonthlyByteCount: args.MonthlyByteCount,
			StartTime:        now,
			CreateTime:       now,
			UpdateTime:       now,
		}
		if grant := plan.Grant; grant != nil {
			next.CycleStartTime = grant.CycleStartTime
			next.BalanceId = grant.BalanceId
			next.CreateTime = grant.CreateTime
			// a running term keeps its start; an ended one starts a new term now
			if !now.Before(grant.StartTime) && now.Before(grant.EndTime) {
				next.StartTime = grant.StartTime
			}
		}
		if args.AcceptedTerm {
			next.EndTime = NetworkEmbedAcceptedTermEnd(next.StartTime, args.Months)
		} else {
			next.EndTime = NetworkEmbedGrantTermEnd(next.StartTime, args.Months)
		}
		if monthsValid && !now.Before(next.EndTime) {
			plan.refuse("a term of %d months from %s ends at %s, before now; stop the allowance instead", args.Months, next.StartTime.Format(time.RFC3339), next.EndTime.Format(time.RFC3339))
		}
		plan.NextGrant = next
		if next.Due(now) {
			plan.GrantsMonth = true
			plan.MonthGrantStartTime, plan.MonthGrantEndTime = NetworkEmbedGrantWindow(next.StartTime, next.EndTime, plan.MonthStartTime)
		}
	case NetworkEmbedStarterStop:
		grant := plan.Grant
		if grant == nil || now.Before(grant.StartTime) || !now.Before(grant.EndTime) {
			plan.refuse("the network has no running monthly allowance to stop")
			break
		}
		next := *grant
		next.EndTime = now
		next.UpdateTime = now
		plan.NextGrant = &next
	default:
		plan.refuse("unknown action %q", args.Action)
	}
	if len(plan.Refusals) == 0 {
		plan.Digest = networkEmbedStarterDigest(plan)
	}
}

// The sha256, in hex, of the plan's canonical text: the inputs, the month, and
// every field of the network's state a commit reads. A grant, a change of the
// allowance, the client limit or the Embed flag in between, or a new month,
// changes it, so a stale dry run or a repeated commit writes nothing.
func networkEmbedStarterDigest(plan *NetworkEmbedStarterPlan) string {
	formatTime := func(t time.Time) string {
		return t.UTC().Format(time.RFC3339Nano)
	}
	args := plan.Args
	lines := []string{
		"urnetwork embed-starter v1",
		"network " + args.NetworkId.String(),
		"action " + args.Action,
		fmt.Sprintf("monthly_bytes %d", args.MonthlyByteCount),
		fmt.Sprintf("months %d", args.Months),
		fmt.Sprintf("client_limit %d", args.ClientLimit),
		"month " + formatTime(plan.MonthStartTime),
		fmt.Sprintf("embed enabled=%t ever=%t", plan.EmbedEnabled, plan.EmbedEverEnabled),
		fmt.Sprintf("limit %d override=%t", plan.ClientLimit, plan.ClientLimitOverride),
	}
	if args.AcceptedTerm {
		// only then, so the ops command's digests are unchanged
		lines = append(lines, "term accepted")
	}
	if grant := plan.Grant; grant != nil {
		cycleStartTime := "none"
		if grant.CycleStartTime != nil {
			cycleStartTime = formatTime(*grant.CycleStartTime)
		}
		balanceId := "none"
		if grant.BalanceId != nil {
			balanceId = grant.BalanceId.String()
		}
		lines = append(lines, fmt.Sprintf(
			"allowance %d %s %s cycle=%s balance=%s created=%s updated=%s",
			grant.MonthlyByteCount,
			formatTime(grant.StartTime),
			formatTime(grant.EndTime),
			cycleStartTime,
			balanceId,
			formatTime(grant.CreateTime),
			formatTime(grant.UpdateTime),
		))
	} else {
		lines = append(lines, "allowance none")
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// The dry run at now (server.NowUtc, or a test's time): the plan in one
// read-only transaction.
func PlanNetworkEmbedStarterAt(ctx context.Context, args NetworkEmbedStarterArgs, now time.Time) (plan *NetworkEmbedStarterPlan) {
	server.Tx(ctx, func(tx server.PgTx) {
		plan = readNetworkEmbedStarterPlan(ctx, tx, args, now, false)
	}, pgx.ReadOnly)
	return
}

// The audit_network_event details of a commit.
type networkEmbedStarterAudit struct {
	Command          string     `json:"command"`
	Action           string     `json:"action"`
	Digest           string     `json:"digest"`
	MonthlyByteCount ByteCount  `json:"monthly_byte_count"`
	Months           int        `json:"months"`
	ClientLimit      int        `json:"client_limit"`
	StartTime        time.Time  `json:"start_time"`
	EndTime          time.Time  `json:"end_time"`
	MonthBalanceId   *server.Id `json:"month_balance_id,omitempty"`
}

// Writes the plan when its digest is expect, at now (server.NowUtc, or a
// test's time), in one ReadCommitted transaction under the network's
// lifecycle lock: for a set, the Embed flag, the client allowance, the
// monthly allowance and the current month's grant when it is due; for a stop,
// the term's end. A new term and its first month's grant start at now.
// Returns the plan it read under the lock, and an error when it refuses or
// fails, in which case nothing was written.
func CommitNetworkEmbedStarterAt(ctx context.Context, args NetworkEmbedStarterArgs, expect string, now time.Time) (plan *NetworkEmbedStarterPlan, returnErr error) {
	if args.Action != NetworkEmbedStarterSet && args.Action != NetworkEmbedStarterStop {
		return nil, fmt.Errorf("embed-starter: a commit sets or stops, not %q", args.Action)
	}
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			plan, returnErr = commitNetworkEmbedStarterInTx(ctx, tx, args, expect, now)
		}, server.TxReadCommitted, server.OptNoRetry())
	}, func(err error) {
		if plan != nil {
			plan.Committed = false
			plan.MonthGrant = nil
			plan.AuditEventId = nil
		}
		returnErr = err
	})
	if returnErr == nil && plan != nil && plan.Committed {
		// this process sees the change at once; others within the cache ttls
		networkEmbedLocal.Remove(args.NetworkId)
		networkClientLimitLocal.Remove(args.NetworkId)
	}
	return
}

// The body of a commit. Every refusal returns before the first write, so the
// transaction ends having written nothing; a failure after the first write
// raises, which rolls the whole commit back.
func commitNetworkEmbedStarterInTx(ctx context.Context, tx server.PgTx, args NetworkEmbedStarterArgs, expect string, now time.Time) (*NetworkEmbedStarterPlan, error) {
	// the network cannot be deleted before this transaction ends
	if err := LockPaymentNetworkInTx(tx, ctx, args.NetworkId); err != nil {
		if !errors.Is(err, ErrPaymentNetworkNotFound) {
			return nil, err
		}
	}
	plan := readNetworkEmbedStarterPlan(ctx, tx, args, now, true)
	if 0 < len(plan.Refusals) {
		return plan, ErrNetworkEmbedStarterRefused
	}
	if plan.Digest != expect {
		return plan, ErrNetworkEmbedStarterDigestMismatch
	}
	applyNetworkEmbedStarterPlanInTx(ctx, tx, plan, "bringyourctl network embed-starter")
	return plan, nil
}

// Writes a plan read under the network's lifecycle lock that refuses
// nothing, in the caller's ReadCommitted transaction: for a set, the Embed
// flag, the client allowance, the monthly allowance and the current month's
// grant when it is due; for a stop, the term's end; and an audit_network_event
// naming command. A failure raises, which rolls the whole transaction back.
func applyNetworkEmbedStarterPlanInTx(ctx context.Context, tx server.PgTx, plan *NetworkEmbedStarterPlan, command string) {
	args := plan.Args
	now := plan.Time

	next := plan.NextGrant
	switch args.Action {
	case NetworkEmbedStarterSet:
		enableNetworkEmbedInTx(ctx, tx, args.NetworkId, now)
		upsertNetworkTopLevelClientLimitInTx(ctx, tx, args.NetworkId, args.ClientLimit, now)
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_embed_grant (
					network_id,
					monthly_byte_count,
					start_time,
					end_time,
					create_time,
					update_time
				)
				VALUES ($1, $2, $3, $4, $5, $5)
				ON CONFLICT (network_id) DO UPDATE
				SET
					monthly_byte_count = $2,
					start_time = $3,
					end_time = $4,
					update_time = $5
			`,
			args.NetworkId,
			next.MonthlyByteCount,
			next.StartTime,
			next.EndTime,
			now,
		))
		plan.MonthGrant = grantNetworkEmbedMonthInTx(ctx, tx, args.NetworkId, now)
		// the printed plan is what was written
		if (plan.MonthGrant != nil) != plan.GrantsMonth {
			server.Raise(fmt.Errorf("embed-starter: the plan grants the month %t, the commit %t; nothing was written", plan.GrantsMonth, plan.MonthGrant != nil))
		}
	case NetworkEmbedStarterStop:
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_embed_grant
				SET
					end_time = $2,
					update_time = $2
				WHERE network_id = $1
			`,
			args.NetworkId,
			now,
		))
	}

	var monthBalanceId *server.Id
	if plan.MonthGrant != nil {
		monthBalanceId = &plan.MonthGrant.BalanceId
	}
	details, err := json.Marshal(&networkEmbedStarterAudit{
		Command:          command,
		Action:           args.Action,
		Digest:           plan.Digest,
		MonthlyByteCount: next.MonthlyByteCount,
		Months:           args.Months,
		ClientLimit:      args.ClientLimit,
		StartTime:        next.StartTime,
		EndTime:          next.EndTime,
		MonthBalanceId:   monthBalanceId,
	})
	server.Raise(err)
	eventId := server.NewId()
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
		eventId,
		now,
		args.NetworkId,
		AuditEventTypeNetworkEmbedStarter,
		string(details),
	))
	plan.Committed = true
	plan.AuditEventId = &eventId
}

// The balance of a month's grant as the census reads it: its window, its
// bytes and what is left. nil when it is gone (retention deletes ended
// balances).
type NetworkEmbedGrantBalance struct {
	BalanceId             server.Id
	StartTime             time.Time
	EndTime               time.Time
	StartBalanceByteCount ByteCount
	BalanceByteCount      ByteCount
	Active                bool
}

func GetNetworkEmbedGrantBalance(ctx context.Context, balanceId server.Id) (balance *NetworkEmbedGrantBalance) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					start_time,
					end_time,
					start_balance_byte_count,
					balance_byte_count,
					active
				FROM transfer_balance
				WHERE balance_id = $1
			`,
			balanceId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				balance = &NetworkEmbedGrantBalance{BalanceId: balanceId}
				server.Raise(result.Scan(
					&balance.StartTime,
					&balance.EndTime,
					&balance.StartBalanceByteCount,
					&balance.BalanceByteCount,
					&balance.Active,
				))
			}
		})
	})
	return
}
