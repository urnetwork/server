// Real pool and protocol boundaries preserve stopped-operation causes without
// replaying the original callback, statement or transaction.
package server

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// An already stopped real pgx acquire retains cancellation versus deadline;
// neither outcome is permission to enter a callback.
func TestDbStoppedAcquireRetainsContextCause(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		func() {
			_, pool := newPgPoolWireFixture(t, nil, func(context.Context, pgxpool.ShouldPingParams) bool { return false })
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			want := context.Canceled
			if deadline {
				ctx, cancel = context.WithDeadline(t.Context(), time.Unix(1, 0))
				defer cancel()
				want = context.DeadlineExceeded
			}
			calls := 0
			recovered := captureDbErrorPanic(func() {
				dbWithPool(ctx, pool, func(PgConn) { calls++ })
			})
			err, _ := recovered.(error)
			if !errors.Is(err, DbContextDoneError) || !errors.Is(err, want) || calls != 0 {
				t.Fatalf("stopped acquire lost its cause or ran work: deadline=%t err=%v calls=%d", deadline, err, calls)
			}
		}()
	}
}

// Force the transient, connection retry and canceled socket-timeout paths only
// after the actual pool acquired a connection. Every original error survives.
func TestDbStoppedCallbackRetainsPhysicalCause(t *testing.T) {
	for _, original := range []error{
		&pgconn.PgError{Code: "40001", Message: "synthetic serialization failure"},
		&pgconn.PgError{Code: "08006", Message: "synthetic connection failure"},
		&net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded},
	} {
		func() {
			_, pool := newPgPoolWireFixture(t, nil, func(context.Context, pgxpool.ShouldPingParams) bool { return false })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			recovered := captureDbErrorPanic(func() {
				dbWithPool(ctx, pool, func(PgConn) {
					calls++
					cancel()
					panic(original)
				})
			})
			err, _ := recovered.(error)
			if !errors.Is(err, DbContextDoneError) || !errors.Is(err, context.Canceled) || !errors.Is(err, original) || calls != 1 {
				t.Fatal("stopped callback lost its physical cause or replayed work", original, err, calls)
			}
		}()
	}
}

// Both a rolled-back body and a rejected real commit reply reach their own
// cancellation boundary. The physical database verdict must remain visible.
func TestTxStoppedRetryRetainsDatabaseCause(t *testing.T) {
	for _, commit := range []bool{false, true} {
		func() {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, pool := newPgPoolWireFixture(t, nil, func(context.Context, pgxpool.ShouldPingParams) bool { return false }, func(fixture *pgPoolWireFixture, _ *pgxpool.Config) {
				fixture.queryError = func(_ int, query string) *pgproto3.ErrorResponse {
					if commit && query == "commit" {
						cancel()
						return &pgproto3.ErrorResponse{Severity: "ERROR", Code: "40001", Message: "synthetic commit refusal"}
					}
					return nil
				}
			})
			calls := 0
			original := &pgconn.PgError{Code: "40001", Message: "synthetic body refusal"}
			recovered := captureDbErrorPanic(func() {
				txWithPool(ctx, pool, func(PgTx) {
					calls++
					if !commit {
						cancel()
						panic(original)
					}
				})
			})
			err, _ := recovered.(error)
			var database *pgconn.PgError
			if !errors.Is(err, DbContextDoneError) || !errors.Is(err, context.Canceled) || !errors.As(err, &database) || database.Code != "40001" || calls != 1 {
				t.Fatalf("stopped transaction lost verdict or replayed work: commit=%t err=%v calls=%d", commit, err, calls)
			}
			if (!commit && !errors.Is(err, original)) || (commit && database.Message != "synthetic commit refusal") {
				t.Fatal("stopped transaction changed its original database cause", commit, err)
			}
		}()
	}
}

// A caller that left while its rolled-back work waited to run again is no unexpected error. One whose time ran out is, and
// so is a commit that the database refused, and any refusal that no rerun answers.
func TestDbStoppedRerunIsExpectedRecovery(t *testing.T) {
	for name, test := range map[string]struct {
		code    string
		commit  bool
		expired bool
		want    bool
	}{
		"another caller stored the row first": {code: "23505", want: true},
		"serialization":                       {code: "40001", want: true},
		"its time ran out":                    {code: "40001", expired: true},
		"a refused commit":                    {code: "40001", commit: true},
		"no rerun answers it":                 {code: "23502"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stop := cancel
			if test.expired {
				expiring, end := context.WithTimeout(t.Context(), 50*time.Millisecond)
				defer end()
				ctx, stop = expiring, func() { <-expiring.Done() }
			}
			_, pool := newPgPoolWireFixture(t, nil, func(context.Context, pgxpool.ShouldPingParams) bool { return false }, func(fixture *pgPoolWireFixture, _ *pgxpool.Config) {
				fixture.queryError = func(_ int, query string) *pgproto3.ErrorResponse {
					if test.commit && query == "commit" {
						stop()
						return &pgproto3.ErrorResponse{Severity: "ERROR", Code: test.code, Message: "synthetic commit refusal"}
					}
					return nil
				}
			})
			calls := 0
			recovered := captureDbErrorPanic(func() {
				txWithPool(ctx, pool, func(PgTx) {
					calls++
					if !test.commit {
						stop()
						panic(&pgconn.PgError{Code: test.code, Message: "synthetic body refusal"})
					}
				})
			})
			var database *pgconn.PgError
			err, _ := recovered.(error)
			if !errors.As(err, &database) || database.Code != test.code || calls != 1 {
				t.Fatalf("the stop lost the database's refusal, or ran the work again: %v after %d calls", err, calls)
			}
			if got := IsDoneError(recovered); got != test.want {
				t.Fatalf("an expected stop: %t, want %t: %v", got, test.want, err)
			}
		})
	}
}

// A stopped real Redis PING never admits the callback and retains the exact
// context cause instead of returning only the shared historical done marker.
func TestRedisStoppedPingRetainsContextCause(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		func() {
			peer := newDeadlineRedisPeer(t, "")
			client := redis.NewClient(deadlineTestRedisOptions(peer))
			defer client.Close()
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			want := context.Canceled
			if deadline {
				ctx, cancel = context.WithDeadline(t.Context(), time.Unix(1, 0))
				defer cancel()
				want = context.DeadlineExceeded
			}
			calls := 0
			recovered := captureDbErrorPanic(func() {
				redisWithClient(ctx, &safeRedisClient{client: client}, func(RedisClient) { calls++ })
			})
			err, _ := recovered.(error)
			if !errors.Is(err, DbContextDoneError) || !errors.Is(err, want) || calls != 0 {
				t.Fatalf("stopped Redis admission lost cause or ran work: deadline=%t err=%v calls=%d", deadline, err, calls)
			}
		}()
	}
}

// The original physical failure is retained when the caller stops inside an
// admitted callback, and stopping at that boundary never replays it. No pool
// admits the callback with a preflight PING, since its command reports any
// connection error through the retry boundary; the non-retrying and deadline
// pools sent one until 2026-11-15.
func TestRedisStoppedCallbackRetainsPhysicalCause(t *testing.T) {
	for _, noCommandRetry := range []bool{false, true} {
		func() {
			peer := newDeadlineRedisPeer(t, "")
			client := redis.NewClient(deadlineTestRedisOptions(peer))
			defer client.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			original := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
			calls := 0
			recovered := captureDbErrorPanic(func() {
				redisWithClient(ctx, &safeRedisClient{client: client, disableCommandRetry: noCommandRetry}, func(RedisClient) {
					calls++
					cancel()
					panic(original)
				})
			})
			err, _ := recovered.(error)
			if !errors.Is(err, DbContextDoneError) || !errors.Is(err, context.Canceled) || !errors.Is(err, original) || calls != 1 {
				t.Fatal("stopped Redis callback lost physical cause or replayed work", noCommandRetry, err, calls)
			}
			if pings := peer.count("ping"); pings != 0 {
				t.Fatal("Redis callback admission sent a preflight PING", noCommandRetry, pings)
			}
		}()
	}
}
