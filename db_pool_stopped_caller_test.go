// A caller that has stopped opens no pool: one opened after the process's last
// use of the database, or after a test environment closed its own, is a pool
// that nobody closes.
package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Every way to a session, asked for by a caller that was canceled or ran out of
// time while no pool is open, answers as an open pool answers it, runs nothing
// and leaves no pool open.
func TestDbStoppedCallerOpensNoPool(t *testing.T) {
	pushTestEnvGuardPgResources(t)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, expiredCancel := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer expiredCancel()

	for _, stopped := range []context.Context{canceled, expired} {
		pool := &safePgPool{ctx: context.Background(), vaultResourceName: DefaultPgVaultResourceName, configResourceName: DefaultPgConfigResourceName}
		defer pool.reset()
		callbackCount := 0
		asks := map[string]func() any{
			"db": func() any {
				return captureDbErrorPanic(func() { dbWithPool(stopped, pool, func(PgConn) { callbackCount += 1 }) })
			},
			"db without a retry": func() any {
				return captureDbErrorPanic(func() { dbWithPool(stopped, pool, func(PgConn) { callbackCount += 1 }, OptNoRetry()) })
			},
			"tx": func() any {
				return captureDbErrorPanic(func() { txWithPool(stopped, pool, func(PgTx) { callbackCount += 1 }) })
			},
			"a reserved session": func() any {
				conn, err := acquirePgPoolConn(stopped, pool)
				if conn != nil {
					conn.Release()
				}
				return err
			},
		}
		for name, ask := range asks {
			err, _ := ask().(error)
			if !errors.Is(err, stopped.Err()) {
				t.Errorf("%s of a caller stopped by %v answered %v", name, stopped.Err(), err)
			}
			if callbackCount != 0 {
				t.Errorf("%s ran the work of a caller that had stopped", name)
			}
			if pool.pool != nil {
				t.Errorf("%s of a caller that had stopped opened a pool", name)
				pool.reset()
			}
		}
	}
}

// A caller that goes on opens the pool, and one that has stopped is then
// answered by that pool.
func TestDbStoppedCallerFindsTheOpenPool(t *testing.T) {
	pushTestEnvGuardPgResources(t)
	pool := &safePgPool{ctx: context.Background(), vaultResourceName: DefaultPgVaultResourceName, configResourceName: DefaultPgConfigResourceName}
	defer pool.reset()
	opened, err := pool.openFor(t.Context())
	if err != nil || opened == nil {
		t.Fatalf("a caller that goes on opened %v: %v", opened, err)
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	held, err := pool.openFor(stopped)
	if err != nil || held != opened {
		t.Fatalf("a stopped caller got another pool than the open one: %v", err)
	}
	if recovered, _ := captureDbErrorPanic(func() { dbWithPool(stopped, pool, func(PgConn) {}) }).(error); !errors.Is(recovered, DbContextDoneError) {
		t.Fatalf("the open pool answered a stopped caller %v", recovered)
	}
	if canceledCount := opened.Stat().CanceledAcquireCount(); canceledCount != 1 {
		t.Fatalf("the open pool counted %d stopped callers, not 1", canceledCount)
	}
}

// The log names who asked for a pool that opens, past this package's own way to it.
func TestPgPoolOpenerNamesTheCallerOutsideThePackage(t *testing.T) {
	if opener := pgPoolOpener(); !strings.HasPrefix(opener, "testing.tRunner:") {
		t.Fatalf("a pool this package's test opens is said to be opened by %q", opener)
	}
	done := make(chan string)
	go func() { done <- pgPoolOpener() }()
	if opener := <-done; !strings.HasPrefix(opener, "github.com/urnetwork/server.TestPgPoolOpenerNamesTheCallerOutsideThePackage.") {
		t.Fatalf("a pool a goroutine of this package opens is said to be opened by %q", opener)
	}
}
