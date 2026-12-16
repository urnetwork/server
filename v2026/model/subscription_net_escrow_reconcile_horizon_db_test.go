package model

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The page statement before the horizon, kept to compare with: it tests every
// candidate for an open contract.
const netEscrowNoncurrentOpenBalancePageBeforeHorizonSQL = `
    SELECT transfer_balance.balance_id, transfer_balance.network_id,
        ` + netEscrowOpenBalanceWitnessSQL + ` AS has_open_escrow
    FROM (
        SELECT balance_id, network_id
        FROM transfer_balance
        WHERE
            NOT (
                transfer_balance.active = true AND
                transfer_balance.start_time <= $1 AND $1 < transfer_balance.end_time
            ) AND
            transfer_balance.balance_id > $2
        ORDER BY transfer_balance.balance_id
        LIMIT $3
    ) AS transfer_balance
    ORDER BY transfer_balance.balance_id
`

type netEscrowHorizonTestPageRow struct {
	balanceId     server.Id
	networkId     server.Id
	endTime       time.Time
	hasOpenEscrow bool
}

// One balance with a window and, when escrow is set, one escrow row on a
// contract of today in the given state.
func insertNetEscrowHorizonTestBalance(
	ctx context.Context,
	f netEscrowOrderingTestFixture,
	start, end time.Time,
	balanceByteCount ByteCount,
	escrow bool,
	settled bool,
	dispute bool,
	outcome any,
) server.Id {
	balanceId := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_balance
			(balance_id,network_id,start_time,end_time,start_balance_byte_count,balance_byte_count,net_revenue_nano_cents)
			VALUES ($1,$2,$3,$4,1000,$5,0)`, balanceId, f.sourceNetworkId, start, end, balanceByteCount))
		if escrow {
			contractId := server.NewId()
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_contract
				(contract_id,source_network_id,source_id,destination_network_id,destination_id,
				 payer_network_id,transfer_byte_count,dispute,outcome)
				VALUES ($1,$2,$3,$4,$5,$2,17,$6,$7)`,
				contractId, f.sourceNetworkId, f.sourceId, f.destinationNetworkId, f.destinationId, dispute, outcome))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_escrow
				(contract_id,balance_id,balance_byte_count,settled,redis_reserved)
				VALUES ($1,$2,17,$3,false)`, contractId, balanceId, settled))
		}
	})
	return balanceId
}

func readNetEscrowHorizonTestPage(ctx context.Context, sql string, now time.Time, args ...any) []netEscrowHorizonTestPageRow {
	rows := []netEscrowHorizonTestPageRow{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, sql, append([]any{now, server.Id{}, 100000}, args...)...)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var row netEscrowHorizonTestPageRow
				if len(args) == 0 {
					server.Raise(result.Scan(&row.balanceId, &row.networkId, &row.hasOpenEscrow))
				} else {
					server.Raise(result.Scan(&row.balanceId, &row.networkId, &row.endTime, &row.hasOpenEscrow))
				}
				rows = append(rows, row)
			}
		})
	})
	return rows
}

// For generated balances in every state, the page with no horizon is the
// page before the change, row for row; with a horizon it has the same rows,
// and the same answers for every balance that ends at or after the horizon.
func TestNetEscrowNoncurrentPageFromAHorizonIsTheFullPage(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		now := server.NowUtc()
		// a fixed seed, so a failure reproduces
		random := rand.New(rand.NewPCG(1204, 13))
		for range 300 {
			end := now.Add(time.Duration(random.IntN(800*24)-400*24) * time.Hour)
			start := end.Add(-time.Duration(1+random.IntN(60*24)) * time.Hour)
			balanceByteCount := ByteCount(random.IntN(2) * 1000)
			var outcome any
			if random.IntN(3) == 0 {
				outcome = "canceled"
			}
			insertNetEscrowHorizonTestBalance(ctx, f, start, end, balanceByteCount,
				random.IntN(4) != 0, random.IntN(4) == 0, random.IntN(5) == 0, outcome)
		}
		before := readNetEscrowHorizonTestPage(ctx, netEscrowNoncurrentOpenBalancePageBeforeHorizonSQL, now)
		full := readNetEscrowHorizonTestPage(ctx, netEscrowNoncurrentOpenBalancePageSQL, now, nil)
		if len(before) < 100 || len(full) != len(before) {
			t.Fatalf("%d candidates with no horizon, %d before", len(full), len(before))
		}
		openCount := 0
		for i := range before {
			if full[i].balanceId != before[i].balanceId || full[i].networkId != before[i].networkId || full[i].hasOpenEscrow != before[i].hasOpenEscrow {
				t.Fatalf("row %d with no horizon %+v, before %+v", i, full[i], before[i])
			}
			if before[i].hasOpenEscrow {
				openCount += 1
			}
		}
		if openCount < 10 {
			t.Fatalf("only %d generated balances have an open contract", openCount)
		}
		for _, horizon := range []time.Time{now.Add(-400 * 24 * time.Hour), now.Add(-30 * 24 * time.Hour), now.Add(-24 * time.Hour), now, now.Add(400 * 24 * time.Hour)} {
			// the database keeps times to the microsecond, and a generated end
			// can fall on a horizon
			horizon = horizon.Truncate(time.Microsecond)
			partial := readNetEscrowHorizonTestPage(ctx, netEscrowNoncurrentOpenBalancePageSQL, now, horizon)
			if len(partial) != len(before) {
				t.Fatalf("horizon %s: %d candidates, %d before", horizon, len(partial), len(before))
			}
			for i := range before {
				want := before[i].hasOpenEscrow && !partial[i].endTime.Before(horizon)
				if partial[i].balanceId != before[i].balanceId || partial[i].hasOpenEscrow != want {
					t.Fatalf("horizon %s, row %d: %+v, want open %t", horizon, i, partial[i], want)
				}
			}
		}
	})
}

// End to end: a full pass sets the horizon below every balance in which it
// found an open contract; a pass from that horizon repairs the same balances
// as a full pass; and a balance below the horizon is not tested, which the
// one with an open contract no admission could make shows.
func TestNetEscrowReconcileFromAHorizonRepairsWhatAFullPassRepairs(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		settings := DefaultNetEscrowReconcileSettings()
		now := server.NowUtc()
		day := 24 * time.Hour
		// ended an hour ago, with an open contract: tested by every pass
		recent := insertNetEscrowHorizonTestBalance(ctx, f, now.Add(-2*day), now.Add(-time.Hour), 1000, true, false, false, nil)
		// ended 40 days ago with a contract still open (a stuck dispute)
		oldOpenEnd := now.Add(-40 * day)
		oldOpen := insertNetEscrowHorizonTestBalance(ctx, f, oldOpenEnd.Add(-30*day), oldOpenEnd, 1000, true, false, true, nil)
		// ended a year ago: no escrow, and a closed contract whose escrow a
		// best-effort post left unsettled
		yearAgo := now.Add(-365 * day)
		quiet := insertNetEscrowHorizonTestBalance(ctx, f, yearAgo.Add(-30*day), yearAgo, 1000, false, false, false, nil)
		insertNetEscrowHorizonTestBalance(ctx, f, yearAgo.Add(-30*day), yearAgo, 1000, true, false, false, "canceled")

		drift, count, horizon, full := ReconcileCachedNetEscrowWithHorizon(ctx, nil, settings)
		if !full || horizon == nil {
			t.Fatalf("the first pass was not full: %+v", horizon)
		}
		// the database keeps the end to the microsecond
		if d := horizon.EndedBeforeTime.Sub(oldOpenEnd); d < -time.Millisecond || time.Millisecond < d {
			t.Fatalf("horizon ended before %s, want the old open balance's end %s", horizon.EndedBeforeTime, oldOpenEnd)
		}
		if count != 3 || drift[f.sourceNetworkId] != -34 {
			t.Fatalf("full pass count=%d drift=%d, want 3 balances and -34", count, drift[f.sourceNetworkId])
		}
		encoded, err := json.Marshal(horizon)
		server.Raise(err)
		var carried NetEscrowReconcileHorizon
		server.Raise(json.Unmarshal(encoded, &carried))

		// both lose their mirrors again: the pass from the horizon and a
		// full pass each find and repair the same
		lose := func() {
			Testing_DeleteNetEscrow(ctx, recent)
			Testing_DeleteNetEscrow(ctx, oldOpen)
		}
		lose()
		partialDrift, partialCount, next, full := ReconcileCachedNetEscrowWithHorizon(ctx, &carried, settings)
		if full || next == nil || !next.EndedBeforeTime.Equal(carried.EndedBeforeTime) {
			t.Fatalf("the pass from the horizon was full %t or moved it: %+v", full, next)
		}
		lose()
		fullDrift, fullCount := ReconcileCachedNetEscrow(ctx)
		if partialCount != fullCount || partialDrift[f.sourceNetworkId] != fullDrift[f.sourceNetworkId] || fullDrift[f.sourceNetworkId] != -34 {
			t.Fatalf("from the horizon count=%d drift=%d, full count=%d drift=%d",
				partialCount, partialDrift[f.sourceNetworkId], fullCount, fullDrift[f.sourceNetworkId])
		}
		for _, balanceId := range []server.Id{recent, oldOpen} {
			if got := Testing_NetEscrowByteCount(ctx, balanceId); got != 17 {
				t.Fatalf("balance %s mirror=%d, want 17", balanceId, got)
			}
		}

		// an open contract on the balance that ended a year ago, which no
		// admission can make: only a full pass tests that balance
		contractId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_contract
				(contract_id,source_network_id,source_id,destination_network_id,destination_id,
				 payer_network_id,transfer_byte_count,dispute)
				VALUES ($1,$2,$3,$4,$5,$2,17,false)`,
				contractId, f.sourceNetworkId, f.sourceId, f.destinationNetworkId, f.destinationId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_escrow
				(contract_id,balance_id,balance_byte_count,settled,redis_reserved)
				VALUES ($1,$2,17,false,false)`, contractId, quiet))
		})
		_, partialCount, _, _ = ReconcileCachedNetEscrowWithHorizon(ctx, &carried, settings)
		if partialCount != 3 || Testing_NetEscrowByteCount(ctx, quiet) != 0 {
			t.Fatalf("the pass from the horizon tested a balance below it: count=%d", partialCount)
		}
		_, fullCount = ReconcileCachedNetEscrow(ctx)
		if fullCount != 4 || Testing_NetEscrowByteCount(ctx, quiet) != 17 {
			t.Fatalf("a full pass missed the balance below the horizon: count=%d", fullCount)
		}
	})
}

// The cost on the same balances: a page from a horizon a day ago reads a
// fraction of the blocks the full page reads, when most balances ended long
// ago and left closed contracts' escrow unsettled. Testing every balance
// again fails this.
func TestNetEscrowNoncurrentPageFromAHorizonReadsAFraction(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		now := server.NowUtc()
		// 4,000 balances that ended 30 to 300 days ago, each with 4 closed
		// contracts whose escrow a best-effort post left unsettled, and 40 that
		// ended an hour ago with an open contract
		contractIdPrefix := fmt.Sprintf("%012x", now.UnixMilli())
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO transfer_balance
					(balance_id,network_id,start_time,end_time,start_balance_byte_count,balance_byte_count,net_revenue_nano_cents)
				SELECT md5('horizon-cost-'||n)::uuid, $1,
					$2::timestamp - make_interval(days => 31 + n % 270),
					$2::timestamp - make_interval(days => 30 + n % 270),
					1000, 1000, 0
				FROM generate_series(1, 4000) n
			`, f.sourceNetworkId, now))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO transfer_contract
					(contract_id,source_network_id,source_id,destination_network_id,destination_id,payer_network_id,transfer_byte_count,dispute,outcome)
				SELECT ($2 || lpad(to_hex(n), 20, '0'))::uuid, $1, $3, $4, $5, $1, 17, false, 'canceled'
				FROM generate_series(1, 16000) n
			`, f.sourceNetworkId, contractIdPrefix, f.sourceId, f.destinationNetworkId, f.destinationId))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO transfer_escrow (contract_id,balance_id,balance_byte_count,settled,redis_reserved)
				SELECT ($1 || lpad(to_hex(n), 20, '0'))::uuid, md5('horizon-cost-'||(1 + (n - 1) % 4000))::uuid, 17, false, false
				FROM generate_series(1, 16000) n
			`, contractIdPrefix))
		})
		for range 40 {
			insertNetEscrowHorizonTestBalance(ctx, f, now.Add(-48*time.Hour), now.Add(-time.Hour), 1000, true, false, false, nil)
		}
		server.Db(ctx, func(conn server.PgConn) {
			server.RaisePgResult(conn.Exec(ctx, `ANALYZE transfer_balance, transfer_escrow, transfer_contract`))
		})
		blocks := func(horizon *time.Time) int64 {
			var plan []byte
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) `+netEscrowNoncurrentOpenBalancePageSQL,
					now, server.Id{}, 10000, horizon).Scan(&plan))
			})
			var explained []struct {
				Plan struct {
					SharedHitBlocks  int64 `json:"Shared Hit Blocks"`
					SharedReadBlocks int64 `json:"Shared Read Blocks"`
				} `json:"Plan"`
			}
			server.Raise(json.Unmarshal(plan, &explained))
			return explained[0].Plan.SharedHitBlocks + explained[0].Plan.SharedReadBlocks
		}
		// warm, then measure each
		blocks(nil)
		fullBlocks := blocks(nil)
		horizon := now.Add(-24 * time.Hour)
		partialBlocks := blocks(&horizon)
		t.Logf("one page of 4,040 ended balances: %d blocks with no horizon, %d from a horizon a day ago", fullBlocks, partialBlocks)
		if fullBlocks < 5*partialBlocks {
			t.Fatalf("a page from a horizon read %d blocks, the full page %d", partialBlocks, fullBlocks)
		}
	})
}
