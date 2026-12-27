package server

// A reserved session's checkout after the server ended the pool's idle
// sessions, as a restart or a failover does, on the real pgx/Puddle pool and
// the in-memory protocol peer of db_pool_hot_acquire_test.go, in a Go fake
// clock bubble.
//
// Before the fix, the caller was handed the ended session's own error (57P01)
// in place of a session, once for each one the pool still held: a debit
// flush counted a failed balance, though nothing was wrong with the database
// it asked.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
)

// What a backend says as an administrator, a restart or a failover ends it.
func sessionCheckoutShutdown() *pgproto3.ErrorResponse {
	return &pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: pgerrcode.AdminShutdown, Message: "terminating connection due to administrator command"}
}

// Every idle session was ended within the idle threshold, with the server's
// word or with the socket alone: the caller gets a fresh session, and the
// ended ones leave the pool.
func TestPgSessionCheckoutReplacesEndedSessions(t *testing.T) {
	for _, says := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			const sessionCount = 3
			var ended atomic.Bool
			gone := func(connectionIndex int) bool {
				return ended.Load() && connectionIndex <= sessionCount
			}
			fixture, pool := newPgPoolWireFixture(t, func(connectionIndex int, _ string) bool {
				return says || !gone(connectionIndex)
			}, nil, pgFreshnessFixtureConfig, func(fixture *pgPoolWireFixture, config *pgxpool.Config) {
				config.MaxConns = sessionCount
				fixture.queryError = func(connectionIndex int, _ string) *pgproto3.ErrorResponse {
					if gone(connectionIndex) {
						return sessionCheckoutShutdown()
					}
					return nil
				}
			})
			conns := []PgConn{}
			for range sessionCount {
				conn, err := acquirePgPoolConn(t.Context(), pool)
				if err != nil {
					t.Fatal(err)
				}
				conns = append(conns, conn)
			}
			for _, conn := range conns {
				conn.Release()
			}
			synctest.Sleep(PgIdlePingThreshold / 2)
			ended.Store(true)

			conn, err := acquirePgPoolConn(t.Context(), pool)
			if err != nil {
				t.Fatalf("an ended session was handed to the caller as its own failure (the server said so: %t): %v", says, err)
			}
			if pid := conn.Conn().PgConn().PID(); pid != sessionCount+1 {
				t.Fatalf("the caller holds session %d, not the fresh one", pid)
			}
			RaisePgResult(conn.Exec(t.Context(), "SELECT 1"))
			conn.Release()
			synctest.Wait()
			if stat := pool.open().Stat(); fixture.dialCount != sessionCount+1 || stat.TotalConns() != 1 || stat.IdleConns() != 1 {
				t.Fatalf("%d dials, %d sessions, %d idle after the checkout", fixture.dialCount, stat.TotalConns(), stat.IdleConns())
			}
		})
	}
}

// A server that ends every session it opens is asked once more than the pool
// holds sessions, and its own error is the answer.
func TestPgSessionCheckoutOfAServerThatEndsEverySessionEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pings := map[int]int{}
		fixture, pool := newPgPoolWireFixture(t, nil, nil, pgFreshnessFixtureConfig, func(fixture *pgPoolWireFixture, config *pgxpool.Config) {
			config.MaxConns = 2
			fixture.queryError = func(connectionIndex int, query string) *pgproto3.ErrorResponse {
				// one session at a time is asked: the new connection's own validation passes, the checkout's does not
				pings[connectionIndex] += 1
				if query == "-- ping" && 1 < pings[connectionIndex] {
					return sessionCheckoutShutdown()
				}
				return nil
			}
		})
		conn, err := acquirePgPoolConn(t.Context(), pool)
		var pgErr *pgconn.PgError
		if conn != nil || !errors.As(err, &pgErr) || pgErr.Code != pgerrcode.AdminShutdown {
			t.Fatalf("the checkout answered %v, not the server's own error", err)
		}
		if fixture.dialCount != 3 {
			t.Fatalf("a pool of 2 sessions dialed %d for one checkout", fixture.dialCount)
		}
	})
}

// A ping the server leaves unanswered costs the caller PgPingTimeout once, and
// a caller that stops waits for no other session.
func TestPgSessionCheckoutAnswersAStalledPingOnce(t *testing.T) {
	for _, stops := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			pingHeld := make(chan struct{})
			pingCount := 0
			fixture, pool := newPgPoolWireFixture(t, func(_ int, query string) bool {
				if query == "-- ping" {
					pingCount += 1
					if pingCount == 2 {
						close(pingHeld)
						<-release
					}
				}
				return true
			}, nil, pgFreshnessFixtureConfig, func(_ *pgPoolWireFixture, config *pgxpool.Config) {
				config.MaxConns = 2
			})
			t.Cleanup(func() { close(release) })
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			if stops {
				go func() {
					<-pingHeld
					stop()
				}()
			}
			start := time.Now()
			conn, err := acquirePgPoolConn(ctx, pool)
			if conn != nil || err == nil {
				t.Fatalf("a checkout whose ping has no answer returned a session, %v", err)
			}
			if fixture.dialCount != 1 {
				t.Fatalf("the checkout dialed %d sessions behind a stalled ping", fixture.dialCount)
			}
			// the ping's own bound, then the disposal of the session it broke
			if elapsed := time.Since(start); PgPingTimeout+PgCloseTimeout < elapsed {
				t.Fatalf("the checkout took %s", elapsed)
			}
		})
	}
}
