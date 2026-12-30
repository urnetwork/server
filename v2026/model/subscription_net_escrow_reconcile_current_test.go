// The scheduled reconciliation checks current balances only. These controls
// keep its work independent of the balances that ended, and the counters of
// balances that end or become current again exact where a reader uses them.
package model

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

// Counts the statements that read balances.
type netEscrowBalanceStatements struct {
	stateLock sync.Mutex
	count     int
}

func (self *netEscrowBalanceStatements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "FROM transfer_balance") {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.count += 1
	}
	return ctx
}

func (self *netEscrowBalanceStatements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// The number of statements body issues that read balances.
func countNetEscrowBalanceStatements(t testing.TB, ctx context.Context, body func()) int {
	t.Helper()
	statements := &netEscrowBalanceStatements{}
	scope, err := server.NewTestPgQueryScope(ctx, statements)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if err := scope.Close(); err != nil {
				t.Error(err)
			}
		}()
		body()
	}()
	statements.stateLock.Lock()
	defer statements.stateLock.Unlock()
	return statements.count
}

func setNetEscrowTestBalanceEnd(ctx context.Context, balanceId server.Id, endTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET end_time = $2 WHERE balance_id = $1`, balanceId, endTime))
	})
}

func setNetEscrowTestCounter(ctx context.Context, balanceId server.Id, byteCount ByteCount) {
	server.Redis(ctx, func(r server.RedisClient) {
		server.Raise(r.Set(ctx, netEscrowKey(balanceId), int64(byteCount), time.Hour).Err())
	})
}

// The root cause: a pass that reads all balances that ever ended takes longer
// with each of them. A scheduled pass reads the same pages with 25,000 ended
// balances as with none, while the operator's check still reads them.
func TestNetEscrowScheduledPassDoesNotGrowWithEndedBalances(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		createNetEscrowOrderingTestContract(ctx, f, 17)
		scheduled := func() int {
			Testing_DeleteNetEscrow(ctx, f.balanceId)
			return countNetEscrowBalanceStatements(t, ctx, func() {
				drift, count := ReconcileCachedNetEscrow(ctx)
				if count != 1 || drift[f.sourceNetworkId] != -17 || Testing_NetEscrowByteCount(ctx, f.balanceId) != 17 {
					t.Fatalf("the pass checked %d balances with drift %v, want the current one repaired", count, drift)
				}
			})
		}
		operator := func() int {
			return countNetEscrowBalanceStatements(t, ctx, func() { ReconcileNetEscrow(ctx, false) })
		}
		scheduledBefore, operatorBefore := scheduled(), operator()

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO transfer_balance
					(balance_id, network_id, start_time, end_time, start_balance_byte_count, balance_byte_count, net_revenue_nano_cents)
				SELECT md5('ended-balance-' || n)::uuid, $1,
					$2::timestamp - make_interval(days => 31 + n % 270),
					$2::timestamp - make_interval(days => n % 270, hours => 1),
					1000, 1000, 0
				FROM generate_series(1, 25000) n
			`, f.sourceNetworkId, server.NowUtc()))
		})
		if after := scheduled(); after != scheduledBefore {
			t.Fatalf("a scheduled pass reads balances with %d statements, %d before the balances ended", after, scheduledBefore)
		}
		if after := operator(); after <= operatorBefore {
			t.Fatalf("the operator's check reads balances with %d statements, %d before the balances ended", after, operatorBefore)
		}
	})
}

// A refund or a clawback that is reversed puts a balance's end back. The counter
// it kept while it was ended is not a reservation any reader may rely on: the
// next pass publishes the exact one, and an admission it would have refused
// goes through.
func TestNetEscrowScheduledPassRepairsABalanceWhoseEndIsPutBack(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		// a reservation whose mirror post was lost
		createNetEscrowOrderingTestContract(ctx, f, 40)
		for _, wrong := range []ByteCount{0, 999} {
			setNetEscrowTestBalanceEnd(ctx, f.balanceId, server.NowUtc().Add(-time.Hour))
			setNetEscrowTestCounter(ctx, f.balanceId, wrong)
			if drift, count := ReconcileCachedNetEscrow(ctx); count != 0 || len(drift) != 0 {
				t.Fatalf("a pass checked %d ended balances with drift %v", count, drift)
			}
			if byteCount := GetActiveTransferBalanceByteCount(ctx, f.sourceNetworkId); byteCount != 0 {
				t.Fatalf("an ended balance shows %d available bytes", byteCount)
			}

			setNetEscrowTestBalanceEnd(ctx, f.balanceId, server.NowUtc().Add(time.Hour))
			drift, count := ReconcileCachedNetEscrow(ctx)
			if count != 1 || drift[f.sourceNetworkId] != wrong-40 || Testing_NetEscrowByteCount(ctx, f.balanceId) != 40 {
				t.Fatalf("counter %d: the next pass checked %d balances with drift %v and left %d reserved, want 40",
					wrong, count, drift, Testing_NetEscrowByteCount(ctx, f.balanceId))
			}
			if byteCount := GetActiveTransferBalanceByteCount(ctx, f.sourceNetworkId); byteCount != 960 {
				t.Fatalf("counter %d: the balance shows %d available bytes after the pass, want 960", wrong, byteCount)
			}
		}
		createRedisAdmissionTest(ctx, f, 900)
	})
}

// A balance that ends between two passes with a contract still open, whose
// counter was lost or is too high: no pass checks it any more, and the
// contract's settlement still publishes the exact reservation, never a negative
// one, and leaves the balance's bytes alone. Its counter's expiry follows its
// end.
func TestNetEscrowBalanceThatEndsBetweenTwoPassesSettles(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		for _, wrong := range []ByteCount{0, 999} {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			f := newNetEscrowOrderingTestFixture(t, ctx)
			contract, _ := createNetEscrowOrderingTestContract(ctx, f, 40)
			if _, count := ReconcileCachedNetEscrow(ctx); count != 1 || Testing_NetEscrowByteCount(ctx, f.balanceId) != 40 {
				t.Fatalf("the pass before the end checked %d balances and left %d reserved", count, Testing_NetEscrowByteCount(ctx, f.balanceId))
			}
			server.Redis(ctx, func(r server.RedisClient) {
				ttl, err := r.TTL(ctx, netEscrowKey(f.balanceId)).Result()
				server.Raise(err)
				if ttl <= 0 || netEscrowEndTimeSlack+2*time.Hour < ttl {
					t.Fatalf("the counter expires in %s, not after the balance's end", ttl)
				}
			})

			setNetEscrowTestBalanceEnd(ctx, f.balanceId, server.NowUtc().Add(-time.Minute))
			setNetEscrowTestCounter(ctx, f.balanceId, wrong)
			if _, count := ReconcileCachedNetEscrow(ctx); count != 0 {
				t.Fatalf("the pass after the end checked %d balances", count)
			}

			server.RunPosts(ctx, settleNetEscrowOrderingTestContract(ctx, contract.ContractId)...)
			server.Redis(ctx, func(r server.RedisClient) {
				if reserved, err := r.Get(ctx, netEscrowKey(f.balanceId)).Result(); err != redis.Nil {
					t.Fatalf("counter %d: the settlement left %q reserved (%v), want no counter", wrong, reserved, err)
				}
			})
			server.Db(ctx, func(conn server.PgConn) {
				var byteCount ByteCount
				server.Raise(conn.QueryRow(ctx, `SELECT balance_byte_count FROM transfer_balance WHERE balance_id = $1`, f.balanceId).Scan(&byteCount))
				if byteCount != 1000 {
					t.Fatalf("counter %d: the ended balance holds %d bytes, want 1000", wrong, byteCount)
				}
			})
			// the next round's fixture is the only current balance
		}
	})
}
