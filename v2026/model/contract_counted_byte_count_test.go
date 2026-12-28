package model

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Both forms of the shared rule give the same count, for a size the statement
// holds and for one it reads by the contract's key: with no close, one of zero,
// below, at and above the contract's size, and the largest a close can hold. A
// close whose contract is gone counts nothing.
func TestContractCountedByteCountFormsAgree(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		closeTime := server.NowUtc().Add(-time.Hour)
		server.Tx(ctx, func(tx server.PgTx) {
			for _, capacity := range []ByteCount{0, 1000, math.MaxInt64} {
				// -1 stands for no close
				for _, received := range []ByteCount{-1, 0, 400, 1000, 1700, math.MaxInt64} {
					contractId := server.NewId()
					server.RaisePgResult(tx.Exec(
						ctx,
						`
						INSERT INTO transfer_contract (
							contract_id, source_network_id, source_id, destination_network_id, destination_id,
							transfer_byte_count, create_time, close_time
						)
						VALUES ($1, $1, $1, $1, $1, $2, $3, $3)
						`,
						contractId, capacity, closeTime,
					))
					if 0 <= received {
						server.RaisePgResult(tx.Exec(
							ctx,
							`INSERT INTO contract_close (contract_id, close_time, party, used_transfer_byte_count) VALUES ($1, $2, $3, $4)`,
							contractId, closeTime, ContractPartyDestination, received,
						))
					}
					want := contractCountedByteCount(capacity, received)
					if want < 0 || capacity < want || max(0, received) < want {
						t.Fatalf("%d received of a contract of %d counts %d", received, capacity, want)
					}
					var held, read ByteCount
					server.Raise(tx.QueryRow(
						ctx,
						`
						SELECT
							`+contractCountedByteCountSql("contract_close.used_transfer_byte_count", "contract.transfer_byte_count")+`,
							`+contractCountedByteCountSql("contract_close.used_transfer_byte_count", contractSizeSql("contract.contract_id"))+`
						FROM transfer_contract AS contract
						LEFT JOIN contract_close ON
							contract_close.contract_id = contract.contract_id AND
							contract_close.party = $2
						WHERE contract.contract_id = $1
						`,
						contractId, ContractPartyDestination,
					).Scan(&held, &read))
					if held != want || read != want {
						t.Fatalf("%d received of a contract of %d counts %d and %d in SQL, want %d", received, capacity, held, read, want)
					}
				}
			}
			var gone ByteCount
			server.Raise(tx.QueryRow(ctx, `SELECT `+contractCountedByteCountSql("400::bigint", contractSizeSql("$1")), server.NewId()).Scan(&gone))
			if gone != 0 {
				t.Fatalf("a close without its contract counts %d, want 0", gone)
			}
		})
	})
}

// A chain behind the reaper's floor resumes at the first day it never wrote whose
// contracts the reaper's horizon still leaves whole, and at the floor when every
// such day has its row. A day the horizon can have reached stays out.
func TestTransferAuditRollupResumesAtADayItNeverWrote(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		const day = 24 * time.Hour
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		now := time.Date(2026, time.November, 28, 10, 0, 0, 0, time.UTC)
		firstDay := TransferAuditRollupFirstDay(now)
		minTime := firstDay.Add(-9 * day)
		write := func(dayStart time.Time) {
			AdvanceTransferAuditRollupDay(ctx, &TransferCloseByteSum{Start: dayStart, End: dayStart.Add(day), Complete: true}, 1)
		}
		require := func(name string, minTime time.Time, want time.Time) {
			t.Helper()
			if got := TransferAuditRollupResumeDay(ctx, minTime, now); !got.Equal(want) {
				t.Fatalf("%s: a chain from %s resumes at %s, want %s", name, minTime.Format(time.DateOnly), got.Format(time.DateOnly), want.Format(time.DateOnly))
			}
		}

		server.Raise(SetContractHorizonControl(ctx, map[string]string{ContractHorizonControlFieldHorizonDays: "16"}))
		require("a horizon two days over the floor", minTime, firstDay.Add(-2*day))
		require("a chain one day behind", firstDay.Add(-day), firstDay.Add(-day))
		require("a chain at the floor", firstDay, firstDay)
		write(firstDay.Add(-2 * day))
		require("the earliest day has its row", minTime, firstDay.Add(-day))
		write(firstDay.Add(-day))
		require("every day has its row", minTime, firstDay)

		server.Raise(SetContractHorizonControl(ctx, map[string]string{ContractHorizonControlFieldHorizonDays: "14"}))
		require("a horizon at the floor", firstDay.Add(-3*day), firstDay)
		// a horizon longer than any the reaper has held vouches for no day more
		server.Raise(SetContractHorizonControl(ctx, map[string]string{ContractHorizonControlFieldHorizonDays: "60"}))
		require("a long horizon", minTime, firstDay.Add(ContractHorizonFloor-ContractHorizonSnHold))
	})
}
