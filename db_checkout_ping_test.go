package server

// The checkout ping of an idle pooled connection, on the real pgx/Puddle pool
// and the in-memory protocol peer of db_pool_hot_acquire_test.go, in a Go fake
// clock bubble. Each held ping is an explicit barrier, not wall time.
//
// Before the fix, the ping ran on its caller's context. A caller that stopped
// while the transaction pooler held the ping (every borrower waits there when
// the pooler's servers are all busy) broke the healthy connection mid-query.
// The pool then dialed and validated a replacement, and a pooler that had
// already given the ping a server closed that server as well. The checkout
// also pinged every connection idle for more than a second.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A caller that stops while the pooler holds its checkout ping returns at once
// with its own stop. The ping finishes on its own, and the same physical
// connection goes back to the pool: no dial, no second validation.
func TestPgCheckoutPingSurvivesCallerStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pingHeld, pingReply := make(chan struct{}), make(chan struct{})
		var replyOnce sync.Once
		reply := func() { replyOnce.Do(func() { close(pingReply) }) }
		pings := 0
		fixture, pool := newPgPoolWireFixture(t, func(_ int, query string) bool {
			if query == "-- ping" {
				pings++
				if pings == 2 {
					close(pingHeld)
					<-pingReply
				}
			}
			return true
		}, nil, pgFreshnessFixtureConfig)
		t.Cleanup(reply)
		conn, err := pool.open().Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		first := conn.Conn().PgConn()
		conn.Release()
		synctest.Sleep(PgIdlePingThreshold + time.Nanosecond)

		caller, stop := context.WithCancel(t.Context())
		defer stop()
		result := make(chan error, 1)
		go func() {
			conn, err := pool.open().Acquire(caller)
			if conn != nil {
				conn.Release()
			}
			result <- err
		}()
		<-pingHeld
		stop()
		// The pooler still holds the ping's reply.
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatal("the stopped caller did not return with its own stop", err)
		}
		if first.IsClosed() {
			t.Fatal("the caller's stop broke the healthy connection in the middle of its ping")
		}
		reply()
		synctest.Wait()
		if stat := pool.open().Stat(); stat.TotalConns() != 1 || stat.IdleConns() != 1 || stat.AcquiredConns() != 0 {
			t.Fatal("the finished ping did not return the connection to the pool", stat.TotalConns(), stat.IdleConns(), stat.AcquiredConns())
		}
		conn, err = pool.open().Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		same := conn.Conn().PgConn() == first
		conn.Release()
		synctest.Wait()
		if !same || first.IsClosed() || fixture.dialCount != 1 || fixture.pingCount != 2 {
			t.Fatal("the healthy connection was replaced after its caller stopped", same, first.IsClosed(), fixture.dialCount, fixture.pingCount)
		}
	})
}

// A detached ping that fails after its caller stopped still destroys the
// connection, and the next borrower gets a freshly dialed and validated one.
func TestPgCheckoutPingFailureAfterCallerStopDestroys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pingHeld, pingReply := make(chan struct{}), make(chan struct{})
		var replyOnce sync.Once
		reply := func() { replyOnce.Do(func() { close(pingReply) }) }
		pings := 0
		fixture, pool := newPgPoolWireFixture(t, func(index int, query string) bool {
			if index == 1 && query == "-- ping" {
				pings++
				if pings == 2 {
					close(pingHeld)
					<-pingReply
					// the pooler drops the connection instead of answering
					return false
				}
			}
			return true
		}, nil, pgFreshnessFixtureConfig)
		t.Cleanup(reply)
		conn, err := pool.open().Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		first := conn.Conn().PgConn()
		conn.Release()
		synctest.Sleep(PgIdlePingThreshold + time.Nanosecond)

		caller, stop := context.WithCancel(t.Context())
		defer stop()
		result := make(chan error, 1)
		go func() {
			conn, err := pool.open().Acquire(caller)
			if conn != nil {
				conn.Release()
			}
			result <- err
		}()
		<-pingHeld
		stop()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatal("the stopped caller did not return with its own stop", err)
		}
		reply()
		synctest.Wait()
		if !first.IsClosed() {
			t.Fatal("the failed detached ping left its connection open")
		}
		select {
		case <-first.CleanupDone():
		default:
			t.Fatal("the failed connection's cleanup did not finish")
		}
		conn, err = pool.open().Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		replaced := conn.Conn().PgConn() != first
		conn.Release()
		synctest.Wait()
		if !replaced || fixture.dialCount != 2 || fixture.pingCount != 3 {
			t.Fatal("the failed connection was not replaced by a validated one", replaced, fixture.dialCount, fixture.pingCount)
		}
	})
}

// A caller already stopped when its checkout decides to ping sends no ping, and
// the healthy connection stays in the pool. Before the fix the ping was refused
// before writing anything, and the pool destroyed the connection anyway.
func TestPgCheckoutStoppedBeforePingKeepsConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		caller, stop := context.WithCancel(t.Context())
		defer stop()
		var stopAtCheck atomic.Bool
		fixture, pool := newPgPoolWireFixture(t, nil, func(context.Context, pgxpool.ShouldPingParams) bool {
			if !stopAtCheck.Load() {
				return false
			}
			// the caller stops between its checkout and the ping
			stop()
			return true
		}, pgFreshnessFixtureConfig)
		conn, err := pool.open().Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		first := conn.Conn().PgConn()
		conn.Release()

		stopAtCheck.Store(true)
		conn, err = pool.open().Acquire(caller)
		if conn != nil {
			conn.Release()
		}
		stopAtCheck.Store(false)
		if !errors.Is(err, context.Canceled) {
			t.Fatal("the stopped caller did not return with its own stop", err)
		}
		synctest.Wait()
		if first.IsClosed() || fixture.pingCount != 1 {
			t.Fatal("a caller stopped before its ping cost the healthy connection", first.IsClosed(), fixture.pingCount)
		}
		conn, err = pool.open().Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		same := conn.Conn().PgConn() == first
		conn.Release()
		synctest.Wait()
		if !same || fixture.dialCount != 1 {
			t.Fatal("the healthy connection was replaced", same, fixture.dialCount)
		}
	})
}

// A checkout pings only a connection idle for longer than PgIdlePingThreshold.
// pgx's default, which this pool used, pinged one idle for more than a second.
func TestPgCheckoutPingsOnlyPastIdleThreshold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, pool := newPgPoolWireFixture(t, nil, nil, pgFreshnessFixtureConfig)
		checkout := func() {
			conn, err := pool.open().Acquire(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			conn.Release()
			synctest.Wait()
		}
		checkout()
		for _, idle := range []time.Duration{2 * time.Second, PgIdlePingThreshold} {
			synctest.Sleep(idle)
			checkout()
			if fixture.pingCount != 1 {
				t.Fatal("a checkout pinged a connection idle within the threshold", idle, fixture.pingCount)
			}
		}
		synctest.Sleep(PgIdlePingThreshold + time.Nanosecond)
		checkout()
		if fixture.pingCount != 2 || fixture.dialCount != 1 {
			t.Fatal("a connection idle past the threshold was not pinged once", fixture.pingCount, fixture.dialCount)
		}
	})
}
