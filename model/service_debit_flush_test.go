//go:build sidecar_pending

package model

// QUOTA-M2-06: FlushServiceDebits under -tags sidecar_pending through .stack/server-test.sh. A kill at
// each step reruns to the same end with nothing debited twice and every token released; a database
// failover costs no debit and repeats none; a busy balance is skipped and revisited; a debit's day row
// lands on the day it applied, across 00:00 UTC; nothing pays anyone; a page stops at its deadline and
// hands on its cursor; FI-13(a) after each.

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// A balance whose id falls in shard, with byteCount, in window around now.
func testingShardBalance(ctx context.Context, networkId server.Id, shard int, byteCount int64, now time.Time) server.Id {
	for {
		balanceId := server.NewId()
		if ServiceDebitShard(balanceId) != shard {
			continue
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO transfer_balance (balance_id, network_id, start_time, end_time, start_balance_byte_count, net_revenue_nano_cents, balance_byte_count, pro)
					VALUES ($1, $2, $3, $4, $5, 0, $5, false)
				`,
				balanceId, networkId, now.Add(-time.Hour), now.Add(24*time.Hour), byteCount,
			))
		})
		return balanceId
	}
}

func testingBalanceByteCount(ctx context.Context, balanceId server.Id) (byteCount int64) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT balance_byte_count FROM transfer_balance WHERE balance_id = $1`, balanceId).Scan(&byteCount))
	})
	return
}

// The journal's rows of a balance: how many, and how many applied.
func testingServiceDebitRowCounts(ctx context.Context, balanceId server.Id) (rowCount int, appliedCount int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*), COUNT(*) FILTER (WHERE applied) FROM service_debit_journal WHERE balance_id = $1`,
			balanceId,
		).Scan(&rowCount, &appliedCount))
	})
	return
}

// The network's day rows by (day, meter).
func testingServiceUsage(ctx context.Context, networkId server.Id) (dayMeterQuantities map[string]int64) {
	dayMeterQuantities = map[string]int64{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT usage_day, meter, quantity FROM network_service_usage WHERE network_id = $1`, networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var day time.Time
				var meter string
				var quantity int64
				server.Raise(result.Scan(&day, &meter, &quantity))
				dayMeterQuantities[day.Format("2006-01-02")+" "+meter] = quantity
			}
		})
	})
	return
}

// Reserves a token on a balance as a lease's carve or a relayed contract would hold it.
func testingReserveToken(ctx context.Context, balanceId server.Id, token string, byteCount int64) {
	server.Redis(ctx, func(client server.RedisClient) {
		_, err := client.Eval(ctx, redisContractReservationScript, redisContractReservationKeys(balanceId),
			"reserve", token, "1000000000", byteCount, redisContractReservationLease.Milliseconds()).Result()
		server.Raise(err)
	})
}

// Whether a balance's reservations hold token.
func testingTokenHeld(ctx context.Context, balanceId server.Id, token string) (held bool) {
	server.Redis(ctx, func(client server.RedisClient) {
		found, err := client.HExists(ctx, redisContractReservationKeys(balanceId)[1], token).Result()
		server.Raise(err)
		held = found
	})
	return
}

// One balance's flush at clock, with hooks, until it reports no failure.
func testingFlushBalance(t testing.TB, ctx context.Context, balanceId server.Id, clock sidecar.Clock, hooks *serviceDebitFlushHooks) (applied int, released int, err error) {
	applied, released, busy, err := flushServiceDebitBalance(ctx, balanceId, clock, hooks)
	if busy {
		t.Fatalf("the balance read busy")
	}
	return applied, released, err
}

// A kill before the commit, after it, or after the releases: the rerun debits once in all, releases
// every token, and deletes every row.
func TestServiceDebitFlushKillPoints(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)
		clock := sidecartest.NewFakeClock(now)
		killed := errors.New("killed")
		for _, kill := range []string{"before commit", "after commit", "after release"} {
			networkId := server.NewId()
			balanceId := testingShardBalance(ctx, networkId, 3, 10000, now)
			lease := testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterTls, 300)
			relay := testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterRelay, 200)
			testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterEvs, 100)
			leaseToken := "svc/" + lease.String()
			relayToken := relay.String()
			testingReserveToken(ctx, balanceId, leaseToken, 300)
			testingReserveToken(ctx, balanceId, relayToken, 500)

			hooks := &serviceDebitFlushHooks{}
			switch kill {
			case "before commit":
				hooks.beforeCommit = func(server.Id) error { return killed }
			case "after commit":
				hooks.afterCommit = func(server.Id) error { return killed }
			case "after release":
				hooks.afterRelease = func(server.Id) error { return killed }
			}
			_, _, err := testingFlushBalance(t, ctx, balanceId, clock, hooks)
			if !errors.Is(err, killed) {
				t.Fatalf("%s: %v", kill, err)
			}
			rowCount, appliedCount := testingServiceDebitRowCounts(ctx, balanceId)
			connect.AssertEqual(t, rowCount, 3)
			switch kill {
			case "before commit":
				connect.AssertEqual(t, appliedCount, 0)
				connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(10000))
				connect.AssertEqual(t, testingTokenHeld(ctx, balanceId, leaseToken), true)
			case "after commit":
				connect.AssertEqual(t, appliedCount, 3)
				connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(9400))
				connect.AssertEqual(t, testingTokenHeld(ctx, balanceId, leaseToken), true)
				connect.AssertEqual(t, testingTokenHeld(ctx, balanceId, relayToken), true)
			case "after release":
				connect.AssertEqual(t, appliedCount, 3)
				connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(9400))
				connect.AssertEqual(t, testingTokenHeld(ctx, balanceId, leaseToken), false)
				connect.AssertEqual(t, testingTokenHeld(ctx, balanceId, relayToken), false)
			}

			_, released, err := testingFlushBalance(t, ctx, balanceId, clock, nil)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, released, 3)
			rowCount, _ = testingServiceDebitRowCounts(ctx, balanceId)
			connect.AssertEqual(t, rowCount, 0)
			connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(9400))
			connect.AssertEqual(t, testingTokenHeld(ctx, balanceId, leaseToken), false)
			connect.AssertEqual(t, testingTokenHeld(ctx, balanceId, relayToken), false)
			usage := testingServiceUsage(ctx, networkId)
			connect.AssertEqual(t, usage, map[string]int64{"2026-04-01 tls": 300, "2026-04-01 relay": 200, "2026-04-01 evs": 100})
		}
	})
}

// Ends the count idle sessions that the next owned transactions would run on, as a database failover ends every one.
func testingEndIdleOwnerSessions(t testing.TB, ctx context.Context, count int) {
	t.Helper()
	conns := []server.PgConn{}
	for range count {
		conns = append(conns, server.RaisePgResult(server.AcquireMaintenanceDbConn(ctx)))
	}
	pids := []int32{}
	for _, conn := range conns {
		pids = append(pids, int32(conn.Conn().PgConn().PID()))
		conn.Release()
	}
	endedCount := 0
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FILTER (WHERE pg_terminate_backend(pid, 5000)) FROM unnest($1::integer[]) AS idle(pid)`,
			pids,
		).Scan(&endedCount))
	}, server.OptNoRetry())
	connect.AssertEqual(t, endedCount, count)
}

// A database failover ends every session. The debit it cuts before its commit leaves the balance and its rows as they
// were, and the next flush debits them once. The ended sessions that still sit in the pool fail no flush: not that one,
// and not one the failover meets between its commit and its delete.
func TestServiceDebitFlushAcrossDatabaseFailover(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)
		clock := sidecartest.NewFakeClock(now)
		networkId := server.NewId()
		balanceId := testingShardBalance(ctx, networkId, 6, 10000, now)
		lease := testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterTls, 300)
		testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterEvs, 100)
		leaseToken := "svc/" + lease.String()
		testingReserveToken(ctx, balanceId, leaseToken, 300)

		// the failover while the debit's transaction is open
		cutCount := 0
		_, _, err := testingFlushBalance(t, ctx, balanceId, clock, &serviceDebitFlushHooks{beforeCommit: func(server.Id) error {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `
					SELECT COUNT(*) FILTER (WHERE pg_terminate_backend(pid, 5000)) FROM pg_stat_activity
					WHERE datname = current_database() AND pid != pg_backend_pid() AND state = 'idle in transaction'
				`).Scan(&cutCount))
			}, server.OptNoRetry())
			return nil
		}})
		connect.AssertEqual(t, cutCount, 1)
		if !server.IsDependencyUnavailable(err) {
			t.Fatalf("a debit whose session ended before its commit answered %v", err)
		}
		rowCount, appliedCount := testingServiceDebitRowCounts(ctx, balanceId)
		connect.AssertEqual(t, rowCount, 2)
		connect.AssertEqual(t, appliedCount, 0)
		connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(10000))
		connect.AssertEqual(t, testingTokenHeld(ctx, balanceId, leaseToken), true)
		connect.AssertEqual(t, testingServiceUsage(ctx, networkId), map[string]int64{})

		// the next flush, over the idle sessions the failover ended
		testingEndIdleOwnerSessions(t, ctx, 3)
		result, err := FlushServiceDebits(ctx, 6, nil, clock)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Failed, 0)
		connect.AssertEqual(t, result.Applied, 2)
		connect.AssertEqual(t, result.Released, 2)
		connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(9600))
		connect.AssertEqual(t, testingTokenHeld(ctx, balanceId, leaseToken), false)

		// a failover between the commit and the delete of the rows it applied
		testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterEvs, 50)
		applied, released, err := testingFlushBalance(t, ctx, balanceId, clock, &serviceDebitFlushHooks{afterCommit: func(server.Id) error {
			testingEndIdleOwnerSessions(t, ctx, 1)
			return nil
		}})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, applied, 1)
		connect.AssertEqual(t, released, 1)

		// nothing is left to debit, and nothing was debited twice
		result, err = FlushServiceDebits(ctx, 6, nil, clock)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Applied, 0)
		rowCount, _ = testingServiceDebitRowCounts(ctx, balanceId)
		connect.AssertEqual(t, rowCount, 0)
		connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(9550))
		connect.AssertEqual(t, testingServiceUsage(ctx, networkId), map[string]int64{"2026-04-01 tls": 300, "2026-04-01 evs": 150})
	})
}

// A balance another transaction holds is skipped as busy, its rows kept, and the next pass applies
// them; the page goes on past it.
func TestServiceDebitFlushSkipsABusyBalance(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)
		clock := sidecartest.NewFakeClock(now)
		networkId := server.NewId()
		busyId := testingShardBalance(ctx, networkId, 5, 1000, now)
		freeId := testingShardBalance(ctx, networkId, 5, 1000, now)
		testingJournalServiceDebit(ctx, busyId, sidecar.QuotaMeterEvs, 100)
		testingJournalServiceDebit(ctx, freeId, sidecar.QuotaMeterEvs, 100)

		held := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM transfer_balance WHERE balance_id = $1 FOR UPDATE`, busyId))
				close(held)
				<-release
			})
		}()
		<-held
		result, err := FlushServiceDebits(ctx, 5, nil, clock)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Balances, 2)
		connect.AssertEqual(t, result.Busy, 1)
		connect.AssertEqual(t, testingBalanceByteCount(ctx, busyId), int64(1000))
		connect.AssertEqual(t, testingBalanceByteCount(ctx, freeId), int64(900))
		close(release)
		<-done

		result, err = FlushServiceDebits(ctx, 5, nil, clock)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Busy, 0)
		connect.AssertEqual(t, testingBalanceByteCount(ctx, busyId), int64(900))
	})
}

// A debit counts on the UTC day it applied: rows applied at 23:59:59 land on that day, rows applied a
// second later on the next, whatever day their batch came in.
func TestServiceDebitDayRowAcrossMidnight(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(time.Date(2026, time.April, 1, 23, 59, 59, 0, time.UTC))
		networkId := server.NewId()
		balanceId := testingShardBalance(ctx, networkId, 7, 100000, clock.Now())
		testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterEvs, 100)
		testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterTls, 7)
		connect.AssertEqual(t, testingSettleServiceDebits(ctx, clock), nil)
		testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterEvs, 30)
		clock.Advance(time.Second)
		connect.AssertEqual(t, testingSettleServiceDebits(ctx, clock), nil)
		testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterEvs, 5)
		connect.AssertEqual(t, testingSettleServiceDebits(ctx, clock), nil)
		connect.AssertEqual(t, testingServiceUsage(ctx, networkId), map[string]int64{
			"2026-04-01 evs": 100,
			"2026-04-01 tls": 7,
			"2026-04-02 evs": 35,
		})
		connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(100000-142))
	})
}

// No row of any payout table moves: a service debit pays no one (D-QUOTA-4), and the journal's applied
// rows touch no escrow.
func TestServiceDebitFlushPaysNoOne(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)
		census := func() (counts []int64) {
			server.Db(ctx, func(conn server.PgConn) {
				for _, table := range []string{"transfer_escrow", "transfer_escrow_sweep", "account_balance", "account_payment", "transfer_debit_journal"} {
					var count int64
					server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM `+table).Scan(&count))
					counts = append(counts, count)
				}
			})
			return
		}
		networkId := server.NewId()
		balance := testingBalance(1000, now.Add(-time.Hour), now.Add(time.Hour))
		testingSetQuotaBalances(ctx, now, networkId, []*sidecartest.QuotaBalance{balance})
		before := census()
		_, err := ApplyUsageBatch(ctx, testingEvsBatch(networkId, 400, 0), nil, now)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testingSettleServiceDebits(ctx, sidecartest.NewFakeClock(now)), nil)
		connect.AssertEqual(t, census(), before)
		connect.AssertEqual(t, testingBalanceByteCount(ctx, server.Id(balance.BalanceId)), int64(600))
	})
}

// A page that reaches its deadline after a balance hands on its cursor with more to do and no error,
// and the next page starts after that balance.
func TestServiceDebitFlushPageDeadline(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)
		clock := sidecartest.NewFakeClock(now)
		settings := DefaultServiceDebitFlushSettings()
		settings.PageTimeout = 3 * time.Second
		defer Testing_SetServiceDebitFlushSettings(settings)()
		networkId := server.NewId()
		balanceIds := []server.Id{}
		for range 3 {
			balanceId := testingShardBalance(ctx, networkId, 9, 1000, now)
			testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterEvs, 10)
			balanceIds = append(balanceIds, balanceId)
		}
		waited := false
		result, err := flushServiceDebits(ctx, 9, nil, clock, &serviceDebitFlushHooks{
			afterBalance: func(pageCtx context.Context, balanceId server.Id) {
				if !waited {
					waited = true
					// the page's own deadline passes here
					<-pageCtx.Done()
				}
			},
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Balances, 1)
		connect.AssertEqual(t, result.More, true)
		connect.AssertEqual(t, result.LastBalanceId != nil, true)

		result, err = FlushServiceDebits(ctx, 9, result.LastBalanceId, clock)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Balances, 2)
		for _, balanceId := range balanceIds {
			connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(990))
		}
	})
}

// A balance gone while it holds rows is an invariant failure: the flush fails it and keeps the rows,
// never discarding the debt.
func TestServiceDebitFlushRefusesAMissingBalance(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC))
		var balanceId server.Id
		for {
			balanceId = server.NewId()
			if ServiceDebitShard(balanceId) == 11 {
				break
			}
		}
		testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterEvs, 10)
		result, err := FlushServiceDebits(ctx, 11, nil, clock)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Failed, 1)
		rowCount, appliedCount := testingServiceDebitRowCounts(ctx, balanceId)
		connect.AssertEqual(t, rowCount, 1)
		connect.AssertEqual(t, appliedCount, 0)
	})
}

// Twin LeaseTwin-ReleaseFirst: the flush releases a carved row's token only after the commit that debits it,
// by release-debited, which lowers the balance's floor to what the debit left in the same script. Held
// before its commit, the token still reserves its bytes and the floor is untouched; held between the commit
// and the release, the token still reserves them, so a reading from before the debit grants only what is
// free; once released, the floor stands at the debited balance, and that old reading is clamped by it.
func TestFlushReleasesAfterItsCommit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)
		clock := sidecartest.NewFakeClock(now)
		redis := NewQuotaRateServerRedis(10 * time.Second)
		networkId := server.NewId()
		balanceId := testingShardBalance(ctx, networkId, 4, 1000, now)
		leaseToken := QuotaLeaseToken(server.NewId(), 1)
		connect.AssertEqual(t, testingReserveLease(t, ctx, redis, balanceId, leaseToken, 1000, 300), ByteCount(300))
		usageId := testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterTls, 300)
		moved, _ := testingCarveLease(t, ctx, redis, balanceId, usageId, &LeaseCarvePart{Token: leaseToken, ByteCount: 300, ExpectByteCount: 300})
		connect.AssertEqual(t, moved, true)
		carvedToken := QuotaCarveToken(usageId)
		// the edge's first reading lowered the floor to 1000
		connect.AssertEqual(t, testingReadLeaseReservation(ctx, balanceId).floor, "1000")

		killed := errors.New("killed")
		_, _, err := testingFlushBalance(t, ctx, balanceId, clock, &serviceDebitFlushHooks{
			beforeCommit: func(server.Id) error {
				// inside the debit's transaction: nothing released, the floor as it was
				state := testingReadLeaseReservation(ctx, balanceId)
				if state.tokenAmounts[carvedToken] != "300" || state.floor != "1000" {
					t.Errorf("before the commit: %+v", state)
				}
				return killed
			},
		})
		connect.AssertEqual(t, errors.Is(err, killed), true)
		connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(1000))

		_, _, err = testingFlushBalance(t, ctx, balanceId, clock, &serviceDebitFlushHooks{
			afterCommit: func(server.Id) error {
				// debited and not yet released: the token still holds the bytes the debit took
				state := testingReadLeaseReservation(ctx, balanceId)
				if state.tokenAmounts[carvedToken] != "300" || state.floor != "1000" {
					t.Errorf("after the commit: %+v", state)
				}
				return killed
			},
		})
		connect.AssertEqual(t, errors.Is(err, killed), true)
		connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(700))
		// a reading from before the debit grants only what is free: 1000 less the 300 still reserved
		staleToken := QuotaLeaseToken(server.NewId(), 1)
		connect.AssertEqual(t, testingReserveLease(t, ctx, redis, balanceId, staleToken, 1000, 1000), ByteCount(700))
		connect.AssertEqual(t, ReleaseLease(ctx, redis, balanceId, staleToken, testingLeaseTokenTtl), nil)

		// the rerun finds the row applied and releases it with the balance its transaction read
		_, released, err := testingFlushBalance(t, ctx, balanceId, clock, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, released, 1)
		state := testingReadLeaseReservation(ctx, balanceId)
		if _, ok := state.tokenAmounts[carvedToken]; ok {
			t.Fatal("the carved token stayed after its release")
		}
		connect.AssertEqual(t, state.floor, "700")
		connect.AssertEqual(t, state.total, "0")
		// the same old reading, with nothing reserved, is clamped to the debited balance
		connect.AssertEqual(t, testingReserveLease(t, ctx, redis, balanceId, QuotaLeaseToken(server.NewId(), 1), 1000, 1000), ByteCount(700))
		connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(700))
	})
}

// release-debited carries the balance the debit left, read with RETURNING in the debit's statement: an
// overdrawn balance shows its floor as 0, and every token the page releases, a relayed contract's
// included, lowers it.
func TestServiceDebitFlushFloorIsTheDebitedBalance(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)
		clock := sidecartest.NewFakeClock(now)
		networkId := server.NewId()
		balanceId := testingShardBalance(ctx, networkId, 6, 500, now)
		relay := testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterRelay, 200)
		testingReserveToken(ctx, balanceId, relay.String(), 200)
		testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterEvs, 100)
		_, _, err := testingFlushBalance(t, ctx, balanceId, clock, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(200))
		connect.AssertEqual(t, testingReadLeaseReservation(ctx, balanceId).floor, "200")

		// past the balance: overdrawn, and the floor reads 0
		over := testingJournalServiceDebit(ctx, balanceId, sidecar.QuotaMeterRelay, 450)
		testingReserveToken(ctx, balanceId, over.String(), 200)
		_, _, err = testingFlushBalance(t, ctx, balanceId, clock, nil)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, testingBalanceByteCount(ctx, balanceId), int64(-250))
		state := testingReadLeaseReservation(ctx, balanceId)
		connect.AssertEqual(t, state.floor, "0")
		connect.AssertEqual(t, state.total, "0")
	})
}

// The oldest-age gauge reads a shard's oldest row by state: a batch row dates from its batch's applied time,
// and a relayed row from its contract id.
func TestServiceDebitOldestAge(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		networkId := server.NewId()
		balance := testingBalance(10000, now.Add(-time.Hour), now.Add(time.Hour))
		testingSetQuotaBalances(ctx, now, networkId, []*sidecartest.QuotaBalance{balance})
		batch := testingEvsBatch(networkId, 100, 0)
		_, err := ApplyUsageBatch(ctx, batch, nil, now.Add(-90*time.Second))
		connect.AssertEqual(t, err, nil)
		shard := ServiceDebitShard(server.Id(balance.BalanceId))
		sampleServiceDebitOldestAge(ctx, shard, now)
		age := testutil.ToFloat64(serviceDebitOldestAge.WithLabelValues(strconv.Itoa(shard), "pending"))
		if age < 85 || 600 < age {
			t.Fatalf("the pending age reads %f", age)
		}
		connect.AssertEqual(t, testutil.ToFloat64(serviceDebitOldestAge.WithLabelValues(strconv.Itoa(shard), "redis_release")) < 85, true)
	})
}
