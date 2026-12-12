# Local go-redis dependency

This directory is the unmodified source distribution of
`github.com/redis/go-redis/v9 v9.23.0` (module zip
`h1:/TTVdJa8BRNsybwwGGnmiYktHNlUXtbOQxlWpHBPL3s=`), except for the narrowly
scoped changes below, the added
`internal/pool/urnetwork_conn_check_skip_test.go` and
`internal/pool/urnetwork_late_reply_test.go`, and the removed upstream
`.github/` and `.claude/` directories, `AGENTS.md` and `CLAUDE.md` (upstream's
CI and assistant instructions). The upstream BSD license and source headers
are preserved. Each changed line is marked `URNETWORK`.

## The change: SkipConnCheckWithin

Every `ConnPool.Get` that takes a connection from the idle list checks its
socket first (`isHealthyConn`, then `connCheck`): it clears the deadlines and
peeks one byte with `recvfrom(MSG_PEEK|MSG_DONTWAIT)` through the
connection's `RawConn`, to find a connection the server closed or that holds
unexpected data. In a connect process on 2026-11-20 that check was about 0.8%
of the process's CPU (`pool.checkSyscallConn` 0.5% plus 0.3% around it,
LBALTOPT2 §3.3, R19), one syscall per command on top of the command's own.

The change adds an option, `SkipConnCheckWithin`, to `Options` and
`ClusterOptions` (each cluster node's pool) and to the pool's `Options`. Zero,
the default, is upstream's behavior. With a window set, `Get` hands out a
connection without the socket check when:

- it was put back into the pool (`Conn.LastPutAtNs`) less than the window ago,
  by a clock that hasn't gone back since; and
- the pool hasn't removed a connection, nor found one unusable at `Get`, within
  the last window.

The lifetime and idle-time checks still run (`isHealthyConnForGet` repeats
them: if upstream changes `isHealthyConn`'s checks before `connCheck`, change
both). Every removal (`removeConnInternal`: the client's removal of a
connection a command failed on, and the pool's own) and every connection `Get`
finds unusable sets `connCheckAllUntilNs`, so every `Get` checks again for the
next window.

What it gives up, and why that is bounded: a connection the server closed
within the window before its checkout is found by the command it serves, which
fails with `EOF` (the server's FIN is queued, so the read returns at once, and
the server, closed before the command, never ran it). A client with
`MaxRetries` retries `EOF`, single commands and pipelines alike, on another
connection, and the removal makes every later checkout check, so one command
per pool, not each, meets a closed connection. A client without retries would
return that error to its caller, so it should leave the window zero. The
server sets the window, a second, only on its pool with command retries
(`redis.go:redisSkipConnCheckWithin`); its pools without retries check every
checkout. A connection whose peer vanished without a FIN or RST is found by
neither, with or without the change.

`isHealthyConn` itself, the pool's `Close`, the CSC and push-notification
peeks (`checkForData`, `maybeHasData`) and the pub/sub pool are unchanged.

### Tests

`internal/pool/urnetwork_conn_check_skip_test.go`, run with
`GOFLAGS= go test ./internal/pool/ -run '^TestUrnetwork'` in this directory (no
Redis server), over loopback TCP sockets whose checks are counted through
`RawConn.Read`:

- a connection put back within the window is handed out unchecked, again and
  again; one put back longer ago is checked; without a window every `Get`
  checks;
- a connection the peer closed past the window is checked, closed and replaced
  by a new dial, and the next connection is checked too;
- a connection the peer closed within the window is handed out unchecked, its
  read finds the close, and its removal has every `Get` check for the window,
  after which `Get` skips again;
- a put time later than the clock never skips, and the lifetime and idle
  checks still close a connection put back within the window.

Each fails with the skip or the pause taken out. The upstream `internal/pool`
suite passes unchanged (`GOFLAGS= go test ./internal/pool/`).

`BenchmarkUrnetworkGetPut` times one checkout and return of an idle
connection, which nothing blocks, so ns/op is CPU. On 2026-11-20, an M1 Max
(darwin), over sockets connected to the local Redis
(`URNETWORK_BENCH_PEER_ADDR=10.213.0.1:6379`), mean of 6 runs of 200,000:

| | with the check | within the window | saved per checkout |
|---|---|---|---|
| serial, one connection | 868 ns, 4 allocs, 72 B | 402 ns, 1 alloc, 32 B | 466 ns, 3 allocs, 40 B |
| 10 goroutines, 10 connections | 1,391 ns | 883 ns | 508 ns of wall time |

The server's `redis_conn_check_test.go` runs the same cases against the local
Redis through the server's pools' options, with `CLIENT KILL` closing the
pooled connection, and `BenchmarkRedisConnCheck` measures the per-command
saving.

## The change: late replies, the wait for a pool turn, a lazy floor (2026-12-12)

Upstream closes a connection whose command failed with any timeout. A reply
that comes after its read's deadline then costs the connection, and the next
caller dials and handshakes again. The server's deadline-bound pools put their
callers' deadlines on their sockets, so when a connect process stalled for
seconds (garbage collection mark assists), every command it had in flight met
its deadline at once: about 30 redials per node, more than those pools' 8 and
16 turns, while the callers waiting for a turn failed at a fixed one-second
`PoolTimeout`, up to 370 per 15 s in one process.

Three options, all off by default (upstream behavior):

- `LateReplyDrainTimeout` (`Options`, `ClusterOptions` for each node's
  client). The request/response paths, a single command (`_process`), a
  pipeline and a standalone transaction (`pipelineProcessCmds`,
  `txPipelineProcessCmds`) and a cluster node's pipeline
  (`processPipelineNodeConn`), record after a write in full how many replies
  it owes, one per command written (`Conn.SetOwedReplies`). `WithReader` then
  peeks one byte under the read's deadline before it runs its reader. A peek
  the deadline ends has consumed nothing and found nothing of any owed reply,
  so all of them are still owed, whole; the connection records them as late
  (`TakeLateReplies`), and the reader meets the same expired deadline at its
  first read and fails as it always has. `releaseConnToPool` hands such a
  connection, from a `ConnPool`, to a goroutine that reads exactly those
  replies off within the window, discarding each whole (`DiscardNext`), and
  only then puts the connection back. Until then the connection stays checked
  out and holds its pool turn, so no other caller can be handed it while a
  reply it owes is unread. A push frame among the replies, any read error, or
  the end of the window removes the connection instead, as does a timeout
  after a reply had begun to arrive, any other timeout, a write timeout, and
  a cluster transaction (`processTxPipelineNodeConn` records nothing). A
  connection that owes late replies refuses any further write or read
  (`errLateRepliesOwed`) and is marked to close on `Put`, and one whose late
  replies no one will read (a single-connection or sticky pool, or a reader
  that did not fail) is removed, with its command's error as the reason, as
  before, or `errLateRepliesUnread` where that error would not remove it. `Put` already
  removes a connection with unread bytes buffered.
- `PoolTimeoutFromContext` (`Options`, `ClusterOptions`, the pool's
  `Options`). A `Get` whose ctx has a deadline waits for a turn until that
  deadline (`FastSemaphore.AcquireUntilDone`), and `PoolTimeout` bounds only a
  `Get` whose ctx has none. A wait the deadline ends returns the ctx's error
  and counts in `Stats.Timeouts`, as a `PoolTimeout` does. A turn that frees
  as the deadline passes is put back, since a caller past its deadline would
  spend its connection on a write that is sure to time out.
- `LazyMinIdleConns` (`Options`, `ClusterOptions`, the pool's `Options`).
  `NewConnPool` does not dial the `MinIdleConns` floor; the first `Get`
  (`popIdle`) does, as every later one tops it up. A client that serves no
  command, such as a test's whose commands a hook answers, dials nothing.

Pools without the options are unchanged: no peek, no owed count, no wait
change. The server sets all three on its deadline-bound pools only
(`redis.go:RedisDeadlinePoolSettings`).

### Tests

`internal/pool/urnetwork_late_reply_test.go`, run with
`GOFLAGS= go test ./internal/pool/ -run '^TestUrnetwork'` in this directory,
over net.Pipe sockets in a synctest bubble: a deadline before any byte marks
the owed replies late, and none after a byte has come or with none owed; a
connection that owes late replies refuses a write and a read and is marked to
close; a `Get` with a deadline waits until it, counting a timeout, while one
without waits `PoolTimeout`; and a lazy floor dials nothing until the first
`Get`. The waits with a deadline take no timer from
the process-wide `semTimers`, so the synctest bubbles leave it clean. The
upstream `internal/pool` suite passes unchanged.

The server's `redis_late_reply_drain_test.go` runs the composed path through
the production pool options: the deadline pool and the authentication pool
through a stall of their node's replies (no pool timeout, no redial), a late
reply, a late pipeline and a cluster node's late reply never delivered to the
next caller, a partly arrived reply and a reply that never comes closing their
connection, and the late-reply pool draining past its socket timeout. Its
reply tests fail with the drain replaced by an immediate `Put`: the next caller
then reads the late reply as its own.

Every main module that wants the changes must replace
`github.com/redis/go-redis/v9` with this directory; Go does not inherit
replacements. The server module does.
