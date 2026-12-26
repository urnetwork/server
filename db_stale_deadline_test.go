package server

// A deadline that belongs to one query's caller must not reach the next query
// on the same pooled connection (third_party/pgx/URNETWORK.md, "The background
// reader at a deadline"). FS-145 on T3 met it on a loaded host: api answered an
// enclave's POST /network/auth-keys with a 500 whose cause was "*pgconn.errTimeout=
// timeout: read tcp ...: i/o timeout", though that request had no deadline.

import (
	"context"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A client socket whose next write, once armed, returns only after a delay, as
// when the host runs the writing goroutine late. The peer has the bytes at once.
type pgLateWriteConn struct {
	net.Conn
	late  atomic.Bool
	delay time.Duration
	// how many reads a deadline ended
	endedReadCount atomic.Int32
}

// Reads, and counts the reads a deadline ended.
func (self *pgLateWriteConn) Read(p []byte) (int, error) {
	n, err := self.Conn.Read(p)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		self.endedReadCount.Add(1)
	}
	return n, err
}

// Writes, and returns late if armed.
func (self *pgLateWriteConn) Write(p []byte) (int, error) {
	n, err := self.Conn.Write(p)
	if self.late.CompareAndSwap(true, false) {
		synctest.Sleep(self.delay)
	}
	return n, err
}

// A caller stops while it goes through rows that have all arrived, after a
// write that returned late enough for pgx's background reader to start. It gets
// its rows and its connection goes back to the pool. The next caller, who never
// stops, gets its own rows on that connection.
func TestPgStoppedCallersDeadlineStaysOffTheNextQuery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var client *pgLateWriteConn
		fixture, pool := newPgPoolWireFixture(t, nil,
			func(context.Context, pgxpool.ShouldPingParams) bool { return false },
			pgFreshnessFixtureConfig,
			func(fixture *pgPoolWireFixture, config *pgxpool.Config) {
				fixture.queryRows = func(_ int, query string) ([]pgproto3.FieldDescription, [][][]byte) {
					return []pgproto3.FieldDescription{{Name: []byte("name"), DataTypeOID: 25, DataTypeSize: -1}},
						[][][]byte{{[]byte(query + " 1")}, {[]byte(query + " 2")}}
				}
				dial := config.ConnConfig.DialFunc
				config.ConnConfig.DialFunc = func(ctx context.Context, network string, address string) (net.Conn, error) {
					conn, err := dial(ctx, network, address)
					if err != nil {
						return nil, err
					}
					// past the 15 ms after which pgx starts its background reader
					client = &pgLateWriteConn{Conn: conn, delay: 20 * time.Millisecond}
					return client, nil
				}
			})
		// the rows of one query, in the extended protocol, as production asks: at the start of a simple query's
		// reply pgconn drops a timeout and reads again. `atFirst` runs at the first row
		read := func(ctx context.Context, conn PgConn, query string, atFirst func()) (names []string) {
			result, err := conn.Query(ctx, query, pgx.QueryExecModeExec)
			WithPgResult(result, err, func() {
				for result.Next() {
					var name string
					Raise(result.Scan(&name))
					names = append(names, name)
					if len(names) == 1 {
						atFirst()
					}
				}
			})
			return
		}

		caller, stop := context.WithCancel(t.Context())
		defer stop()
		var stopped, next []string
		dbWithPool(caller, pool, func(conn PgConn) {
			client.late.Store(true)
			stopped = read(caller, conn, "stopped", func() {
				stop()
				synctest.Wait()
			})
		}, OptNoRetry())
		if count := client.endedReadCount.Load(); count != 1 {
			t.Fatalf("the stopped caller's deadline ended %d open reads, want the background reader's one", count)
		}
		dbWithPool(t.Context(), pool, func(conn PgConn) {
			next = read(t.Context(), conn, "next", func() {})
		}, OptNoRetry())

		if len(stopped) != 2 || stopped[1] != "stopped 2" {
			t.Errorf("the stopped caller read %q, not the rows it had received", stopped)
		}
		if len(next) != 2 || next[0] != "next 1" || next[1] != "next 2" {
			t.Errorf("the next caller read %q", next)
		}
		fixture.stateLock.Lock()
		defer fixture.stateLock.Unlock()
		if fixture.dialCount != 1 {
			t.Errorf("the pool dialed %d connections, want the one", fixture.dialCount)
		}
	})
}
