package work

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The arguments and results of a build that sums by another rule: its partial
// sums have other names.
type otherRuleRollup struct {
	MinTime *time.Time                  `json:"min_time,omitempty"`
	Day     *model.TransferCloseByteSum `json:"day,omitempty"`
}

type otherRuleClock struct {
	TotalTransferByteCount string               `json:"total_transfer_byte_count"`
	Progress               *model.ClockBackfill `json:"progress,omitempty"`
}

// Hands a value over as a task's arguments or result are.
func handOver(from any, to any) {
	encoded, err := json.Marshal(from)
	server.Raise(err)
	server.Raise(json.Unmarshal(encoded, to))
}

// A partial sum after the first contracts of a window, too large to go on from.
func fullPartialSum(start time.Time, end time.Time, terminalOnly bool) model.TransferCloseByteSum {
	return model.TransferCloseByteSum{
		Start:           start,
		End:             end,
		TerminalOnly:    terminalOnly,
		AfterCloseTime:  start.Add(time.Minute),
		AfterContractId: server.NewId(),
		ContractCount:   2000,
		ByteCount:       math.MaxInt64 - 1,
	}
}

// A day whose partial sum another rule made starts over at its first contract
// and keeps its place in the chain.
func TestTransferAuditRollupStartsADayOfAnotherRuleOver(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		dayEnd := server.NowUtc().Truncate(24 * time.Hour)
		dayStart := dayEnd.Add(-24 * time.Hour)
		seedTransferCloseCheckpointWindow(ctx, dayStart, dayEnd)
		want := transferCloseCheckpointExpectedSum(ctx, dayStart, dayEnd, false)

		partial := fullPartialSum(dayStart, dayEnd, false)
		other := &otherRuleRollup{MinTime: &dayStart, Day: &partial}
		// a pending run, and an unfinished result whose post is still due
		args := &RollupTransferAuditEventsArgs{}
		handOver(other, args)
		unfinished := &RollupTransferAuditEventsResult{}
		handOver(other, unfinished)
		next, _ := nextTransferAuditRollup(server.NowUtc(), unfinished)

		var result *RollupTransferAuditEventsResult
		var runErr error
		server.HandleError(func() {
			result, runErr = RollupTransferAuditEvents(args, clientSession)
		}, func(err error) { runErr = err })
		if runErr != nil || result.DayCount != 1 {
			t.Fatalf("the day didn't complete: %+v, %v", result, runErr)
		}
		if next.MinTime == nil || !next.MinTime.Equal(dayStart) || next.Day != nil {
			t.Fatalf("the run after an unfinished one of another rule has %+v, want only its day's start", next)
		}
		var dayCount int
		var byteCount model.ByteCount
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
				SELECT count(*), COALESCE(sum(transfer_byte_count), 0)::bigint FROM audit_contract_event
				WHERE event_details = $1 AND $2 <= event_time AND event_time < $3
				`,
				model.AuditEventDetailsTransferRollup, dayStart, dayEnd,
			).Scan(&dayCount, &byteCount))
		})
		if dayCount != 1 || byteCount != want {
			t.Fatalf("the day has %d rows and %d bytes, want one row of %d", dayCount, byteCount, want)
		}
	})
}

// A clock walk that another rule began starts over, from a pending run and from
// an unfinished result whose post is still due.
func TestBackfillClockStartsAWalkOfAnotherRuleOver(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		end := server.NowUtc().Add(-time.Minute)
		seedTransferCloseCheckpointWindow(ctx, end.Add(-24*time.Hour), end)
		want := transferCloseCheckpointExpectedSum(ctx, model.ClockSinceTime, server.NowUtc(), true)
		other := &otherRuleClock{Progress: &model.ClockBackfill{Tail: fullPartialSum(model.ClockSinceTime, end, true)}}

		args := &BackfillClockArgs{}
		handOver(other, args)
		var result *BackfillClockResult
		var runErr error
		server.HandleError(func() {
			result, runErr = BackfillClock(args, clientSession)
		}, func(err error) { runErr = err })
		if runErr != nil || result.TotalTransferByteCount != strconv.FormatInt(want, 10) {
			t.Fatalf("the clock's walk ended with %+v, %v, want %d bytes", result, runErr, want)
		}

		unfinished := &BackfillClockResult{}
		handOver(other, unfinished)
		next := &BackfillClockArgs{}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE run_once_key = '["backfill_clock",9]'`))
			server.Raise(BackfillClockPost(&BackfillClockArgs{}, unfinished, clientSession, tx))
			var argsJson string
			server.Raise(tx.QueryRow(ctx, `SELECT args_json FROM pending_task WHERE run_once_key = '["backfill_clock",9]'`).Scan(&argsJson))
			server.Raise(json.Unmarshal([]byte(argsJson), next))
		})
		if next.Progress != nil {
			t.Fatalf("the run after an unfinished one of another rule goes on from %+v", next.Progress)
		}
	})
}

// A build of another rule finds none of this build's partial sums and starts
// over, at the same day.
func TestABuildOfAnotherRuleStartsPartialSumsOver(t *testing.T) {
	dayStart := time.Date(2026, time.December, 20, 0, 0, 0, 0, time.UTC)
	day := fullPartialSum(dayStart, dayStart.Add(24*time.Hour), false)
	progress := &model.ClockBackfill{Tail: fullPartialSum(model.ClockSinceTime, dayStart, true)}
	for _, value := range []any{
		&RollupTransferAuditEventsArgs{MinTime: &dayStart, Day: &day},
		&RollupTransferAuditEventsResult{MinTime: &dayStart, Day: &day},
	} {
		other := &otherRuleRollup{}
		handOver(value, other)
		if other.Day != nil || other.MinTime == nil || !other.MinTime.Equal(dayStart) {
			t.Fatalf("%T hands over %+v, want only the day's start", value, other)
		}
	}
	for _, value := range []any{&BackfillClockArgs{Progress: progress}, &BackfillClockResult{Progress: progress}} {
		other := &otherRuleClock{}
		handOver(value, other)
		if other.Progress != nil || other.TotalTransferByteCount != "" {
			t.Fatalf("%T hands over %+v, want nothing", value, other)
		}
	}
}
