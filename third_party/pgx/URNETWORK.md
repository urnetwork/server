# Local pgx dependency

This directory is the unmodified source distribution of
`github.com/jackc/pgx/v5 v5.10.0` (module zip
`h1:VhSvgU2jSli8o3AqIEOTJr7rZwAEUVo4E4XhR94Zfr0=`), except for the narrowly
scoped changes below, their added `urnetwork_*_test.go` files, and the removed
upstream `.github/` directory and `CLAUDE.md` (upstream's CI and assistant
instructions). The upstream MIT license and source headers are preserved.

The changes:

- `pgconn/pgconn.go`: the slow write timer is armed anew for each write.
- `pgconn/internal/bgreader/bgreader.go`: the background reader keeps no
  deadline error.
- `pgxpool/pool.go`: a checkout's ping outlives a caller that stops.
- `pgxpool/conn.go` and `pgxpool/pool.go`: `Conn.ReleaseWithIdleReturn`
  reports a synchronous return to the open pool (server commit 139726e29; it
  has no section here).

## The slow write timer

Before each flush that could deadlock against a server that is also writing,
pgconn arms a 15ms timer that starts its background reader
(`enterPotentialWriteReadDeadlock`), and stops it after the flush
(`exitPotentialWriteReadDeadlock`). Upstream arms it with `Reset` of the one
timer the connection keeps. When a connection's writes follow each other
within 15ms, the last write's stopped timer is still in the runtime's timer
heap, and a `Reset` that moves a timer in the heap earlier makes its P scan
every timer in the heap (`runtime.(*timers).adjust`). In a connect process,
with about 32,000 timers per P, these resets were 36–56% of the re-arms that
cause those scans (CPUOPT4 Part A §3.4).

The change arms a new `time.AfterFunc(15*time.Millisecond, ...)` for each
write, with the same function, and `exit` stops that instance, so the timer
fires at the same instant, 15ms after the write began, and runs the same
function. A new timer is one heap insert; the stopped one leaves the heap when
its time passes. `Stop` of the last timer reports whether it was still active,
as `Reset` did, and an active one is armed again before the existing "slow
write timer already active" bug is raised, as `Reset` left it.

The constructors keep the timer's function in `slowWriteTimerFunc`. Nothing
else changes: the background reader, its start and stop, and the 15ms delay.

## The background reader at a deadline

The slow write timer's background reader reads until pgconn stops it after the
flush, and a stop lets a read in progress finish. When the reply arrives while
the flushing goroutine is still waiting to run, as on a loaded host, the
reader has taken the whole reply and has started another read before it is
stopped. That read stays open, on a connection with nothing left to receive.

If the caller's context ends then, before its query is closed (while it goes
through its rows, for example), pgconn's context watcher sets a past deadline
on the socket, and closing the query clears it. The query has its whole reply
and succeeds, so the connection goes back to the pool. Upstream keeps the open
read's deadline error for the next `Read`, so the next query on the
connection, of another caller, fails with `timeout: ... i/o timeout` after its
statement was written. The server module cannot replay that statement, and api
answered the request with a 500.

With the change, a deadline that ends a background read stops the reader and
is not kept. `Read` then reads the socket itself: a deadline that is still set
ends that read at once with the same error, and one that was cleared does not.

## The checkout ping

`Pool.Acquire` pings a connection that `ShouldPing` picks before handing it
out. Upstream runs that ping on the caller's context, bounded by
`PingTimeout`. When the caller stops mid-ping, pgconn's context watcher sets a
past deadline on the socket, the read fails, the healthy connection closes in
the middle of a query, and the pool destroys it. The next checkout dials,
authenticates and validates a replacement. Behind a transaction pooler, a ping
that had already been given a server also costs that server: PgBouncer closes
a server whose client disconnects before the server is ready. The ping waits
in the pooler's queue like any query, so this happened most when the pooler
was busiest. On Main on 2026-12-01 the connect service's pools were creating
about 240 connections a second, none of them replacing a connection closed for
its age or idle time.

With a positive `PingTimeout`, `pingAcquired` runs the ping on
`context.WithoutCancel(ctx)` bounded by `PingTimeout`, in its own goroutine:

- if the ping finishes first, Acquire goes on as upstream does: a healthy
  connection is handed out, a failed one destroyed and the next one tried;
- if the caller stops first, Acquire returns the caller's context error at
  once, and the ping finishes on its own. A healthy connection then goes back
  to the pool (`Release`), and a failed one is destroyed, with a health check
  triggered for `MinConns`.

Until the detached ping finishes, the connection counts as acquired, at most
`PingTimeout` longer than before. A caller already stopped when `ShouldPing`
returns starts no ping; the connection goes back unused (`ReleaseUnused`, so its
idle time still counts). Upstream instead pinged on the done context, which
pgconn refuses before writing, and destroyed the healthy connection. Without a
`PingTimeout` the ping runs on the caller's context, as upstream's does.

Puddle counted the acquire as successful before the ping, so a caller that
stops during a detached ping is not in `CanceledAcquireCount`.

## Tests

Run in this directory, with no database:

- `go test ./pgconn/ -run '^TestUrnetwork'` (`pgconn/urnetwork_slow_write_timer_test.go`):
  - the background reader starts at the same virtual instants with the new
    arming as with upstream's `Reset`, over seeded writes that end before and
    after 15ms with gaps shorter and longer than 15ms;
  - each write arms its own timer and leaves the last one stopped;
  - the bug path leaves the timer armed for 15ms from the second arming, as
    the `Reset` did;
  - `BenchmarkUrnetworkTimerHeapScanReset` and `...New` measure what one
    avoided heap scan saves, beside 32,768 timers spaced in memory on one P.
- `go test ./pgxpool/ -run '^TestUrnetwork'` (`pgxpool/urnetwork_checkout_ping_test.go`),
  on an in-memory PostgreSQL peer in a fake clock bubble:
  - a caller that stops mid-ping returns at once, and the same connection goes
    back to the pool;
  - a caller stopped before the ping sends none and keeps the connection;
  - without a `PingTimeout` the ping still follows the caller.

- `go test ./pgconn/internal/bgreader/ -run '^TestUrnetwork'`
  (`pgconn/internal/bgreader/urnetwork_deadline_test.go`), on an in-memory
  socket: a deadline that ended a background read fails only a read made while
  it is set.

The server module's `db_checkout_ping_test.go` and `db_stale_deadline_test.go`
cover the same changes through the server's pool configuration.

The upstream suite needs a PostgreSQL server (`PGX_TEST_DATABASE`).

Every main module that wants the changes must replace
`github.com/jackc/pgx/v5` with this directory; Go does not inherit
replacements. The server module does.
